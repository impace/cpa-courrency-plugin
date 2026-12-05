package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultLimit        = 2
	defaultWait         = 50 * time.Millisecond
	defaultRetryAfter   = 1
	defaultPollInterval = 5 * time.Millisecond
)

type requestClass uint8

const (
	classCold requestClass = iota
	classWarm
)

type Lease struct {
	Token string
	Key   string
	Class requestClass
}

type Usage struct {
	Limit      int
	Reserved   int
	InFlight   int
	WarmFlight int
}

type AccountUsage struct {
	Key          string `json:"-"`
	Label        string `json:"label"`
	Limit        int    `json:"limit"`
	Reserved     int    `json:"reserved"`
	InFlight     int    `json:"in_flight"`
	WarmFlight   int    `json:"warm_flight"`
	AuthID       string `json:"auth_id,omitempty"`
	AuthIndex    string `json:"auth_index,omitempty"`
	Availability string `json:"availability,omitempty"`
}

type Authority interface {
	Snapshot(context.Context, string, int, int) (Usage, error)
	TryAcquire(context.Context, string, int, int, requestClass) (Lease, error)
	Acquire(context.Context, string, int, int, requestClass) (Lease, error)
	Release(context.Context, Lease) error
}

var ErrAuthorityUnavailable = errors.New("concurrency authority unavailable")

type AdmissionError struct {
	Code       string
	HTTPStatus int
	RetryAfter int
	Message    string
	Authority  bool
}

func (e *AdmissionError) Error() string {
	if e == nil || e.Message == "" {
		return "account concurrency admission failed"
	}
	return e.Message
}

func (e *AdmissionError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

func (e *AdmissionError) Retryable() bool { return e != nil && e.RetryAfter > 0 }

type localAuthority struct {
	mu     sync.Mutex
	active map[string]Lease
	usage  map[string]Usage
}

var localLeaseSequence atomic.Uint64

func newLocalAuthority() *localAuthority {
	return &localAuthority{active: make(map[string]Lease), usage: make(map[string]Usage)}
}

// AggregateSnapshot returns process-local usage without exposing authority keys.
func (a *localAuthority) AggregateSnapshot(_ context.Context, limit, reserved int) (Usage, int, error) {
	if a == nil {
		return Usage{}, 0, ErrAuthorityUnavailable
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var total Usage
	accounts := 0
	for _, u := range a.usage {
		if u.InFlight > 0 {
			accounts++
		}
		total.InFlight += u.InFlight
		total.WarmFlight += u.WarmFlight
	}
	total.Limit, total.Reserved = limit, reserved
	return total, accounts, nil
}

func (a *localAuthority) AccountSnapshots(_ context.Context, limit, reserved int) ([]AccountUsage, error) {
	if a == nil {
		return nil, ErrAuthorityUnavailable
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	accounts := make([]AccountUsage, 0, len(a.usage))
	for key, u := range a.usage {
		if u.InFlight == 0 {
			continue
		}
		accounts = append(accounts, AccountUsage{Key: key, Limit: limit, Reserved: reserved, InFlight: u.InFlight, WarmFlight: u.WarmFlight})
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].Key < accounts[j].Key })
	return accounts, nil
}

func (a *localAuthority) Snapshot(ctx context.Context, key string, limit, reserved int) (Usage, error) {
	if a == nil {
		return Usage{}, ErrAuthorityUnavailable
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return Usage{}, ctx.Err()
	}
	u := a.usage[key]
	u.Limit, u.Reserved = limit, reserved
	return u, nil
}

// Acquire waits for the caller's bounded admission window. Scheduler selection
// uses TryAcquire so it can move to another account instead of waiting here.
func (a *localAuthority) Acquire(ctx context.Context, key string, limit, reserved int, class requestClass) (Lease, error) {
	for {
		lease, err := a.TryAcquire(ctx, key, limit, reserved, class)
		if err == nil {
			return lease, nil
		}
		var capacity *AdmissionError
		if !errors.As(err, &capacity) || capacity.Code != "account_concurrency_limit" {
			return Lease{}, err
		}
		if ctx == nil {
			return Lease{}, context.Canceled
		}
		timer := time.NewTimer(defaultPollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return Lease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// TryAcquire atomically checks capacity and reserves a slot without waiting.
func (a *localAuthority) TryAcquire(ctx context.Context, key string, limit, reserved int, class requestClass) (Lease, error) {
	if a == nil || limit < 1 {
		return Lease{}, ErrAuthorityUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return Lease{}, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return Lease{}, ctx.Err()
	}
	u := a.usage[key]
	allowed := u.InFlight < limit
	if class == classCold {
		general := limit - reserved
		if general < 1 {
			general = 1
		}
		allowed = u.InFlight < general
	}
	if !allowed {
		return Lease{}, capacityAdmissionError()
	}
	token := fmt.Sprintf("%x", localLeaseSequence.Add(1))
	lease := Lease{Token: token, Key: key, Class: class}
	a.active[token] = lease
	u.Limit, u.Reserved, u.InFlight = limit, reserved, u.InFlight+1
	if class == classWarm {
		u.WarmFlight++
	}
	a.usage[key] = u
	return lease, nil
}

func (a *localAuthority) Release(_ context.Context, lease Lease) error {
	if a == nil {
		return ErrAuthorityUnavailable
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	stored, ok := a.active[lease.Token]
	if !ok {
		return nil
	}
	delete(a.active, lease.Token)
	u := a.usage[stored.Key]
	if u.InFlight > 0 {
		u.InFlight--
	}
	if stored.Class == classWarm && u.WarmFlight > 0 {
		u.WarmFlight--
	}
	if u.InFlight == 0 {
		delete(a.usage, stored.Key)
	} else {
		a.usage[stored.Key] = u
	}
	return nil
}

type candidateScore struct {
	key      string
	inFlight int
	index    int
}

func rankCandidates(ctx context.Context, authority Authority, candidates []string, cfg pluginConfig, class requestClass) ([]candidateScore, error) {
	return rankCandidatesObserved(ctx, authority, candidates, cfg, class, nil)
}

func rankCandidatesObserved(ctx context.Context, authority Authority, candidates []string, cfg pluginConfig, class requestClass, trace *schedulerTrace) ([]candidateScore, error) {
	if authority == nil {
		return nil, ErrAuthorityUnavailable
	}
	scores := make([]candidateScore, 0, len(candidates))
	hasLimited, hasUnlisted := false, false
	for i, id := range candidates {
		limit, reserved := cfg.limitFor(id), cfg.WarmReservedSlots
		if limit == 0 {
			hasUnlisted = true
			trace.observe(id, i, 0, false, true, "unlisted_not_counted")
			scores = append(scores, candidateScore{index: i})
			continue
		}
		hasLimited = true
		key := accountKey("cpa", id)
		u, err := authority.Snapshot(ctx, key, limit, reserved)
		if err != nil {
			return nil, err
		}
		general := limit - reserved
		if general < 1 {
			general = 1
		}
		if class == classCold && u.InFlight >= general {
			trace.observe(id, i, u.InFlight, true, false, "general_capacity_full")
			continue
		}
		if class == classWarm && u.InFlight >= limit {
			trace.observe(id, i, u.InFlight, true, false, "total_capacity_full")
			continue
		}
		trace.observe(id, i, u.InFlight, true, true, "below_capacity")
		scores = append(scores, candidateScore{key: key, inFlight: u.InFlight, index: i})
	}
	if hasLimited && hasUnlisted && len(scores) > 0 {
		start := mixedRotation.next(candidates, scores)
		trace.roundRobin(candidates[scores[start].index])
		rotateCandidateScores(scores, start)
		return scores, nil
	}
	sort.SliceStable(scores, func(i, j int) bool {
		if scores[i].inFlight != scores[j].inFlight {
			return scores[i].inFlight < scores[j].inFlight
		}
		return scores[i].index < scores[j].index
	})
	return scores, nil
}

// chooseAndReserve retries candidates whose snapshot became stale after the
// ranking pass. The successful slot is reserved before CPA sees the auth ID.
func chooseAndReserve(ctx context.Context, authority Authority, candidates []string, cfg pluginConfig, class requestClass) (string, Lease, error) {
	return chooseAndReserveObserved(ctx, authority, candidates, cfg, class, nil)
}

func chooseAndReserveObserved(ctx context.Context, authority Authority, candidates []string, cfg pluginConfig, class requestClass, trace *schedulerTrace) (string, Lease, error) {
	scores, err := rankCandidatesObserved(ctx, authority, candidates, cfg, class, trace)
	if err != nil {
		return "", Lease{}, err
	}
	for _, score := range scores {
		// The original index retains the auth identity; reuse its snapshot key
		// instead of hashing it again or adding another field to every score.
		id := candidates[score.index]
		if cfg.limitFor(id) == 0 {
			return id, Lease{}, nil
		}
		lease, err := authority.TryAcquire(ctx, score.key, cfg.limitFor(id), cfg.WarmReservedSlots, class)
		trace.reserve(id, err)
		if err == nil {
			return id, lease, nil
		}
		var capacity *AdmissionError
		if errors.As(err, &capacity) && capacity.Code == "account_concurrency_limit" {
			continue
		}
		return "", Lease{}, err
	}
	return "", Lease{}, capacityAdmissionError()
}

func capacityAdmissionError() *AdmissionError {
	return &AdmissionError{Code: "account_concurrency_limit", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: defaultRetryAfter, Message: "account concurrency limit reached"}
}

func accountKey(namespace, authID string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + authID))
	return hex.EncodeToString(sum[:])
}

func ensureAuthorityContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), authorityCallTimeout)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= authorityCallTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, authorityCallTimeout)
}

func canonicalAuthID(id string) string { return strings.TrimSpace(id) }

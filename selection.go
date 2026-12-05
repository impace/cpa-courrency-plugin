package main

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"sort"
	"sync"
)

const (
	maxMixedPoolCursors = 1024
	schedulerPolicy     = "priority_aware_mixed_round_robin_v1"
)

// Mixed pools cannot compare real occupancy: unlisted accounts are deliberately
// not counted. Rotate eligible accounts instead of treating "unknown" as zero.
// Cursors are independent of candidate order and other pools, and bounded by LRU.
// Only fixed-size fingerprints are retained; no credential IDs or request data.
var mixedRotation mixedPoolRotation

type mixedPoolCursor struct {
	key     [32]byte
	last    [32]byte
	hasLast bool
	element *list.Element
}

type mixedPoolRotation struct {
	mu    sync.Mutex
	pools map[[32]byte]*mixedPoolCursor
	lru   list.List
}

type mixedPoolFingerprint struct {
	ref      [32]byte
	eligible int
}

func (r *mixedPoolRotation) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pools = nil
	r.lru.Init()
}

func (r *mixedPoolRotation) next(candidates []string, eligible []candidateScore) int {
	if len(eligible) == 0 {
		return 0
	}
	// Include full accounts in the pool identity so a temporary capacity change
	// does not start a new round. Sorting fingerprints tolerates host reordering.
	fingerprints := make([]mixedPoolFingerprint, len(candidates))
	for i, id := range candidates {
		fingerprints[i] = mixedPoolFingerprint{ref: sha256.Sum256([]byte(id)), eligible: -1}
	}
	for i, score := range eligible {
		fingerprints[score.index].eligible = i
	}
	nextRef := fingerprints[eligible[0].index].ref
	sort.Slice(fingerprints, func(i, j int) bool {
		return bytes.Compare(fingerprints[i].ref[:], fingerprints[j].ref[:]) < 0
	})
	hash := sha256.New()
	for i := range fingerprints {
		hash.Write(fingerprints[i].ref[:])
	}
	var key [32]byte
	hash.Sum(key[:0])

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pools == nil {
		r.pools = make(map[[32]byte]*mixedPoolCursor)
	}
	cursor := r.pools[key]
	if cursor == nil {
		if len(r.pools) >= maxMixedPoolCursors {
			oldest := r.lru.Back()
			delete(r.pools, oldest.Value.(*mixedPoolCursor).key)
			r.lru.Remove(oldest)
		}
		cursor = &mixedPoolCursor{key: key}
		cursor.element = r.lru.PushFront(cursor)
		r.pools[key] = cursor
	} else {
		r.lru.MoveToFront(cursor.element)
	}
	start := 0
	if cursor.hasLast {
		after, wrap := -1, -1
		var wrapRef [32]byte
		// Hashing and sorting are outside the shared lock. The locked section
		// only walks precomputed fingerprints and changes one bounded cursor.
		for _, fingerprint := range fingerprints {
			if fingerprint.eligible < 0 {
				continue
			}
			if wrap < 0 {
				wrap, wrapRef = fingerprint.eligible, fingerprint.ref
			}
			if bytes.Compare(fingerprint.ref[:], cursor.last[:]) > 0 {
				after, nextRef = fingerprint.eligible, fingerprint.ref
				break
			}
		}
		start = wrap
		if after >= 0 {
			start = after
		} else {
			nextRef = wrapRef
		}
	}
	// Advance while locked, before trying capacity, so concurrent callers do not
	// all read the same turn. A capacity race still falls through to alternatives.
	cursor.last = nextRef
	cursor.hasLast = true
	return start
}

func rotateCandidateScores(scores []candidateScore, start int) {
	if start == 0 {
		return
	}
	reverse := func(items []candidateScore) {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	reverse(scores[:start])
	reverse(scores[start:])
	reverse(scores)
}

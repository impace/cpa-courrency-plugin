package main

import (
	"context"
	"errors"
	"time"
)

// Waiting is process-local and bounded independently of active account slots.
// A full waiting room never prevents a request from trying available capacity.
const maxSchedulerWaiters = 64

var schedulerWaiters = make(chan struct{}, maxSchedulerWaiters)

func waitForSchedulerCapacity(ctx context.Context, wait time.Duration, trace *schedulerTrace,
	attempt func(context.Context) (string, Lease, error)) (id string, lease Lease, err error) {
	id, lease, err = attempt(ctx)
	if !isCapacityError(err) {
		return
	}
	if wait <= 0 {
		wait = defaultWait
	}
	if wait > authorityCallTimeout {
		wait = authorityCallTimeout
	}
	select {
	case schedulerWaiters <- struct{}{}:
		defer func() { <-schedulerWaiters }()
	default:
		if trace != nil {
			trace.event.CapacityWaitOutcome = "waiter_limit"
		}
		return
	}
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	outcome := "timeout"
	defer func() {
		if trace != nil {
			trace.event.CapacityWaitMS = time.Since(started).Milliseconds()
			trace.event.CapacityWaitOutcome = outcome
		}
	}()
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.Canceled) {
				outcome = "canceled"
			}
			return "", Lease{}, capacityAdmissionError()
		case <-ticker.C:
			if waitCtx.Err() != nil {
				continue
			}
			if trace != nil {
				trace.event.CapacityRetries++
				trace.event.RoundRobinStartRef = ""
				trace.event.SelectedHostPriority = nil
				for i := range trace.event.Candidates {
					resetCapacityObservation(&trace.event.Candidates[i], trace.event.HighestHostPriority)
				}
				if trace.event.Focus != nil {
					resetCapacityObservation(trace.event.Focus, trace.event.HighestHostPriority)
				}
			}
			id, lease, err = attempt(waitCtx)
			if err == nil {
				outcome = "acquired"
				return
			}
			if waitCtx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				continue
			}
			if !isCapacityError(err) {
				outcome = "error"
				return
			}
		}
	}
}

func isCapacityError(err error) bool {
	var capacity *AdmissionError
	return errors.As(err, &capacity) && capacity.Code == "account_concurrency_limit"
}

func resetCapacityObservation(candidate *diagnosticCandidate, highest *int) {
	candidate.ReservationResult = ""
	candidate.SelectionPosition, candidate.InFlight, candidate.RankingInFlight, candidate.Eligible = nil, nil, nil, nil
	candidate.Observation = "not_ranked"
	candidate.PriorityEligible = highest == nil || candidate.HostPriority == *highest
	if !candidate.PriorityEligible {
		eligible := false
		candidate.Eligible, candidate.Observation = &eligible, "lower_host_priority"
	}
}

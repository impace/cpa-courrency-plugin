package main

import "time"

type idleRequest struct {
	requestID string
	expiresAt time.Time
}

func requestIdentityError() *AdmissionError {
	return &AdmissionError{Code: "account_concurrency_request_unavailable", HTTPStatus: 503, RetryAfter: defaultRetryAfter, Message: "request lifecycle identity unavailable or already completed"}
}

// retainRequest pins the entry before a callback takes rs.mu. Pruning must not
// create a second lifecycle while an earlier callback still owns the first one.
func retainRequest(requestID string, create bool) (*requestLifecycle, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if requestID == "" {
		return nil, requestIdentityError()
	}
	rs := state.requests[requestID]
	if rs == nil {
		if !create {
			return nil, requestIdentityError()
		}
		if len(state.requests) >= maxRequestStates {
			pruneRequestStateLocked(time.Now())
			if len(state.requests) >= maxRequestStates {
				return nil, &AdmissionError{Code: "account_concurrency_state_limit", HTTPStatus: 503, RetryAfter: defaultRetryAfter, Message: "request lifecycle history capacity reached"}
			}
		}
		rs = &requestLifecycle{}
		state.requests[requestID] = rs
	}
	if rs.idle != nil {
		state.idleRequests.Remove(rs.idle)
		rs.idle = nil
	}
	rs.users++
	if !state.stopping {
		startMaintenanceLocked()
	}
	return rs, nil
}

func releaseRequest(requestID string, rs *requestLifecycle) {
	state.mu.Lock()
	defer state.mu.Unlock()
	rs.users--
	if rs.users != 0 || state.requests[requestID] != rs {
		return
	}
	if _, active := state.leases[requestID]; active {
		return
	}
	if rs.completed {
		// 仅 before-auth 可创建生命周期；迟到的 post-auth 不能重建租约。
		// 最后一个回调退出后即回收已完成记录，容量只约束尚未结束的工作。
		delete(state.requests, requestID)
		delete(state.bound, requestID)
		return
	}
	rs.idle = state.idleRequests.PushBack(idleRequest{requestID: requestID, expiresAt: time.Now().Add(requestStateTTL)})
}

// Idle entries are ordered by last use. Normal callbacks do O(1) bookkeeping;
// the worker removes at most one bounded batch instead of scanning every map.
func pruneRequestStateLocked(now time.Time) {
	for n := 0; n < requestPruneBatch; n++ {
		first := state.idleRequests.Front()
		if first == nil {
			return
		}
		entry := first.Value.(idleRequest)
		if now.Before(entry.expiresAt) {
			return
		}
		state.idleRequests.Remove(first)
		if rs := state.requests[entry.requestID]; rs != nil && rs.idle == first {
			rs.idle = nil
			delete(state.requests, entry.requestID)
			delete(state.bound, entry.requestID)
		}
	}
}

func startMaintenanceLocked() {
	if state.maintenanceStop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	state.maintenanceStop, state.maintenanceDone = stop, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(maintenanceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				// Shutdown holds the write gate while joining this worker.
				// Never block behind it or retain a goroutine after unload.
				if !state.gate.TryRLock() {
					continue
				}
				state.mu.Lock()
				authority := state.authority
				pruneRequestStateLocked(now)
				state.mu.Unlock()
				_ = expirePendingReservations(authority, now)
				state.gate.RUnlock()
			}
		}
	}()
}

// Call under the write gate. The worker only tries the read gate, so joining
// cannot deadlock with a tick waiting for reconfiguration or shutdown.
func stopMaintenance() {
	state.mu.Lock()
	stop, done := state.maintenanceStop, state.maintenanceDone
	state.maintenanceStop, state.maintenanceDone = nil, nil
	if stop != nil {
		close(stop)
	}
	state.mu.Unlock()
	if done != nil {
		<-done
	}
}

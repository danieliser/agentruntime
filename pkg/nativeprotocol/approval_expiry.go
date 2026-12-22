package nativeprotocol

import (
	"context"
	"errors"
	"time"
)

// expireApprovals declines every request whose clock ran out. Only the expiry
// worker calls it, so the provider's exit (which stops and waits for that
// worker) orders every expiry before the session's terminal event.
//
// Expired requests are claimed before I/O, exactly as for human decisions, and
// stay in tr.expiring until their outcome is reported, so a decision racing
// the expiry is refused as expired rather than as unknown. A failed decline
// terminates the transport instead of restoring consent or hanging.
func (tr *StreamTransport) expireApprovals(now time.Time) {
	tr.mu.Lock()
	if tr.closed {
		tr.mu.Unlock()
		return
	}
	expired := []PendingApproval{}
	for key, p := range tr.approvals {
		if p.recorded && !now.Before(p.ExpiresAt) {
			expired = append(expired, p)
			delete(tr.approvals, key)
			if tr.expiring == nil {
				tr.expiring = make(map[string]PendingApproval)
			}
			tr.expiring[key] = p
		}
	}
	tr.mu.Unlock()
	sortApprovals(expired)
	report := func(p PendingApproval, notified bool) {
		tr.reportApproval(ApprovalOutcome{Approval: p, Phase: ApprovalPhaseExpired, Reason: "timeout", ProviderNotified: notified, At: now.UTC()})
		tr.mu.Lock()
		delete(tr.expiring, approvalKey(p.RequestID))
		tr.mu.Unlock()
	}
	for i, p := range expired {
		raw, err := tr.approvalResponse(p, "decline")
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			// Closing stdin/process on the deadline unblocks a pipe write even
			// when the provider has stopped reading. Wait for that callback if it ran.
			stopped := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				defer close(stopped)
				if closeErr := tr.Close(); closeErr != nil {
					tr.mu.Lock()
					tr.readErr = errors.Join(tr.readErr, closeErr)
					tr.mu.Unlock()
				}
			})
			err = tr.writeMessages(ctx, "expire_approval", [][]byte{raw})
			if !stop() {
				<-stopped
			}
			cancel()
		}
		report(p, err == nil)
		if err != nil {
			tr.mu.Lock()
			tr.readErr = errors.Join(tr.readErr, err)
			tr.mu.Unlock()
			if closeErr := tr.Close(); closeErr != nil {
				tr.mu.Lock()
				tr.readErr = errors.Join(tr.readErr, closeErr)
				tr.mu.Unlock()
			}
			// The transport is closed; the rest expired without a decline.
			for _, rest := range expired[i+1:] {
				report(rest, false)
			}
			return
		}
	}
}

func (tr *StreamTransport) approvalExpirationLoop() {
	defer tr.approvalWorkers.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			tr.expireApprovals(now)
		case <-tr.approvalStop:
			return
		}
	}
}

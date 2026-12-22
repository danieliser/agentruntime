package api

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

// requestRecoveryTimeout bounds the startup scan of one generation's events.
const requestRecoveryTimeout = 30 * time.Second

// closeOrphanedRequests ends every approval and question still open in a
// generation that AgentD will not reattach (a local provider, a Docker
// container that is gone, or a recovery that failed): nothing can answer
// those requests any more. A decision whose delivery was proven before the
// restart is recorded as resolved; the rest are cancelled with reason
// "agentd_restarted". Call it before the generation's terminal event; once
// that event exists it records nothing. It reads events on its own deadline
// (requestRecoveryTimeout), not the caller's.
func (s *Server) closeOrphanedRequests(sessionID string, generation int64) {
	s.reconcileRecordedRequests(sessionID, generation, false)
}

// restoredRequests prepares a reattached Docker generation. Requests that
// already ended, or whose decision was delivered, are marked ended so the
// provider's replayed output does not reopen them; open requests keep the
// clock recorded in approval.requested.
func (s *Server) restoredRequests(sessionID string, generation int64) []nativeprotocol.RestoredRequest {
	return s.reconcileRecordedRequests(sessionID, generation, true)
}

func (s *Server) reconcileRecordedRequests(sessionID string, generation int64, reattached bool) []nativeprotocol.RestoredRequest {
	if s.eventBroker == nil || s.durableStore == nil || generation < 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestRecoveryTimeout)
	defer cancel()
	recorded, terminal, err := s.eventBroker.RecordedRequests(ctx, sessionID, generation)
	if err != nil {
		log.Printf("[session %s] generation %d request recovery could not read events: %v", sessionID, generation, err)
		return nil
	}
	if len(recorded) == 0 {
		return nil
	}
	if terminal {
		// Nothing is recorded after a generation's terminal event; none of
		// its requests can be reopened either.
		restored := make([]nativeprotocol.RestoredRequest, 0, len(recorded))
		for _, r := range recorded {
			p := recordedPending(r)
			restored = append(restored, nativeprotocol.RestoredRequest{
				RequestID: p.RequestID, Method: p.Method, Kind: p.Kind,
				RequestedAt: p.RequestedAt, ExpiresAt: p.ExpiresAt, Timeout: p.Timeout, Ended: true,
			})
			if r.Open() {
				log.Printf("[session %s] generation %d request %s has no outcome but the generation already ended; not recorded", sessionID, generation, string(p.RequestID))
			}
		}
		return restored
	}
	stored, err := s.durableStore.GetSession(ctx, sessionID)
	if err != nil {
		log.Printf("[session %s] generation %d request recovery could not read the session: %v", sessionID, generation, err)
		return nil
	}
	provider := nativeprotocol.Provider(stored.Agent)
	restored := make([]nativeprotocol.RestoredRequest, 0, len(recorded))
	for _, r := range recorded {
		p := recordedPending(r)
		entry := nativeprotocol.RestoredRequest{
			RequestID: p.RequestID, Method: p.Method, Kind: p.Kind,
			RequestedAt: p.RequestedAt, ExpiresAt: p.ExpiresAt, Timeout: p.Timeout, Ended: r.ApprovalEnded,
		}
		var outcome *requestOutcome
		switch {
		case !r.Open():
		case r.ApprovalEnded:
			// Only the question events lack the outcome the approval has.
			outcome = &requestOutcome{Phase: r.ApprovalPhase}
			entry.Ended = true
		case len(r.Dispatched) > 0:
			// The provider received a decision; only its lifecycle event is missing.
			var command struct {
				Decision string `json:"decision"`
			}
			_ = json.Unmarshal(r.Dispatched[0].Command, &command)
			outcome = &requestOutcome{Phase: eventstream.ApprovalResolved, Decision: command.Decision, DecidedBy: "client"}
			entry.Ended = true
		case !reattached:
			outcome = &requestOutcome{Phase: eventstream.ApprovalCancelled, Reason: "agentd_restarted"}
			entry.Ended = true
		}
		if outcome != nil {
			if err := recordApproval(ctx, s.eventBroker, sessionID, generation, provider, p, outcome, time.Now().UTC()); err != nil {
				log.Printf("[session %s] request %s %s event not recorded during recovery: %v", sessionID, string(p.RequestID), outcome.Phase, err)
			}
		}
		restored = append(restored, entry)
	}
	return restored
}

// recordedPending rebuilds the clock of a request from its approval.requested
// payload. It carries no provider params; those come back only if the
// provider repeats the request.
func recordedPending(r eventstream.RecordedRequest) nativeprotocol.PendingApproval {
	var requested approvalEvent
	_ = json.Unmarshal(r.Requested, &requested)
	p := nativeprotocol.PendingApproval{RequestID: r.RequestID, Method: requested.Method, Kind: requested.Kind, Timeout: requested.Timeout}
	if p.Kind == "" {
		p.Kind = nativeprotocol.RequestKindApproval
	}
	if r.Question {
		p.Kind = nativeprotocol.RequestKindQuestion
	}
	if requested.CanAccept != nil {
		p.CanAccept = *requested.CanAccept
	}
	if requested.RequestedAt != nil {
		p.RequestedAt = *requested.RequestedAt
	} else {
		p.RequestedAt = r.RequestedAt
	}
	if requested.ExpiresAt != nil {
		p.ExpiresAt = *requested.ExpiresAt
	}
	return p
}

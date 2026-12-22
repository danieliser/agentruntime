package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

const nativeBootstrapTimeout = 60 * time.Second

// AttachNativeSessionIO makes provider-native JSON the sole durable output
// authority for a v1 session. The NDJSON file is a diagnostic mirror and is
// never used as the durable replay cursor.
func AttachNativeSessionIO(
	sess *session.Session,
	logDir string,
	provider nativeprotocol.Provider,
	generation int64,
	providerID string,
	initialPrompt string,
	diagnostics diagnosticLog,
	stopOnTurnCompletion bool,
	reconnect bool,
	policy nativeprotocol.InputPolicy,
	clocks requestClocks,
	structuredOutput *StructuredOutput,
	broker *eventstream.Broker,
	terminalReason func() string,
	onAttach func(nativeprotocol.Transport),
	onExit func(runtime.ExitResult, error),
	onTurnCompleted func(),
	failureClassifiers ...func(runtime.ExitResult) error,
) error {
	const op = "attach_native_session_io"
	if sess == nil || sess.Handle == nil || generation < 1 || broker == nil {
		return fmt.Errorf("%s: session handle, generation, and event broker are required", op)
	}
	adapter, err := nativeprotocol.NewAdapter(provider, sess.RuntimeName)
	if err != nil {
		return err
	}
	handle := sess.Handle
	collector, err := newStructuredResultCollector(string(provider), structuredOutput)
	if err != nil {
		return durable.NewError(durable.CodeStructuredOutputUnsupported, op, "initialize structured-output validator", err)
	}
	nativeWait := make(chan nativeprotocol.Exit, 1)
	terminalReasons := make(chan string, 1)
	go func() {
		result, ok := <-handle.Wait()
		if !ok {
			result.Err = io.EOF
		}
		reason := ""
		if terminalReason != nil {
			reason = terminalReason()
		}
		if reason == "" {
			reason = result.FailureReason
		}
		terminalReasons <- reason
		close(terminalReasons)
		nativeWait <- nativeprotocol.Exit{
			Code: result.Code, Signal: result.Signal, OOMKilled: result.OOMKilled,
			ErrorDetail: result.ErrorDetail, StartedAt: result.StartedAt, EndedAt: result.EndedAt, Err: result.Err,
		}
		close(nativeWait)
	}()
	transport := nativeprotocol.NewStreamTransport(adapter, nativeprotocol.ProcessIO{
		Stdin: handle.Stdin(), Stdout: handle.Stdout(), Stderr: handle.Stderr(),
		Wait: nativeWait, Kill: handle.Kill,
	}, nativeprotocol.RecoveryMetadata{
		RuntimeName: sess.RuntimeName, SessionID: sess.ID, Generation: generation, RuntimeID: runtimeGenerationIdentity(handle, sess.RuntimeName, sess.ID, generation),
	})
	recordApprovalOutcome := approvalOutcomeRecorder(broker, sess.ID, generation, provider)
	transport.ConfigureRequests(nativeprotocol.RequestConfig{
		ApprovalTimeout: clocks.Approval, QuestionTimeout: clocks.Question, Observer: recordApprovalOutcome,
		HoldUntilRecorded: true, Restored: clocks.Restored,
	})
	if err := transport.Start(context.Background()); err != nil {
		return err
	}
	bootstrapCtx, cancelBootstrap := context.WithTimeout(context.Background(), nativeBootstrapTimeout)
	defer cancelBootstrap()
	if err := transport.Bootstrap(bootstrapCtx, nativeprotocol.BootstrapRequest{
		ProviderID: providerID, ClientName: "agentruntime", ClientVersion: "v1", Reconnect: reconnect, Policy: policy,
		OutputSchema: structuredOutputSchema(structuredOutput),
	}); err != nil {
		_ = transport.Close()
		return err
	}
	if initialPrompt != "" {
		if err := transport.Send(bootstrapCtx, nativeprotocol.Input{Kind: nativeprotocol.InputPrompt, Text: initialPrompt}); err != nil {
			_ = transport.Close()
			return err
		}
	}
	if onAttach != nil {
		onAttach(transport)
	}

	logWriter, err := session.NewLogWriter(logDir, nativeGenerationLogID(sess.ID, generation), diagnostics.options(sess.ID)...)
	if err != nil {
		log.Printf("[session %s] warning: native log file creation failed: %v", sess.ID, err)
	}
	drainTarget := session.DrainWriter(sess.Replay, logWriter)
	var ingestMu sync.Mutex
	var ingestErr error
	var structuredErr error
	turnCompleted := false
	turnFailed := false
	var drains sync.WaitGroup
	// trackRequest records the request a provider record opened or withdrew
	// and releases a new request to listing and expiry. It runs after the
	// record is stored, or after storing it failed: a request whose provider
	// record could not be stored is still answered or declined, so the
	// provider is not left waiting for the session timeout.
	trackRequest := func(record nativeprotocol.Record) {
		if record.Approval != nil {
			if err := recordApproval(context.Background(), broker, sess.ID, generation, provider, *record.Approval, nil, record.Timestamp); err != nil {
				log.Printf("[session %s] approval %s request event not recorded: %v", sess.ID, string(record.Approval.RequestID), err)
			}
			transport.MarkApprovalRecorded(record.Approval.RequestID)
		}
		if record.ApprovalEnded != nil {
			recordApprovalOutcome(*record.ApprovalEnded)
		}
	}
	drainRecords := func(records <-chan nativeprotocol.Record) {
		defer drains.Done()
		for record := range records {
			ingestMu.Lock()
			if ingestErr != nil {
				// Provider records are no longer stored, but a request must
				// still be answerable, expire on its clock and end once.
				trackRequest(record)
			} else {
				event, err := broker.Ingest(context.Background(), eventstream.IngestParams{
					SessionID: sess.ID, Generation: generation, Record: record,
				})
				if err != nil {
					ingestErr = err
					log.Printf("[session %s] provider record not stored; later records are not stored either: %v", sess.ID, err)
					trackRequest(record)
				} else {
					if collector != nil && structuredErr == nil {
						structuredErr = collector.Observe(event.Type, event.Payload)
					}
					// Listing and expiry wait for this, so AgentD's events
					// follow the provider record that opened the request.
					trackRequest(record)
					kept := record.Raw
					if diagnostics.discard {
						// The replay buffer and log outlive the turn.
						kept, _ = mediaredact.Discarded(kept)
					}
					line := append(append([]byte(nil), kept...), '\n')
					if _, err := drainTarget.Write(line); err != nil {
						log.Printf("[session %s] diagnostic output write failed: %v", sess.ID, err)
					}
					if record.Stream == nativeprotocol.StreamProviderStdout {
						if event.Type == "turn.superseded" {
							sess.RecordActivity()
						} else {
							parseAndTrackEvent(sess, record.Raw)
						}
						if event.Type == "turn.completed" || event.Type == "turn.failed" {
							turnCompleted = event.Type == "turn.completed"
							turnFailed = event.Type == "turn.failed"
							if onTurnCompleted != nil {
								onTurnCompleted()
							}
							if stopOnTurnCompletion {
								go func() { _ = transport.Close() }()
							}
						}
					}
				}
			}
			ingestMu.Unlock()
		}
	}
	drains.Add(2)
	go drainRecords(transport.Records())
	go drainRecords(transport.Stderr())

	go func() {
		nativeExit, ok := <-transport.Wait()
		if !ok {
			nativeExit.Err = io.EOF
		}
		// The handle-wait goroutine claims the boundary before transport drain,
		// so already-produced records cannot let a later deadline reclassify it.
		reason := <-terminalReasons
		drains.Wait()
		// The transport is closed, so no new decision can claim a request; one
		// already claimed records its events before the cancellations and
		// the terminal event.
		if clocks.AwaitControls != nil {
			clocks.AwaitControls()
		}
		// Every provider record is stored; requests still open now have no one to answer them.
		transport.CancelPendingApprovals()
		ingestMu.Lock()
		streamErr := errors.Join(ingestErr, nativeExit.Err)
		if turnCompleted && ingestErr == nil && nativeExit.Err == nil && reason == "" && nativeExit.Signal == "" && !nativeExit.OOMKilled {
			nativeExit.Code = 0
		}
		endedAt := nativeExit.EndedAt
		if endedAt.IsZero() {
			endedAt = time.Now().UTC()
		}
		artifactHash := ""
		failureReason := reason
		// A native failed result is a finished turn even when the provider
		// remains alive for input or exits zero. Preserve operator/deadline reasons.
		if turnFailed && reason == "" {
			nativeExit.Code = 1
			reason = "failed"
			failureReason = "failed"
			nativeExit.ErrorDetail = "provider reported a failed turn"
		}
		if collector != nil && streamErr == nil && nativeExit.Code == 0 && reason == "" {
			result, err := collector.Finalize()
			if err != nil {
				structuredErr = errors.Join(structuredErr, err)
				failureReason = structuredOutputErrorCode(structuredErr)
				nativeExit.Code = 1
				nativeExit.ErrorDetail = structuredOutputErrorMessage(structuredErr)
				reason = failureReason
			} else {
				outputEvent, err := broker.IngestOutput(context.Background(), eventstream.OutputParams{
					SessionID: sess.ID, Generation: generation, Timestamp: endedAt, Raw: result.Bytes,
				})
				if err != nil {
					streamErr = errors.Join(streamErr, err)
				} else {
					artifactHash = outputEvent.RawSHA256
				}
			}
		}
		if len(failureClassifiers) > 0 && failureClassifiers[0] != nil {
			classified := failureClassifiers[0](runtime.ExitResult{
				Code: nativeExit.Code, Signal: nativeExit.Signal, OOMKilled: nativeExit.OOMKilled,
				ErrorDetail: nativeExit.ErrorDetail, StartedAt: nativeExit.StartedAt, EndedAt: nativeExit.EndedAt, Err: nativeExit.Err,
			})
			if classified != nil {
				nativeExit.Code = 1
				nativeExit.ErrorDetail = classified.Error()
				reason = "failed"
				failureReason = "failed"
			}
		}
		if streamErr == nil {
			if reason == "" {
				reason = string(runtimeTerminalState(runtime.ExitResult{
					Code: nativeExit.Code, Signal: nativeExit.Signal, OOMKilled: nativeExit.OOMKilled,
					ErrorDetail: nativeExit.ErrorDetail,
				}))
			}
			_, err := broker.IngestTerminal(context.Background(), eventstream.TerminalParams{
				SessionID: sess.ID, Generation: generation, Timestamp: endedAt,
				Reason: reason, ExitCode: nativeExit.Code, Signal: nativeExit.Signal, Error: nativeExit.ErrorDetail,
			})
			streamErr = errors.Join(streamErr, err)
		}
		ingestMu.Unlock()

		sess.Replay.Close()
		if logWriter != nil {
			if err := logWriter.Close(); err != nil {
				log.Printf("[session %s] warning: close native log failed: %v", sess.ID, err)
			} else {
				log.Printf("[session %s] native log saved: %s", sess.ID, logWriter.Path())
			}
		}
		result := runtime.ExitResult{
			Code: nativeExit.Code, Signal: nativeExit.Signal, OOMKilled: nativeExit.OOMKilled,
			ErrorDetail: nativeExit.ErrorDetail, StartedAt: nativeExit.StartedAt, EndedAt: nativeExit.EndedAt,
			FailureReason: failureReason, ArtifactHash: artifactHash, Err: nativeExit.Err,
		}
		log.Printf("[session %s] native transport exited: code=%d err=%v stream_err=%v replay_bytes=%d", sess.ID, result.Code, result.Err, streamErr, sess.Replay.TotalBytes())
		diagnostics.redactProviderHomes(sess.ID)
		sess.SetCompleted(result.Code)
		if onExit != nil {
			onExit(result, streamErr)
		}
	}()
	return nil
}

func structuredOutputSchema(contract *StructuredOutput) []byte {
	if contract == nil {
		return nil
	}
	return append([]byte(nil), contract.JSONSchema...)
}

func structuredOutputErrorCode(err error) string {
	var structuredErr *durable.Error
	if errors.As(err, &structuredErr) && (structuredErr.Code == durable.CodeStructuredOutputInvalid || structuredErr.Code == durable.CodeStructuredOutputTooLarge) {
		return string(structuredErr.Code)
	}
	return string(durable.CodeStructuredOutputInvalid)
}

func structuredOutputErrorMessage(err error) string {
	if durable.IsCode(err, durable.CodeStructuredOutputTooLarge) {
		return "final structured output exceeded max_bytes"
	}
	return "final structured output did not satisfy the admitted JSON Schema"
}

func nativeGenerationLogID(sessionID string, generation int64) string {
	if generation <= 1 {
		return sessionID
	}
	return fmt.Sprintf("%s.g%d", sessionID, generation)
}

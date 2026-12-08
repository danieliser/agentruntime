// Package eventstream commits native records before publishing them and
// provides race-free stored-then-live replay from durable sequence cursors.
package eventstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

const SchemaVersion = "1.0"

const (
	defaultLiveBuffer = 64
	maxLiveBuffer     = 4096
)

// IngestParams identifies the logical/generation owner of one native record.
type IngestParams struct {
	SessionID  string
	Generation int64
	Record     nativeprotocol.Record
}

// TerminalParams describes AgentD's process-level terminal control event. It
// is appended before the immutable terminal receipt is finalized.
type TerminalParams struct {
	SessionID  string
	Generation int64
	Timestamp  time.Time
	Reason     string
	ExitCode   int
	Signal     string
	Error      string
}

// OutputParams describes the exact, schema-validated final output bytes. The
// event is immutable and committed before the terminal receipt references it.
type OutputParams struct {
	SessionID  string
	Generation int64
	Timestamp  time.Time
	Raw        []byte
}

// ControlParams identifies one caller-idempotent outgoing native operation.
// Payload is the typed command body captured before provider encoding.
type ControlParams struct {
	SessionID      string
	Generation     int64
	IdempotencyKey string
	Timestamp      time.Time
	Kind           string
	Payload        json.RawMessage
}

type ControlBeginResult struct {
	Requested         durable.Event
	AlreadyDispatched bool
}

type ControlProbeResult struct {
	Exists            bool
	AlreadyDispatched bool
}

// Broker is the one canonical append and subscription entry point.
type Broker struct {
	store             durable.Store
	mu                sync.Mutex
	state             map[string]*sessionState
	observerMu        sync.RWMutex
	committedObserver func(durable.Event)
	// persistMedia stores image, audio and document payloads as received.
	// The default (false) stores markers instead; see pkg/mediaredact.
	persistMedia bool
	mediaDataDir string
	// discards caches, per session, whether its request set discard_media.
	discards map[string]bool

	// afterCommit is a fault-injection seam used to prove recovery from the
	// append/publish crash boundary.
	afterCommit func(durable.Event) error
}

type sessionState struct {
	mu             sync.Mutex
	children       *subagentIndex
	nextSubscriber uint64
	subscribers    map[uint64]*liveSubscriber
}

type liveSubscriber struct {
	events chan durable.Event
	done   <-chan struct{}
	mu     sync.RWMutex
	err    error
}

func (subscriber *liveSubscriber) fail(err error) {
	subscriber.mu.Lock()
	subscriber.err = err
	subscriber.mu.Unlock()
}

func (subscriber *liveSubscriber) failure() error {
	subscriber.mu.RLock()
	defer subscriber.mu.RUnlock()
	return subscriber.err
}

// New constructs a broker over the AgentD durable store.
func New(store durable.Store) *Broker {
	return &Broker{store: store, state: make(map[string]*sessionState)}
}

// SetPersistMedia controls media redaction. False (the default) replaces
// image, audio and document payloads with markers in everything the broker
// stores; live subscribers still receive provider records as produced.
// Call it before ingesting events.
func (broker *Broker) SetPersistMedia(persist bool) {
	broker.persistMedia = persist
}

// SetMediaDirectory enables content-addressed storage in preserve mode.
func (broker *Broker) SetMediaDirectory(dataDir string) {
	broker.mediaDataDir = dataDir
}

// discardsMedia reads the session's admitted request, so the choice survives a
// daemon restart without any extra state.
func (broker *Broker) discardsMedia(sessionID string) (bool, error) {
	broker.mu.Lock()
	discard, known := broker.discards[sessionID]
	broker.mu.Unlock()
	if known {
		return discard, nil
	}
	stored, err := broker.store.GetSession(context.Background(), sessionID)
	if durable.IsCode(err, durable.CodeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var manifest struct {
		DiscardMedia bool `json:"discard_media"`
	}
	_ = json.Unmarshal(stored.RequestManifest, &manifest)
	broker.mu.Lock()
	if broker.discards == nil {
		broker.discards = make(map[string]bool)
	}
	broker.discards[sessionID] = manifest.DiscardMedia
	broker.mu.Unlock()
	return manifest.DiscardMedia, nil
}

// storedBytes is the form of raw that may be persisted.
func (broker *Broker) storedBytes(sessionID string, raw []byte) ([]byte, error) {
	if broker.persistMedia {
		discard, err := broker.discardsMedia(sessionID)
		if err != nil {
			return nil, err
		}
		if discard {
			if broker.mediaDataDir == "" {
				out, _ := mediaredact.Discarded(raw)
				return out, nil
			}
			return mediaredact.Discard(raw, broker.mediaDataDir, sessionID)
		}
		if broker.mediaDataDir != "" {
			return mediaredact.Externalize(raw, broker.mediaDataDir, sessionID)
		}
		return raw, nil
	}
	redacted, _ := mediaredact.Record(raw)
	return redacted, nil
}

// A retry may predate this storage format or the current redaction setting.
func sameStoredRecord(stored, incoming []byte) bool {
	if bytes.Equal(stored, incoming) {
		return true
	}
	redacted, changed := mediaredact.Record(incoming)
	if changed && bytes.Equal(stored, redacted) {
		return true
	}
	if bytes.Contains(stored, []byte(mediaredact.DiscardedSourceType)) || bytes.Contains(stored, []byte(mediaredact.DiscardedPrefix)) {
		discarded, changed := mediaredact.Discarded(incoming)
		return changed && bytes.Equal(stored, discarded)
	}
	if !bytes.Contains(stored, []byte("agentd_media")) && !bytes.Contains(stored, []byte("agentd-media:")) {
		return false
	}
	references, changed := mediaredact.References(incoming)
	return changed && bytes.Equal(stored, references)
}

// SetCommittedObserver registers the non-blocking notification used to wake an
// external observer ledger scan. The durable store, not this notification, is
// the delivery authority.
func (broker *Broker) SetCommittedObserver(observer func(durable.Event)) {
	broker.observerMu.Lock()
	broker.committedObserver = observer
	broker.observerMu.Unlock()
}

// Ingest derives one typed envelope, commits it, and only then publishes the
// committed identity to live subscribers.
func (broker *Broker) Ingest(ctx context.Context, params IngestParams) (durable.Event, error) {
	const op = "ingest_native_record"
	if broker == nil || broker.store == nil {
		return durable.Event{}, durable.NewError(durable.CodeInvalidState, op, "durable store is required", nil)
	}
	if params.SessionID == "" || params.Generation < 1 || params.Record.Ordinal < 1 || params.Record.Timestamp.IsZero() {
		return durable.Event{}, durable.NewError(durable.CodeInvalidArgument, op, "session, generation, ordinal, and timestamp are required", nil)
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	// Metadata can improve as a child runs. An exact retry must return its
	// original immutable envelope, rather than re-derive it with newer facts.
	previous, lookupErr := broker.store.GetEventByID(ctx, sourceEventID(params))
	if lookupErr == nil {
		if !sameStoredRecord(previous.Raw, params.Record.Raw) {
			return durable.Event{}, durable.NewError(durable.CodeImmutableConflict, op, "native source position changed", nil)
		}
		return previous, nil
	}
	if !durable.IsCode(lookupErr, durable.CodeNotFound) {
		return durable.Event{}, lookupErr
	}
	storedRaw, err := broker.storedBytes(params.SessionID, params.Record.Raw)
	if err != nil {
		return durable.Event{}, err
	}
	if state.children == nil {
		index, err := loadSubagentIndex(ctx, broker.store, params.SessionID)
		if err != nil {
			return durable.Event{}, err
		}
		state.children = index
	}
	eventType, payload, stream, providerID, err := derive(params.Record)
	if err != nil {
		return durable.Event{}, err
	}
	if providerID != "" {
		generation, lookupErr := broker.store.GetGeneration(ctx, params.SessionID, params.Generation)
		if lookupErr != nil {
			return durable.Event{}, lookupErr
		}
		if params.Record.Provider == nativeprotocol.ProviderCodex && generation.ProviderID != "" && providerID != generation.ProviderID {
			if !strings.HasPrefix(eventType, "subagent.") {
				child := nativeprotocol.TagSubagent(nativeprotocol.DerivedEvent{Type: eventType, Payload: payload}, providerID, "", "")
				eventType, payload = child.Type, child.Payload
			}
			providerID = ""
		}
	}
	if providerID != "" {
		if _, err := broker.store.BindGenerationProvider(ctx, durable.BindGenerationProviderParams{
			SessionID: params.SessionID, Generation: params.Generation,
			ProviderID: providerID, At: params.Record.Timestamp,
		}); err != nil {
			return durable.Event{}, err
		}
	}
	eventType, payload = state.children.apply(eventType, payload)
	storedPayload, err := broker.storedBytes(params.SessionID, payload)
	if err != nil {
		return durable.Event{}, err
	}
	result, err := broker.store.AppendEvent(ctx, durable.AppendEventParams{
		SchemaVersion: SchemaVersion,
		EventID:       sourceEventID(params),
		SessionID:     params.SessionID,
		Generation:    params.Generation,
		Timestamp:     params.Record.Timestamp,
		Type:          eventType,
		Stream:        stream,
		Payload:       storedPayload,
		Raw:           storedRaw,
	})
	if err != nil {
		return durable.Event{}, err
	}
	if !result.Created {
		return result.Event, nil
	}
	if broker.afterCommit != nil {
		if err := broker.afterCommit(result.Event); err != nil {
			return durable.Event{}, err
		}
	}
	live := liveEvent(result.Event, params.Record.Raw, payload)
	broker.publishLiveLocked(state, result.Event, live)
	return live, nil
}

// liveEvent restores the provider's own bytes on a committed event whose
// stored form was redacted. Its raw_sha256 describes the bytes it carries.
func liveEvent(stored durable.Event, raw []byte, payload json.RawMessage) durable.Event {
	if bytes.Equal(stored.Raw, raw) && bytes.Equal(stored.Payload, payload) {
		return stored
	}
	live := stored
	live.Raw = append([]byte(nil), raw...)
	live.Payload = append(json.RawMessage(nil), payload...)
	digest := sha256.Sum256(live.Raw)
	live.RawSHA256 = "sha256:" + hex.EncodeToString(digest[:])
	return live
}

// IngestTerminal commits AgentD's terminal control event through the same
// sequence allocator and live publication path as native records.
func (broker *Broker) IngestTerminal(ctx context.Context, params TerminalParams) (durable.Event, error) {
	const op = "ingest_terminal_event"
	if broker == nil || broker.store == nil {
		return durable.Event{}, durable.NewError(durable.CodeInvalidState, op, "durable store is required", nil)
	}
	if params.SessionID == "" || params.Generation < 1 || params.Timestamp.IsZero() || params.Reason == "" {
		return durable.Event{}, durable.NewError(durable.CodeInvalidArgument, op, "session, generation, timestamp, and reason are required", nil)
	}
	payload := map[string]any{"reason": params.Reason, "exit_code": params.ExitCode}
	if params.Signal != "" {
		payload["signal"] = params.Signal
	}
	if params.Error != "" {
		payload["error"] = params.Error
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return durable.Event{}, durable.NewError(durable.CodeIndeterminate, op, "encode terminal event", err)
	}
	raw, err = broker.storedBytes(params.SessionID, raw)
	if err != nil {
		return durable.Event{}, err
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	result, err := broker.store.AppendEvent(ctx, durable.AppendEventParams{
		SchemaVersion: SchemaVersion, EventID: terminalEventID(params.SessionID, params.Generation),
		SessionID: params.SessionID, Generation: params.Generation, Timestamp: params.Timestamp,
		Type: "session." + params.Reason, Stream: durable.StreamTerminal,
		Payload: raw, Raw: raw,
	})
	if err != nil {
		return durable.Event{}, err
	}
	if !result.Created {
		return result.Event, nil
	}
	if broker.afterCommit != nil {
		if err := broker.afterCommit(result.Event); err != nil {
			return durable.Event{}, err
		}
	}
	broker.publishLocked(state, result.Event)
	return result.Event, nil
}

// IngestOutput commits one exact final JSON artifact through the same durable
// sequence allocator used by provider and lifecycle events.
func (broker *Broker) IngestOutput(ctx context.Context, params OutputParams) (durable.Event, error) {
	const op = "ingest_output_event"
	if broker == nil || broker.store == nil {
		return durable.Event{}, durable.NewError(durable.CodeInvalidState, op, "durable store is required", nil)
	}
	if params.SessionID == "" || params.Generation < 1 || params.Timestamp.IsZero() || len(params.Raw) == 0 || !json.Valid(params.Raw) {
		return durable.Event{}, durable.NewError(durable.CodeInvalidArgument, op, "session, generation, timestamp, and valid JSON output are required", nil)
	}
	// The separately validated JSON artifact must retain its exact schema
	// and bytes in preserve mode, independently of its provider events.
	outputRaw := params.Raw
	if !broker.persistMedia {
		outputRaw, _ = mediaredact.Record(params.Raw)
	} else if discard, err := broker.discardsMedia(params.SessionID); err != nil {
		return durable.Event{}, err
	} else if discard {
		outputRaw, _ = mediaredact.Discarded(params.Raw)
	}
	digest := sha256.Sum256(outputRaw)
	hash := "sha256:" + hex.EncodeToString(digest[:])
	payload, err := json.Marshal(map[string]any{
		"content_type": "application/json",
		"byte_length":  len(outputRaw),
		"sha256":       hash,
	})
	if err != nil {
		return durable.Event{}, durable.NewError(durable.CodeIndeterminate, op, "encode output metadata", err)
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	result, err := broker.store.AppendEvent(ctx, durable.AppendEventParams{
		SchemaVersion: SchemaVersion, EventID: outputEventID(params.SessionID, params.Generation),
		SessionID: params.SessionID, Generation: params.Generation, Timestamp: params.Timestamp,
		Type: "output.final", Stream: durable.StreamTerminal,
		Payload: payload, Raw: append([]byte(nil), outputRaw...),
	})
	if err != nil {
		return durable.Event{}, err
	}
	if !result.Created {
		return result.Event, nil
	}
	if broker.afterCommit != nil {
		if err := broker.afterCommit(result.Event); err != nil {
			return durable.Event{}, err
		}
	}
	broker.publishLocked(state, result.Event)
	return result.Event, nil
}

// BeginControl commits intent before any provider side effect. A completed
// retry is a no-op; requested-without-dispatched is explicitly indeterminate.
func (broker *Broker) BeginControl(ctx context.Context, params ControlParams) (ControlBeginResult, error) {
	if err := validateControlParams(params); err != nil {
		return ControlBeginResult{}, err
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	requested, created, err := broker.appendControlLocked(ctx, state, params, "requested")
	if err != nil {
		return ControlBeginResult{}, err
	}
	if created {
		return ControlBeginResult{Requested: requested}, nil
	}
	_, err = broker.store.GetEventByID(ctx, controlEventID(params, "dispatched"))
	if err == nil {
		return ControlBeginResult{Requested: requested, AlreadyDispatched: true}, nil
	}
	if durable.IsCode(err, durable.CodeNotFound) {
		return ControlBeginResult{}, durable.NewError(durable.CodeIndeterminate, "begin_control", "control intent exists without durable dispatch proof", nil)
	}
	return ControlBeginResult{}, err
}

// ProbeControl performs a read-only idempotency check before a caller claims
// provider transport state. It distinguishes a new control from an exact
// dispatched retry and preserves the requested-without-proof ambiguity rule.
func (broker *Broker) ProbeControl(ctx context.Context, params ControlParams) (ControlProbeResult, error) {
	if err := validateControlParams(params); err != nil {
		return ControlProbeResult{}, err
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	requested, err := broker.store.GetEventByID(ctx, controlEventID(params, "requested"))
	if durable.IsCode(err, durable.CodeNotFound) {
		return ControlProbeResult{}, nil
	}
	if err != nil {
		return ControlProbeResult{}, err
	}
	wantRequested, err := controlPayload(params, "requested")
	if err != nil {
		return ControlProbeResult{}, err
	}
	if !sameStoredRecord(requested.Raw, wantRequested) {
		return ControlProbeResult{}, durable.NewError(durable.CodeImmutableConflict, "probe_control", "idempotency key already identifies a different control", nil)
	}
	wantDispatched, err := controlPayload(params, "dispatched")
	if err != nil {
		return ControlProbeResult{}, err
	}
	dispatched, err := broker.store.GetEventByID(ctx, controlEventID(params, "dispatched"))
	if err == nil {
		if !sameStoredRecord(dispatched.Raw, wantDispatched) {
			return ControlProbeResult{}, durable.NewError(durable.CodeImmutableConflict, "probe_control", "idempotency key already identifies a different dispatch", nil)
		}
		return ControlProbeResult{Exists: true, AlreadyDispatched: true}, nil
	}
	if durable.IsCode(err, durable.CodeNotFound) {
		return ControlProbeResult{}, durable.NewError(durable.CodeIndeterminate, "probe_control", "control intent exists without durable dispatch proof", nil)
	}
	return ControlProbeResult{}, err
}

// CompleteControl commits proof that the command was written to provider
// transport. It must only be called after the write succeeds.
func (broker *Broker) CompleteControl(ctx context.Context, params ControlParams) (durable.Event, error) {
	if err := validateControlParams(params); err != nil {
		return durable.Event{}, err
	}
	state := broker.session(params.SessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	event, _, err := broker.appendControlLocked(ctx, state, params, "dispatched")
	return event, err
}

func (broker *Broker) appendControlLocked(ctx context.Context, state *sessionState, params ControlParams, phase string) (durable.Event, bool, error) {
	payload, err := broker.controlPayload(params, phase)
	if err != nil {
		return durable.Event{}, false, durable.NewError(durable.CodeInvalidArgument, "append_control", "encode control event", err)
	}
	result, err := broker.store.AppendEvent(ctx, durable.AppendEventParams{
		SchemaVersion: SchemaVersion, EventID: controlEventID(params, phase),
		SessionID: params.SessionID, Generation: params.Generation, Timestamp: params.Timestamp,
		Type: "control." + params.Kind + "." + phase, Stream: durable.StreamControl,
		Payload: payload, Raw: payload,
	})
	if err != nil {
		return durable.Event{}, false, err
	}
	if result.Created {
		if broker.afterCommit != nil {
			if err := broker.afterCommit(result.Event); err != nil {
				return durable.Event{}, false, err
			}
		}
		broker.publishLocked(state, result.Event)
	}
	return result.Event, result.Created, nil
}

func (broker *Broker) controlPayload(params ControlParams, phase string) ([]byte, error) {
	payload, err := controlPayload(params, phase)
	if err != nil {
		return nil, err
	}
	return broker.storedBytes(params.SessionID, payload)
}

func controlPayload(params ControlParams, phase string) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{
		"idempotency_key": params.IdempotencyKey, "kind": params.Kind,
		"phase": phase, "command": json.RawMessage(params.Payload),
	})
	if err != nil {
		return nil, durable.NewError(durable.CodeInvalidArgument, "encode_control", "encode control event", err)
	}
	return payload, nil
}

func validateControlParams(params ControlParams) error {
	if params.SessionID == "" || params.Generation < 1 || params.IdempotencyKey == "" || params.Timestamp.IsZero() || params.Kind == "" {
		return durable.NewError(durable.CodeInvalidArgument, "validate_control", "session, generation, idempotency key, timestamp, and kind are required", nil)
	}
	if len(params.Payload) == 0 || !json.Valid(params.Payload) {
		return durable.NewError(durable.CodeInvalidArgument, "validate_control", "control payload must be valid JSON", nil)
	}
	return nil
}

func controlEventID(params ControlParams, phase string) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00control\x00%s\x00%s", params.SessionID, params.Generation, params.IdempotencyKey, phase)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}

func (broker *Broker) publishLocked(state *sessionState, event durable.Event) {
	broker.publishLiveLocked(state, event, event)
}

// publishLiveLocked notifies the observer with the stored event and live
// subscribers with live, which differs only when media was redacted.
func (broker *Broker) publishLiveLocked(state *sessionState, stored, event durable.Event) {
	broker.observerMu.RLock()
	observer := broker.committedObserver
	broker.observerMu.RUnlock()
	if observer != nil {
		observer(stored)
	}
	for id, subscriber := range state.subscribers {
		select {
		case <-subscriber.done:
			delete(state.subscribers, id)
			close(subscriber.events)
		default:
			select {
			case subscriber.events <- event:
			default:
				subscriber.fail(durable.NewError(durable.CodeBackpressure, "publish_live_event", "live subscriber fell behind; reconnect from the last delivered sequence", nil))
				delete(state.subscribers, id)
				close(subscriber.events)
			}
		}
	}
}

func (broker *Broker) session(sessionID string) *sessionState {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	state := broker.state[sessionID]
	if state == nil {
		state = &sessionState{subscribers: make(map[uint64]*liveSubscriber)}
		broker.state[sessionID] = state
	}
	return state
}

// sourceEventID binds an immutable event ID to the source position, not its
// content. A changed record at the same position therefore becomes an explicit
// immutable conflict instead of silently creating a second event.
func sourceEventID(params IngestParams) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00%s\x00%d", params.SessionID, params.Generation, params.Record.Stream, params.Record.Ordinal)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}

func terminalEventID(sessionID string, generation int64) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00terminal", sessionID, generation)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}

func outputEventID(sessionID string, generation int64) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%s\x00%d\x00output.final", sessionID, generation)
	return "evt_" + hex.EncodeToString(digest.Sum(nil))
}

// Forget drops a purged session's in-memory subagent index and closes any
// remaining live subscriptions for it.
func (broker *Broker) Forget(sessionID string) {
	broker.mu.Lock()
	state := broker.state[sessionID]
	delete(broker.state, sessionID)
	delete(broker.discards, sessionID)
	broker.mu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for id, subscriber := range state.subscribers {
		delete(state.subscribers, id)
		close(subscriber.events)
	}
	state.children = nil
}

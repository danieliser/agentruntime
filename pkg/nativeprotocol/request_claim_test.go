package nativeprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// A decision that claimed its request and then found the transport closed
// (the turn ended, or another write retired input while it waited for the
// write gate) must say so: the request is gone and only the caller can end it.
func TestSendFailureAfterTheClaimIsReportedAsClaimed(t *testing.T) {
	tr, w := approvalTransport(t, ProviderCodex)
	tr.observeApproval([]byte(`{"id":42,"method":"item/commandExecution/requestApproval","params":{"command":"echo ok"}}`))
	tr.writeGate <- struct{}{} // another write holds the gate
	result := make(chan error, 1)
	go func() { result <- tr.DecideApproval(context.Background(), json.RawMessage(`42`), "accept") }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, state := tr.LookupRequest(json.RawMessage(`42`)); state == RequestAbsent {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("decision never claimed the request")
		}
		time.Sleep(time.Millisecond)
	}
	tr.retireInput() // the holder's write failed and closed input
	<-tr.writeGate
	err := <-result
	var native *Error
	if !RequestClaimed(err) || !errors.As(err, &native) || native.Code != CodeInvalidState {
		t.Fatalf("err %v, claimed %v", err, RequestClaimed(err))
	}
	if w.Len() != 0 {
		t.Fatalf("wrote %q", w.String())
	}
	if len(tr.PendingApprovals()) != 0 {
		t.Fatal("claimed request still pending")
	}
}

// Refusals before the claim leave the request pending and are not claimed.
func TestRefusalsBeforeTheClaimAreNotClaimed(t *testing.T) {
	tr, _ := approvalTransport(t, ProviderCodex)
	tr.observeApproval([]byte(`{"id":42,"method":"item/commandExecution/requestApproval","params":{"command":"echo ok"}}`))
	for name, err := range map[string]error{
		"unknown id":       tr.DecideApproval(context.Background(), json.RawMessage(`43`), "accept"),
		"invalid decision": tr.DecideApproval(context.Background(), json.RawMessage(`42`), "maybe"),
		"encode":           tr.respond(context.Background(), "test", json.RawMessage(`42`), func(PendingApproval) ([]byte, error) { return nil, errors.New("boom") }),
	} {
		var native *Error
		if err == nil || RequestClaimed(err) || !errors.As(err, &native) {
			t.Fatalf("%s: err %v", name, err)
		}
		if name == "encode" && native.Code != CodeEncode {
			t.Fatalf("encode code %s", native.Code)
		}
	}
	if len(tr.PendingApprovals()) != 1 {
		t.Fatal("a refusal removed the request")
	}
}

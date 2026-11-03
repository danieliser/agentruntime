package nativeprotocol

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

type enteredWriter struct {
	io.WriteCloser
	once    sync.Once
	entered chan struct{}
}

func (w *enteredWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	return w.WriteCloser.Write(p)
}

func TestNativeWriteDeadlineUnblocksPipeAndQueuedWriter(t *testing.T) {
	adapter, _ := NewAdapter(ProviderClaude)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	probe := &enteredWriter{WriteCloser: writer, entered: make(chan struct{})}
	tr := NewStreamTransport(adapter, ProcessIO{Stdin: probe}, RecoveryMetadata{})
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- tr.writeMessages(ctx, "blocked", [][]byte{[]byte("input")}) }()
	<-probe.entered
	queuedCtx, queuedCancel := context.WithCancel(context.Background())
	queuedCancel()
	queued := make(chan error, 1)
	go func() { queued <- tr.writeMessages(queuedCtx, "queued", [][]byte{[]byte("never")}) }()
	select {
	case err := <-queued:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(100 * time.Millisecond):
		cancel()
		writer.Close()
		<-first
		<-queued
		t.Fatal("queued writer ignored cancellation behind a blocked stdin write")
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(100 * time.Millisecond):
		writer.Close()
		<-first
		t.Fatal("blocked stdin write ignored cancellation")
	}
}

type cancellingWriter struct{ cancel context.CancelFunc }

func (w cancellingWriter) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }
func (w cancellingWriter) Close() error                { return nil }
func TestCancelledSuccessfulWriteDoesNotAuthorizeSteerBoundary(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter, _ := NewAdapter(ProviderClaude)
	tr := NewStreamTransport(adapter, ProcessIO{Stdin: cancellingWriter{cancel: cancel}}, RecoveryMetadata{})
	tr.claudeTurnActive = true
	err := tr.writeSteerMessages(ctx, "cancelled-steer", [][]byte{[]byte("input")}, InputSteer)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if tr.pendingSteerBoundaries != 0 {
		t.Fatal("cancelled write authorized a superseded boundary")
	}
}

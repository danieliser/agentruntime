package nativeprotocol

import (
	"context"
	"errors"
	"fmt"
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

type reviewPartialWriter struct {
	calls int
	err   error
	short bool
}

func (w *reviewPartialWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 {
		if w.short {
			return 1, nil
		}
		return 1, w.err
	}
	return len(p), nil
}
func (w *reviewPartialWriter) Close() error { return nil }
func TestReviewPartialInputRetiresTransport(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprint(short), func(t *testing.T) {
			writer := &reviewPartialWriter{err: io.ErrUnexpectedEOF, short: short}
			adapter, _ := NewAdapter(ProviderClaude)
			tr := NewStreamTransport(adapter, ProcessIO{Stdin: writer}, RecoveryMetadata{})
			tr.claudeTurnActive = true
			if err := tr.writeSteerMessages(context.Background(), "partial", [][]byte{[]byte("replacement")}, InputSteer); err == nil {
				t.Error("partial write accepted")
			}
			if tr.pendingSteerBoundaries != 0 {
				t.Error("partial write authorized a steer")
			}
			if err := tr.writeSteerMessages(context.Background(), "retry", [][]byte{[]byte("replacement")}, InputSteer); err == nil {
				t.Error("uncertain input retried")
			}
			if writer.calls != 1 {
				t.Fatalf("wrote %d times after uncertain input", writer.calls)
			}
		})
	}
}

func TestReviewQueuedWriterCannotFollowCancelledInput(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	probe := &enteredWriter{WriteCloser: writer, entered: make(chan struct{})}
	adapter, _ := NewAdapter(ProviderClaude)
	tr := NewStreamTransport(adapter, ProcessIO{Stdin: probe}, RecoveryMetadata{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- tr.writeMessages(ctx, "first", [][]byte{[]byte("partial")}) }()
	<-probe.entered
	second := make(chan error, 1)
	go func() { second <- tr.writeMessages(context.Background(), "second", [][]byte{[]byte("retry")}) }()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := <-second; err == nil {
		t.Fatal("queued retry accepted")
	}
}

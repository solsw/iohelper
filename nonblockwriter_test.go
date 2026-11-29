package iohelper

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// discardWriter accepts every write and never errors.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// errWriter always fails with the given error.
type errWriter struct{ err error }

func (e errWriter) Write(p []byte) (int, error) { return 0, e.err }

func TestNewNonBlockWriter(t *testing.T) {
	if _, err := NewNonBlockWriter(context.Background(), nil, 0, nil); err == nil {
		t.Error("NewNonBlockWriter(nil writer) error = nil, want non-nil")
	}
	// nil ctx must default to context.Background() and not panic.
	nbw, err := NewNonBlockWriter(nil, &bytes.Buffer{}, 0, nil)
	if err != nil {
		t.Fatalf("NewNonBlockWriter(nil ctx) error = %v, want nil", err)
	}
	if _, err := nbw.Write([]byte("x")); err != nil {
		t.Errorf("Write() error = %v, want nil", err)
	}
	if err := nbw.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
}

func TestNonBlockWriter_Write(t *testing.T) {
	var buf bytes.Buffer
	nbw, _ := NewNonBlockWriter(context.Background(), &buf, 0, nil)

	if n, err := nbw.Write([]byte{}); n != 0 || err != nil {
		t.Errorf("Write(empty) = (%d, %v), want (0, nil)", n, err)
	}
	for _, s := range []string{"a", "b", "c"} {
		if n, err := nbw.Write([]byte(s)); n != len(s) || err != nil {
			t.Errorf("Write(%q) = (%d, %v), want (%d, nil)", s, n, err, len(s))
		}
	}
	if err := nbw.Close(); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	// Safe to read buf now: the consumer goroutine has finished (Close waited for it).
	if got := buf.String(); got != "abc" {
		t.Errorf("buffer = %q, want %q", got, "abc")
	}
}

func TestNonBlockWriter_WriteAfterClose(t *testing.T) {
	nbw, _ := NewNonBlockWriter(context.Background(), &bytes.Buffer{}, 0, nil)
	if err := nbw.Close(); err != nil {
		t.Fatalf("Close() error = %v, want nil", err)
	}
	n, err := nbw.Write([]byte("x"))
	if n != 0 || err == nil {
		t.Errorf("Write after Close = (%d, %v), want (0, non-nil)", n, err)
	}
	// Close is idempotent.
	if err := nbw.Close(); err != nil {
		t.Errorf("second Close() error = %v, want nil", err)
	}
}

func TestNonBlockWriter_OnError(t *testing.T) {
	sentinel := errors.New("boom")
	nbw, _ := NewNonBlockWriter(context.Background(), errWriter{err: sentinel}, 1, func(error) bool { return true })

	nbw.Write([]byte("x"))
	err := nbw.Close()
	if !errors.Is(err, sentinel) {
		t.Errorf("Close() error = %v, want it to wrap %v", err, sentinel)
	}
	if _, lerr := nbw.LastResult(); !errors.Is(lerr, sentinel) {
		t.Errorf("LastResult() error = %v, want it to wrap %v", lerr, sentinel)
	}
	// Once closed by onError, Write reports closed.
	if _, werr := nbw.Write([]byte("y")); werr == nil {
		t.Error("Write after onError-close error = nil, want non-nil")
	}
}

func TestNonBlockWriter_ContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	nbw, _ := NewNonBlockWriter(ctx, discardWriter{}, 1, nil)
	cancel()
	nbw.Write([]byte("x"))
	if err := nbw.Close(); !errors.Is(err, context.Canceled) {
		t.Errorf("Close() error = %v, want context.Canceled", err)
	}
}

func TestNonBlockWriter_CancelWhileDestinationBlocked(t *testing.T) {
	for _, name := range []string{"space available", "queue full"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				release := make(chan struct{})
				nbw, _ := NewNonBlockWriter(ctx, writerFunc(func(p []byte) (int, error) {
					<-release
					return len(p), nil
				}), 1, nil)
				defer nbw.Close()
				defer close(release)
				defer cancel()
				nbw.Write([]byte("in flight"))
				synctest.Wait()

				if name == "queue full" {
					nbw.Write([]byte("queued"))
				} else {
					cancel()
				}
				result := make(chan lastResult, 1)
				go func() {
					n, err := nbw.Write([]byte("next"))
					result <- lastResult{n: n, err: err}
				}()
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case r := <-result:
					if r.n != 0 || !errors.Is(r.err, context.Canceled) {
						t.Errorf("Write = (%d, %v), want (0, context.Canceled)", r.n, r.err)
					}
				default:
					t.Error("Write still blocked after cancellation")
				}
			})
		})
	}
}

func TestNonBlockWriter_CloseImmediatelyAfterCancel(t *testing.T) {
	for range 64 {
		ctx, cancel := context.WithCancel(context.Background())
		nbw, _ := NewNonBlockWriter(ctx, discardWriter{}, 1, nil)
		cancel()
		if err := nbw.Close(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Close = %v, want context.Canceled", err)
		}
	}
}

func TestNonBlockWriter_CloseReleasesAbortedQueue(t *testing.T) {
	fail := make(chan struct{})
	sentinel := errors.New("write failed")
	nbw, _ := NewNonBlockWriter(nil, writerFunc(func([]byte) (int, error) {
		<-fail
		return 0, sentinel
	}), 1, func(error) bool { return true })
	nbw.Write([]byte("in flight"))
	nbw.Write([]byte("queued"))
	close(fail)
	if err := nbw.Close(); !errors.Is(err, sentinel) {
		t.Fatalf("Close = %v, want %v", err, sentinel)
	}
	if n := len(nbw.ch); n != 0 {
		t.Errorf("closed writer retains %d queued payloads", n)
	}
}

// TestNonBlockWriter_ContextCancelIdle verifies that cancelling the context
// closes the writer even when it is idle (no pending data, Close not called),
// rather than leaking the consumer goroutine.
func TestNonBlockWriter_ContextCancelIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	nbw, _ := NewNonBlockWriter(ctx, discardWriter{}, 0, nil)
	defer nbw.Close()
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := nbw.LastResult(); errors.Is(err, context.Canceled) {
			return // consumer reacted to idle cancellation
		}
		if time.Now().After(deadline) {
			t.Fatal("consumer did not react to idle ctx cancellation within 1s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNonBlockWriter_LastResultInitial(t *testing.T) {
	nbw, _ := NewNonBlockWriter(context.Background(), &bytes.Buffer{}, 0, nil)
	defer nbw.Close()
	if n, err := nbw.LastResult(); n != 0 || err != nil {
		t.Errorf("LastResult() = (%d, %v), want (0, nil)", n, err)
	}
}

func TestNonBlockWriter_IsWriting(t *testing.T) {
	nbw, _ := NewNonBlockWriter(context.Background(), &bytes.Buffer{}, 0, nil)
	defer nbw.Close()
	if nbw.IsWriting() {
		t.Error("IsWriting() = true before any write, want false")
	}
}

// TestNonBlockWriter_ConcurrentWriteClose stresses the race between concurrent
// Write calls and Close. Before the send/close fix this panicked intermittently
// with "send on closed channel". A small buffer maximizes contention.
// Run with -race (CGO_ENABLED=1) for full coverage of data races.
func TestNonBlockWriter_ConcurrentWriteClose(t *testing.T) {
	for i := 0; i < 300; i++ {
		nbw, _ := NewNonBlockWriter(context.Background(), discardWriter{}, 1, nil)
		var wg sync.WaitGroup
		wg.Add(3)
		for w := 0; w < 2; w++ {
			go func() {
				defer wg.Done()
				for j := 0; j < 50; j++ {
					nbw.Write([]byte("x"))
				}
			}()
		}
		go func() {
			defer wg.Done()
			nbw.Close()
		}()
		wg.Wait()
		if err := nbw.Close(); err != nil {
			t.Fatalf("Close() error = %v, want nil", err)
		}
	}
}

// TestNonBlockWriter_DoesNotBlock verifies Write returns promptly even when the
// wrapped writer is slow, up to the buffer capacity.
func TestNonBlockWriter_DoesNotBlock(t *testing.T) {
	slow := writerFunc(func(p []byte) (int, error) {
		time.Sleep(50 * time.Millisecond)
		return len(p), nil
	})
	nbw, _ := NewNonBlockWriter(context.Background(), slow, 16, nil)
	defer nbw.Close()

	start := time.Now()
	for i := 0; i < 8; i++ {
		nbw.Write([]byte("x"))
	}
	if elapsed := time.Since(start); elapsed > 40*time.Millisecond {
		t.Errorf("8 writes took %v, expected near-instant (non-blocking)", elapsed)
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

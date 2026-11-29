package iohelper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"

	"github.com/solsw/errorhelper"
)

type lastResult struct {
	n   int
	err error
}

// NonBlockWriter is a wrapper around [io.Writer] that does not block on [io.Writer.Write] call.
// NonBlockWriter implements [io.WriteCloser] interface.
// To gracefully wait for the wrapped [io.Writer] to finish writing,
// [NonBlockWriter.Close] method must be called (typically by [defer] statement).
//
// [defer]: https://go.dev/ref/spec#Defer_statements
type NonBlockWriter struct {
	ctx       context.Context
	wr        io.Writer
	ch        chan []byte
	quit      chan struct{}
	mu        sync.RWMutex
	lr        atomic.Pointer[lastResult]
	done      sync.WaitGroup
	closed    atomic.Bool
	onceClose sync.Once
	onceQuit  sync.Once
	writing   atomic.Bool
}

// NewNonBlockWriter creates a new [NonBlockWriter].
// 'ctx' - context that, when its [context.Context.Err] becomes non-nil, closes the [NonBlockWriter]
// (defaults to [context.Background] if nil).
// 'w' - wrapped [io.Writer].
// 'size' - buffer size of the underlying chan []byte (defaults to [math.MaxInt16] if zero or negative).
// 'onError' (if not nil) is called if the wrapped [io.Writer.Write] returns an error.
// It runs on the writer goroutine. Use a separate destination for diagnostics.
// Calling Close from onError would wait for the callback itself.
// If 'onError' returns true (or ctx.Err() returns a non-nil error), [NonBlockWriter] is closed
// and any remaining non-written data is discarded by [NonBlockWriter.Close] method.
func NewNonBlockWriter(ctx context.Context, w io.Writer, size int, onError func(error) bool) (*NonBlockWriter, error) {
	if w == nil {
		return nil, errorhelper.CallerError(errors.New("nil writer"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if size < 1 {
		size = math.MaxInt16
	}
	newnbw := NonBlockWriter{
		ctx:  ctx,
		wr:   w,
		ch:   make(chan []byte, size),
		quit: make(chan struct{}),
	}
	newnbw.done.Add(1)
	go func(nbw *NonBlockWriter) {
		defer nbw.done.Done()
		for {
			select {
			case <-nbw.ctx.Done():
				// React to cancellation even while idle, so a cancelled context
				// always closes the writer instead of leaking this goroutine.
				nbw.lr.Store(&lastResult{err: nbw.ctx.Err()})
				nbw.shutdown()
				return
			case bb, ok := <-nbw.ch:
				if ctxErr := nbw.ctx.Err(); ctxErr != nil {
					nbw.lr.Store(&lastResult{err: ctxErr})
					nbw.shutdown()
					return
				}
				if !ok {
					// Close drained the queue without cancellation.
					return
				}
				nbw.writing.Store(true)
				n, err := nbw.wr.Write(bb)
				nbw.lr.Store(&lastResult{n: n, err: err})
				nbw.writing.Store(false)
				if err != nil && onError != nil && onError(err) {
					nbw.shutdown()
					return
				}
			}
		}
	}(&newnbw)
	return &newnbw, nil
}

// shutdown marks the NonBlockWriter as closed and wakes any blocked Write call.
// It is safe to call from multiple goroutines and more than once.
func (nbw *NonBlockWriter) shutdown() {
	nbw.closed.Store(true)
	nbw.onceQuit.Do(func() { close(nbw.quit) })
}

// closedError builds the error reported by Write once the NonBlockWriter is closed,
// wrapping the last wrapped-writer error (if any).
func (nbw *NonBlockWriter) closedError() error {
	if lr := nbw.lr.Load(); lr != nil && lr.err != nil {
		return fmt.Errorf("NonBlockWriter is closed: %w", lr.err)
	}
	return errors.New("NonBlockWriter is closed")
}

// Write implements the [io.Writer] interface.
// Write does not block on the wrapped [io.Writer.Write] call, but it does block
// if the underlying buffer (see 'size' in [NewNonBlockWriter]) is full,
// until the wrapped [io.Writer] drains it or 'nbw' is closed.
// Write returns an error only if 'nbw' is closed.
// An error (if any) returned by the wrapped [io.Writer.Write] call is returned
// by [NonBlockWriter.Close] or [NonBlockWriter.LastResult] methods.
func (nbw *NonBlockWriter) Write(p []byte) (int, error) {
	if nbw.closed.Load() {
		return 0, nbw.closedError()
	}
	if err := nbw.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	// since the same slice may be passed to this method in separate calls (e.g. as [log.Println] does),
	// the current contents of 'p' must be copied to a new local slice
	// fmt.Printf("%p\n", p) <- prints the same address when NonBlockWriter is passed to log.SetOutput
	locp := make([]byte, len(p))
	// fmt.Printf("%p\n", locp) <- prints different addresses
	copy(locp, p)
	// The read lock is held across the channel send so that Close (which takes the
	// write lock before closing 'ch') cannot close the channel while a send is in
	// flight - that prevents a "send on closed channel" panic. The 'quit' branch
	// guarantees the send never blocks forever once shutdown has begun.
	nbw.mu.RLock()
	defer nbw.mu.RUnlock()
	if nbw.closed.Load() {
		return 0, nbw.closedError()
	}
	select {
	case nbw.ch <- locp:
		return len(p), nil
	case <-nbw.quit:
		return 0, nbw.closedError()
	case <-nbw.ctx.Done():
		return 0, nbw.ctx.Err()
	}
}

// Close waits for the wrapped [io.Writer] to finish writing
// and returns the error (if any) returned by the last wrapped [io.Writer.Write] call.
// If cancellation stops the worker, Close returns the context error.
// Close implements the [io.Closer] interface.
func (nbw *NonBlockWriter) Close() error {
	nbw.onceClose.Do(func() {
		nbw.shutdown()
		// Acquiring the write lock waits for every in-flight Write to leave its
		// send; afterwards no goroutine can be sending, so closing 'ch' is safe
		// and lets the consumer goroutine drain buffered data and exit.
		nbw.mu.Lock()
		close(nbw.ch)
		nbw.mu.Unlock()
		nbw.done.Wait()
		// An aborted worker can leave payloads in the closed channel.
		nbw.ch = nil
	})
	if lr := nbw.lr.Load(); lr != nil {
		return lr.err
	}
	return nil
}

// LastResult returns result of the last wrapped [io.Writer.Write] call.
// If cancellation stopped the worker, it returns zero and the context error.
func (nbw *NonBlockWriter) LastResult() (int, error) {
	if lr := nbw.lr.Load(); lr != nil {
		return lr.n, lr.err
	}
	return 0, nil
}

// IsWriting reports whether the wrapped [io.Writer] is in the writing phase or not.
func (nbw *NonBlockWriter) IsWriting() bool {
	return nbw.writing.Load()
}

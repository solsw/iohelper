# iohelper
[![Go Reference](https://pkg.go.dev/badge/github.com/solsw/iohelper.svg)](https://pkg.go.dev/github.com/solsw/iohelper)
[![GitHub](https://img.shields.io/badge/github--green?logo=github)](https://github.com/solsw/iohelper)

Helpers for Go's [`io`](https://pkg.go.dev/io) package.

| Type | Purpose |
| --- | --- |
| [`CheckWriter`](#checkwriter) | Run a `check` callback before every write (e.g. to rotate or replace the destination). |
| [`NilSafeWriter`](#nilsafewriter) | Silently discard writes when the wrapped writer is `nil`. |
| [`NonBlockWriter`](#nonblockwriter) | Queue writes for a background goroutine. Callers wait when the queue fills. |

## Installation

```sh
go get github.com/solsw/iohelper
```

```go
import "github.com/solsw/iohelper"
```

## CheckWriter

`CheckWriter` calls a `check` function before each `Write` on the underlying
`io.Writer`. The callback receives a pointer to the wrapped writer, so it may
inspect or **replace** the destination — useful for log rotation, failover, or
validating the payload.

`NewCheckWriter` requires a non-nil writer and callback. A callback error
makes `Write` return zero bytes and a wrapped error. When the check succeeds,
`Write` forwards the payload to the current destination and returns its result.

> `CheckWriter` is not safe for concurrent use.

```go
// Open the daily log on the first write and rotate when the UTC date changes.
var current *os.File
defer func() {
	if current != nil {
		current.Close()
	}
}()
cw, err := iohelper.NewCheckWriter(io.Discard, func(w *io.Writer, _ []byte) error {
	name := time.Now().UTC().Format("20060102") + ".log"
	if current != nil && current.Name() == name {
		return nil
	}
	next, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0664)
	if err != nil {
		return err
	}
	previous := current
	current = next
	*w = next
	if previous != nil {
		return previous.Close()
	}
	return nil
})
if err != nil {
	log.Print(err)
	return
}
if _, err := fmt.Fprintln(cw, "hello"); err != nil {
	log.Print(err)
}
```

## NilSafeWriter

`NewNilSafeWriter(nil)` and the zero value of `NilSafeWriter` both discard
the payload and return `(len(p), nil)`. Given a destination, the wrapper
forwards each call and returns its byte count and error. A typed nil pointer
stored in an `io.Writer` still receives the call under Go's interface rules.

```go
var dst io.Writer // may be nil

w := iohelper.NewNilSafeWriter(dst)
w.Write([]byte("safe even if dst is nil")) // no panic, no error
```

## NonBlockWriter

`NonBlockWriter` implements `io.WriteCloser`. Its single worker sends queued
payloads to the destination in the order it receives them. For a nonempty
payload, a successful `Write(p)` means the queue accepted a copy of `p`.
The caller can reuse the slice as soon as `Write` returns.

```go
func NewNonBlockWriter(
	ctx context.Context,
	w io.Writer,
	size int,
	onError func(error) bool,
) (*NonBlockWriter, error)
```

- `ctx` — when `ctx.Err()` becomes non-nil, the writer is closed and any
  remaining buffered data is discarded. Defaults to `context.Background()` if `nil`.
- `w` — the wrapped writer. `NewNonBlockWriter` returns an error if it is `nil`.
- `size` — maximum number of queued payloads, in addition to the write in
  progress. Zero or a negative value selects the default of 32,767 entries.
- `onError` — called (if not `nil`) when the wrapped `Write` returns an error.
  The callback runs on the writer's worker goroutine. Send diagnostics to a
  separate destination. Return `true` to stop the worker and discard queued data.
  Returning `false` or omitting the callback lets the worker continue after an error.
  Calling `Close` on this writer from the callback would wait for the callback itself.

### Writing and shutdown

When the queue is full, `Write` waits for a slot, closure, or context
cancellation. Cancellation wakes blocked producers even while the destination
is stalled. After shutdown, new calls to `Write` return zero bytes and an error.

| How the worker stops | What happens to queued writes | What `Close()` returns |
| --- | --- | --- |
| Explicit `Close()` | Drains accepted writes in order. | The error from the final destination write, or `nil` if there were no writes. |
| Context cancellation | Skips remaining writes after any in-progress destination call returns. | `ctx.Err()` |
| `onError` returns `true` | Skips writes queued after the failed write. | The destination error passed to the callback. |

Call `Close` in all three cases. It waits for the worker, releases the queue,
and returns the same result on repeated calls. The caller owns the destination
and can close it after `NonBlockWriter.Close` returns.

`LastResult()` initially returns `(0, nil)`. Each completed destination write
replaces the previous result. For example, if a write fails and the next one
succeeds, a graceful `Close` returns `nil`. Use `onError` to observe each
failure. When cancellation stops the worker, `LastResult()` returns
`(0, ctx.Err())`. `IsWriting()` reports whether a destination call is in progress.

### Example

```go
ctx := context.Background()
errorsLog := log.New(os.Stderr, "", log.LstdFlags)
nbw, err := iohelper.NewNonBlockWriter(ctx, os.Stdout, 0, func(err error) bool {
	errorsLog.Println("write failed:", err)
	return true // close on first error
})
if err != nil {
	errorsLog.Println(err)
	return
}
defer func() {
	if err := nbw.Close(); err != nil {
		errorsLog.Println("close:", err)
	}
}()

logger := log.New(nbw, "", log.LstdFlags)
for i := range 8 {
	logger.Println(i)
}
```

## Testing

```sh
go test ./...
go test -race ./...   # requires CGO_ENABLED=1
```

The race detector needs a C toolchain (`CGO_ENABLED=1`); run it in CI to fully
exercise `NonBlockWriter`'s concurrency.

# iohelper
[![Go Reference](https://pkg.go.dev/badge/github.com/solsw/iohelper.svg)](https://pkg.go.dev/github.com/solsw/iohelper)
[![GitHub](https://img.shields.io/badge/github--green?logo=github)](https://github.com/solsw/iohelper)

Helpers for Go's [`io`](https://pkg.go.dev/io) package.

The package provides three `io.Writer` wrappers:

| Type | Purpose |
| --- | --- |
| [`CheckWriter`](#checkwriter) | Run a `check` callback before every write (e.g. to rotate or replace the destination). |
| [`NilSafeWriter`](#nilsafewriter) | Silently discard writes when the wrapped writer is `nil`. |
| [`NonBlockWriter`](#nonblockwriter) | Write asynchronously so the caller is not blocked by a slow destination. |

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

`NewCheckWriter` returns an error if either `w` or `check` is `nil`. If `check`
returns an error, that error is returned by `Write` and nothing is written.

> `CheckWriter` is not safe for concurrent use.

```go
// Rotate to a new daily log file whenever the date changes.
cw, err := iohelper.NewCheckWriter(f, func(w *io.Writer, p []byte) error {
	name := time.Now().UTC().Format("20060102") + ".log"
	cur := (*w).(*os.File)
	if filepath.Base(cur.Name()) == name {
		return nil
	}
	cur.Close()
	*w, err = os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0664)
	return err
})
if err != nil {
	// handle err
}
fmt.Fprintln(cw, "hello")
```

## NilSafeWriter

`NilSafeWriter` wraps an `io.Writer` that may be `nil`. When the wrapped writer
is `nil`, `Write` reports the bytes as written (`len(p), nil`) but discards them;
otherwise it forwards the call. This avoids `nil`-checks at every call site.

```go
var dst io.Writer // may be nil

w := iohelper.NewNilSafeWriter(dst)
w.Write([]byte("safe even if dst is nil")) // no panic, no error
```

## NonBlockWriter

`NonBlockWriter` wraps an `io.Writer` and performs the actual writes on a
background goroutine, so `Write` does not block on a slow destination. It
implements `io.WriteCloser`.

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
- `size` — capacity of the internal buffer (a `chan []byte`). Defaults to
  `math.MaxInt16` if zero or negative.
- `onError` — called (if not `nil`) when the wrapped `Write` returns an error.
  Returning `true` closes the writer and discards remaining data.

### Semantics

- **Non-blocking, with a caveat.** `Write` never blocks on the wrapped
  `io.Writer.Write` call. It *does* block when the internal buffer is full, until
  the wrapped writer drains it or the `NonBlockWriter` is closed.
- **Errors are asynchronous.** `Write` returns an error only when the
  `NonBlockWriter` is closed. An error from the wrapped writer is reported by
  `Close` or `LastResult`, not by the `Write` that produced the data.
- **Always `Close`.** `Close` waits for the wrapped writer to finish the buffered
  data and returns the last wrapped-write error. It is idempotent and safe to
  `defer`.
- `LastResult` returns the `(n, err)` of the most recent wrapped `Write`.
- `IsWriting` reports whether a wrapped `Write` is currently in progress.

### Example

```go
ctx := context.Background()
nbw, err := iohelper.NewNonBlockWriter(ctx, os.Stdout, 0, func(err error) bool {
	log.Println("write failed:", err)
	return true // close on first error
})
if err != nil {
	// handle err
}
defer func() {
	if err := nbw.Close(); err != nil {
		log.Println("close:", err)
	}
}()

log.SetOutput(nbw)
for i := range 8 {
	log.Println(i) // returns immediately, even if the destination is slow
}
```

## Testing

```sh
go test ./...
go test -race ./...   # requires CGO_ENABLED=1
```

The race detector needs a C toolchain (`CGO_ENABLED=1`); run it in CI to fully
exercise `NonBlockWriter`'s concurrency.

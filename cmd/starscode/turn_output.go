package main

import (
	"bytes"
	"context"
	"io"
	"time"
)

const turnDiagnosticTimeout = 200 * time.Millisecond

// turnOutput waits for each write in order until cancellation. A blocked
// system write may outlive the command, so it owns its bytes until it returns.
type turnOutput struct {
	ctx       context.Context
	writer    io.Writer
	abandoned bool
}

func newTurnOutput(ctx context.Context, writer io.Writer) *turnOutput {
	if output, ok := writer.(*turnOutput); ok {
		return output
	}
	return &turnOutput{ctx: ctx, writer: writer}
}

func (o *turnOutput) Write(p []byte) (int, error) {
	return o.write(o.ctx, p)
}

func (o *turnOutput) write(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	data := bytes.Clone(p)
	go func() {
		n, err := o.writer.Write(data)
		done <- result{n, err}
	}()
	select {
	case written := <-done:
		return written.n, written.err
	case <-ctx.Done():
		select {
		case written := <-done:
			return written.n, written.err
		default:
			o.abandoned = true
			return 0, ctx.Err()
		}
	}
}

// report gives a usable diagnostic channel time to print after the CLI context
// has ended. Never start a second write behind one that could still be blocked.
func (o *turnOutput) report(message string) {
	if o.abandoned {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnDiagnosticTimeout)
	defer cancel()
	_, _ = o.write(ctx, []byte(message))
}

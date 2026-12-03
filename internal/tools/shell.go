package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

const (
	shellOutputPart   = 24000
	shellOutputMarker = "\n...[middle output omitted]...\n"
)

var errShellToolTimeout = errors.New("shell tool timeout (timeout_seconds)")

type limitedOutput struct {
	mu         sync.Mutex
	digest     hash.Hash
	head, tail []byte
	total      int
	updates    chan struct{}
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	w.digest.Write(p)
	w.total += n
	if len(w.head) < shellOutputPart {
		keep := min(shellOutputPart-len(w.head), len(p))
		w.head = append(w.head, p[:keep]...)
		p = p[keep:]
	}
	if len(p) > 0 {
		if len(p) > shellOutputPart {
			p = p[len(p)-shellOutputPart:]
		}
		w.tail = append(w.tail, p...)
		if len(w.tail) > shellOutputPart {
			w.tail = w.tail[len(w.tail)-shellOutputPart:]
		}
	}
	select {
	case w.updates <- struct{}{}:
	default: // A pending notification will read the latest snapshot.
	}
	return n, nil
}

func (w *limitedOutput) reportProgress(ctx context.Context, progress func(string)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.updates:
		}
		w.mu.Lock()
		snapshot := w.text()
		w.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		progress(BoundText(snapshot, 2000))
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (w *limitedOutput) text() string {
	marker := ""
	if w.total > 2*shellOutputPart {
		marker = shellOutputMarker
	}
	return strings.ToValidUTF8(string(w.head)+marker+string(w.tail), "�")
}

func (w *limitedOutput) result(fields map[string]any, code, maxOutput int) JSONResult {
	w.mu.Lock()
	output := w.text()
	truncated := w.total > 2*shellOutputPart
	outputDigest := [sha256.Size]byte(w.digest.Sum(nil))
	head, tail, keep := output, output, len(output)/2
	if truncated {
		split := len(strings.ToValidUTF8(string(w.head), "�"))
		head, tail = output[:split], output[split+len(shellOutputMarker):]
		keep = max(len(head), len(tail))
	}
	w.mu.Unlock()

	fields["exit_code"] = code
	failed := code != 0 || fields["error"] != nil
	metadata, _ := json.Marshal(fields)
	digest := sha256.Sum256(append(metadata, outputDigest[:]...))
	fields["output"] = output
	fields["truncated"] = truncated
	fitShellOutput(fields, maxOutput, head, tail, keep)
	return JSONResult{
		Value:        fields,
		Failed:       failed,
		digest:       digest,
		outputDigest: outputDigest,
	}
}

func fitShellOutput(fields map[string]any, maxOutput int, head, tail string, keep int) {
	if maxOutput <= 0 {
		return
	}
	if encoded, _ := json.Marshal(fields); len(encoded) <= maxOutput {
		return
	}
	fields["truncated"] = true
	fields["output"] = ""
	if encoded, _ := json.Marshal(fields); len(encoded) > maxOutput {
		fitShellDiagnostics(fields, maxOutput)
		return
	}
	best := ""
	for low, high := 0, keep; low <= high; {
		n := low + (high-low)/2
		end, start := min(n, len(head)), max(0, len(tail)-n)
		for end > 0 && end < len(head) && !utf8.RuneStart(head[end]) {
			end--
		}
		for start < len(tail) && !utf8.RuneStart(tail[start]) {
			start++
		}
		candidate := head[:end] + shellOutputMarker + tail[start:]
		fields["output"] = candidate
		if encoded, _ := json.Marshal(fields); len(encoded) <= maxOutput {
			best = candidate
			low = n + 1
		} else {
			high = n - 1
		}
	}
	fields["output"] = best
}

func fitShellDiagnostics(fields map[string]any, maxOutput int) {
	for _, key := range []string{"cleanup_error", "output_error", "error"} {
		message, ok := fields[key].(string)
		if !ok {
			continue
		}
		delete(fields, key)
		if encoded, _ := json.Marshal(fields); len(encoded) > maxOutput {
			continue
		}
		best := ""
		for low, high := 1, len(message); low <= high; {
			n := low + (high-low)/2
			end := n
			for end > 0 && end < len(message) && !utf8.RuneStart(message[end]) {
				end--
			}
			fields[key] = message[:end]
			if encoded, _ := json.Marshal(fields); len(encoded) <= maxOutput {
				best = message[:end]
				low = n + 1
			} else {
				high = n - 1
			}
		}
		if best != "" {
			fields[key] = best
		} else {
			delete(fields, key)
		}
		return
	}
	// A budget that fits only the status fields can omit the empty output.
	delete(fields, "output")
}

func shellToolContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(timeout, func() { cancel(errShellToolTimeout) })
	return ctx, func() {
		timer.Stop()
		cancel(nil)
	}
}

func runShell(parentCtx context.Context, e Env, raw json.RawMessage, maxOutput int) (any, error) {
	var a struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout_seconds"`
	}
	if err := Decode(raw, &a); err != nil {
		return nil, err
	}
	if a.Command == "" {
		return nil, errors.New("command is required")
	}
	if a.Timeout <= 0 {
		a.Timeout = 120
	}
	if a.Timeout > 600 {
		a.Timeout = 600
	}
	ctx, cancel := shellToolContext(parentCtx, time.Duration(a.Timeout)*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		shell, err := exec.LookPath("pwsh")
		if err != nil {
			shell = "powershell.exe"
		}
		cmd = exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", a.Command)
	} else {
		cmd = exec.Command("sh", "-c", a.Command)
	}
	cmd.Dir = e.Workspace
	reader, writer, err := proctree.OutputPipe()
	if err != nil {
		return nil, err
	}
	return executeShell(ctx, cmd, reader, writer, e.Progress, maxOutput)
}

func executeShell(ctx context.Context, cmd *exec.Cmd, reader io.ReadCloser, writer *os.File, progress func(string), maxOutput int) (JSONResult, error) {
	output := limitedOutput{digest: sha256.New()}
	result := make(map[string]any)
	cmd.Stdout, cmd.Stderr = writer, writer
	var process *proctree.Process
	err := context.Cause(ctx)
	if err == nil {
		process, err = proctree.Start(cmd)
	}
	_ = writer.Close()
	if err != nil {
		_ = reader.Close()
		if cause := context.Cause(ctx); cause != nil {
			setShellFailure(cause, result)
			return output.result(result, -1, maxOutput), nil
		}
		return JSONResult{}, err
	}

	defer process.Release()
	progressCtx, stopProgress := context.WithCancel(ctx)
	defer stopProgress()
	var progressDone chan struct{}
	if progress != nil {
		progressDone = make(chan struct{})
		output.updates = make(chan struct{}, 1)
		go func() {
			defer close(progressDone)
			output.reportProgress(progressCtx, progress)
		}()
	}
	drained := make(chan struct{})
	var copyErr error
	go func() {
		defer close(drained)
		defer reader.Close()
		defer stopProgress()
		_, copyErr = io.Copy(&output, reader)
	}()

	deadline, cause := waitForShell(ctx, process.Done(), drained)
	code := -1
	forcedClose := false
	if cause != nil {
		setShellFailure(cause, result)
		code, forcedClose = stopShell(ctx, process, reader, drained, deadline, result)
	} else {
		state, waitErr := process.Wait()
		if state != nil {
			code = state.ExitCode()
		}
		var exitErr *exec.ExitError
		if waitErr != nil && !errors.As(waitErr, &exitErr) {
			result["error"] = fmt.Sprintf("wait for shell: %v", waitErr)
		}
	}
	select {
	case <-drained:
		if copyErr != nil && !(forcedClose && errors.Is(copyErr, os.ErrClosed)) {
			result["output_error"] = copyErr.Error()
			if result["error"] == nil {
				result["error"] = fmt.Sprintf("read shell output: %v", copyErr)
				if code == 0 {
					result["status"] = "output_read_error"
				}
			}
		}
	default:
	}
	stopProgress()
	if progressDone != nil {
		// A callback can block indefinitely. Let fast callbacks finish without
		// using up the teardown deadline waiting for a slow one.
		timer := time.NewTimer(min(20*time.Millisecond, time.Until(deadline)))
		defer timer.Stop()
		select {
		case <-progressDone:
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	return output.result(result, code, maxOutput), nil
}

// Wait for the root independently of its output pipe. Cmd.WaitDelay can hide
// a pipe timeout behind a nonzero exit, and its timer starts after Cmd.Cancel.
func waitForShell(ctx context.Context, exited, drained <-chan struct{}) (time.Time, error) {
	select {
	case <-ctx.Done():
		return proctree.TeardownDeadline(ctx), context.Cause(ctx)
	case <-exited:
	}
	deadline := proctree.TeardownDeadline(ctx)
	drainDeadline := time.Now().Add(time.Second)
	if deadline.Before(drainDeadline) {
		drainDeadline = deadline
	}
	timer := time.NewTimer(time.Until(drainDeadline))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return proctree.TeardownDeadline(ctx), context.Cause(ctx)
	case <-drained:
		if cause := context.Cause(ctx); cause != nil {
			return proctree.TeardownDeadline(ctx), cause
		}
		return deadline, nil
	case <-timer.C:
		if err := context.Cause(ctx); err != nil {
			return proctree.TeardownDeadline(ctx), err
		}
		select {
		case <-drained:
			return deadline, nil
		default:
			return deadline, exec.ErrWaitDelay
		}
	}
}

func stopShell(ctx context.Context, process *proctree.Process, reader io.Closer, drained <-chan struct{}, deadline time.Time, result map[string]any) (int, bool) {
	ctx, cancel := proctree.TeardownContext(ctx, deadline)
	defer cancel()
	termination := process.TerminateContext(ctx)
	cleanupErr := termination.Err
	drainTimedOut := false
	select {
	case <-drained:
	case <-ctx.Done():
		select {
		case <-drained:
		default:
			drainTimedOut = true
			go reader.Close()
			cleanupErr = errors.Join(cleanupErr, errors.New("shell output drain exceeded the teardown deadline"))
		}
	}
	select {
	case <-process.Done():
	case <-ctx.Done():
	}
	code := -1
	scope := termination.Scope
	select {
	case <-process.Done():
		state, err := process.WaitContext(ctx)
		if state != nil {
			code = state.ExitCode()
			if drainTimedOut {
				scope = proctree.RootOnly
			}
		} else {
			scope = proctree.Unconfirmed
			cleanupErr = errors.Join(cleanupErr, err)
		}
	default:
		scope = proctree.Unconfirmed
		cleanupErr = errors.Join(cleanupErr, errors.New("shell process wait exceeded the teardown deadline"))
	}
	result["cleanup_scope"] = scope
	if cleanupErr != nil {
		result["cleanup_error"] = cleanupErr.Error()
	}
	return code, drainTimedOut
}

func setShellFailure(cause error, result map[string]any) {
	switch {
	case errors.Is(cause, exec.ErrWaitDelay):
		result["status"] = "pipe_wait_timeout"
		result["error"] = fmt.Sprintf("shell output pipe wait timed out: %v", cause)
	case errors.Is(cause, errShellToolTimeout):
		result["status"] = "tool_timeout"
		result["error"] = errShellToolTimeout.Error()
	case errors.Is(cause, context.DeadlineExceeded):
		result["status"] = "deadline_exceeded"
		result["error"] = cause.Error()
	default:
		result["status"] = "canceled"
		result["error"] = cause.Error()
	}
}

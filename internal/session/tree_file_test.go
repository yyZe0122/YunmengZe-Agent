package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const treeTestProcessExit = 37

func treeTestProcess(t *testing.T, config, action, payload string, expected int64) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTreeFileProcessHelper$")
	cmd.Env = append(os.Environ(),
		"STARSCODE_TEST_TREE_CONFIG="+config,
		"STARSCODE_TEST_TREE_ACTION="+action,
		"STARSCODE_TEST_TREE_PAYLOAD="+payload,
		"STARSCODE_TEST_TREE_EXPECTED="+strconv.FormatInt(expected, 10),
	)
	return cmd
}

func TestTreeFileProcessHelper(t *testing.T) {
	action := os.Getenv("STARSCODE_TEST_TREE_ACTION")
	if action == "" {
		return
	}
	log := openTestTreeLog(t, os.Getenv("STARSCODE_TEST_TREE_CONFIG"))
	expected, err := strconv.ParseInt(os.Getenv("STARSCODE_TEST_TREE_EXPECTED"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	waitForStart := func(ready string) {
		fmt.Fprintln(os.Stdout, ready)
		if signal, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil || signal != 'g' {
			t.Fatalf("start signal = %q, %v", signal, err)
		}
	}
	switch action {
	case "race":
		if expected == 0 {
			log.syncDirectory = func(path string) error {
				if err := syncDir(path); err != nil {
					return err
				}
				if strings.HasPrefix(filepath.Base(path), ".create-") {
					waitForStart("ready")
				}
				return nil
			}
		} else {
			var ready sync.Once
			log.scanPrefix = func(ctx context.Context, file *os.File, id string, head treeHead, after int64, offsets *[]int64) (int64, error) {
				ready.Do(func() { waitForStart(fmt.Sprintf("ready %d %d", head.Seq, head.End)) })
				return scanTreePrefix(ctx, file, id, head, after, offsets)
			}
		}
	case "exit-before-create":
		log.syncDirectory = func(path string) error {
			if err := syncDir(path); err != nil {
				return err
			}
			if strings.HasPrefix(filepath.Base(path), ".create-") {
				os.Exit(treeTestProcessExit)
			}
			return nil
		}
	case "exit-after-log-sync":
		log.writeLine = func(file *os.File, data []byte, offset int64) error {
			if err := writeSync(file, data, offset, file.Sync); err != nil {
				return err
			}
			os.Exit(treeTestProcessExit)
			return nil
		}
	case "exit-before-commit-replace":
		log.replaceCommit = func(_, _ string) error {
			os.Exit(treeTestProcessExit)
			return nil
		}
	case "exit-after-replace":
		log.syncDirectory = func(path string) error {
			if filepath.Base(path) == testTreeID {
				os.Exit(treeTestProcessExit)
			}
			return syncDir(path)
		}
	default:
		t.Fatalf("unknown helper action %q", action)
	}

	seq, err := log.Append(t.Context(), testTreeID, expected, "example", json.RawMessage(os.Getenv("STARSCODE_TEST_TREE_PAYLOAD")))
	if action != "race" {
		t.Fatalf("helper reached its return before injected exit: %d, %v", seq, err)
	}
	switch {
	case err == nil:
		fmt.Fprintln(os.Stdout, "committed", seq)
	case errors.Is(err, ErrTreeSeqConflict) && seq == 0:
		fmt.Fprintln(os.Stdout, "conflict")
	default:
		t.Fatalf("helper append = %d, %v", seq, err)
	}
}

func TestTreeFileConcurrentProcesses(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	for _, expected := range []int64{0, 1} {
		wantReady := "ready\n"
		if expected != 0 {
			head, err := readTreeHead(filepath.Join(log.dir, testTreeID), testTreeID)
			if err != nil {
				t.Fatal(err)
			}
			wantReady = fmt.Sprintf("ready %d %d\n", head.Seq, head.End)
		}
		type writer struct {
			cmd     *exec.Cmd
			stdin   io.WriteCloser
			stdout  *bufio.Reader
			payload string
		}
		var writers []writer
		for _, payload := range []string{`"one"`, `"two"`} {
			cmd := treeTestProcess(t, config, "race", payload, expected)
			cmd.Stderr = os.Stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			reader := bufio.NewReader(stdout)
			if line, err := reader.ReadString('\n'); err != nil || line != wantReady {
				t.Fatalf("racing writer was not ready: %q, %v; want %q", line, err, wantReady)
			}
			writers = append(writers, writer{cmd, stdin, reader, payload})
		}
		if expected == 0 {
			if replay, err := log.OpenReplay(t.Context(), testTreeID, 0); replay != nil || !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("reader during staging = %v, %v", replay, err)
			}
		}
		for _, w := range writers {
			if _, err := io.WriteString(w.stdin, "g"); err != nil {
				t.Fatal(err)
			}
			if err := w.stdin.Close(); err != nil {
				t.Fatal(err)
			}
		}
		commitCount, conflictCount := 0, 0
		var winningPayload string
		for _, w := range writers {
			line, err := w.stdout.ReadString('\n')
			if err != nil {
				t.Fatalf("writer result = %q, %v", line, err)
			}
			if err := w.cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			switch line {
			case fmt.Sprintf("committed %d\n", expected+1):
				commitCount++
				winningPayload = w.payload
			case "conflict\n":
				conflictCount++
			default:
				t.Fatalf("unexpected writer result %q", line)
			}
		}
		if commitCount != 1 || conflictCount != 1 {
			t.Fatalf("CAS(%d) results = %d commits and %d conflicts", expected, commitCount, conflictCount)
		}
		assertTreePayloads(t, log, testTreeID, expected, winningPayload)
		if entries, err := os.ReadDir(log.dir); err != nil || len(entries) != 1 || entries[0].Name() != testTreeID {
			t.Fatalf("tree root after competition = %v, %v", entries, err)
		}
	}
}

func TestTreeFileConcurrentFirstTrees(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan testTreeAppendResult, 2)
	for _, id := range []string{testTreeID, otherTestTreeID} {
		go func() {
			<-start
			seq, err := log.Append(ctx, id, 0, "example", json.RawMessage("null"))
			done <- testTreeAppendResult{seq, err}
		}()
	}
	close(start)
	for range 2 {
		select {
		case result := <-done:
			if result.seq != 1 || result.err != nil {
				t.Fatalf("initial append = %+v", result)
			}
		case <-ctx.Done():
			t.Fatal("concurrent first appends did not finish")
		}
	}
	platform := filepath.Join(config, "platform")
	for _, level := range []struct {
		dir  string
		want []string
	}{
		{config, []string{"platform"}},
		{platform, []string{"v2"}},
		{filepath.Join(platform, "v2"), []string{"trees"}},
		{log.dir, []string{testTreeID, otherTestTreeID}},
	} {
		entries, err := os.ReadDir(level.dir)
		if err != nil || len(entries) != len(level.want) {
			t.Fatalf("entries in %s = %v, %v; want %v", level.dir, entries, err, level.want)
		}
		for i, name := range level.want {
			if entries[i].Name() != name || !entries[i].IsDir() {
				t.Fatalf("entry in %s = %v, want directory %s", level.dir, entries[i], name)
			}
		}
	}
	assertTreePayloads(t, log, testTreeID, 0, "null")
	assertTreePayloads(t, log, otherTestTreeID, 0, "null")
}

func TestTreeFileRescansChangedHeadOutsideLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"valid prefix", ErrTreeSeqConflict},
		{"corrupt prefix", ErrTreeCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			log := openTestTreeLog(t, config)
			appendTestTree(t, log, testTreeID, 0, "null")
			dir := filepath.Join(log.dir, testTreeID)
			stale := openTestTreeLog(t, config)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			scanning := make(chan treeHead)
			resume := make(chan struct{}, 1)
			stale.scanPrefix = func(ctx context.Context, file *os.File, id string, head treeHead, after int64, offsets *[]int64) (int64, error) {
				select {
				case scanning <- head:
				case <-ctx.Done():
					return 0, context.Cause(ctx)
				}
				select {
				case <-resume:
				case <-ctx.Done():
					return 0, context.Cause(ctx)
				}
				return scanTreePrefix(ctx, file, id, head, after, offsets)
			}
			done := make(chan testTreeAppendResult, 1)
			go func() {
				seq, err := stale.Append(ctx, testTreeID, 1, "example", json.RawMessage("false"))
				done <- testTreeAppendResult{seq, err}
			}()
			waitForScan := func(want int64) treeHead {
				t.Helper()
				select {
				case head := <-scanning:
					if head.Seq != want {
						t.Fatalf("scanning head %+v, want sequence %d", head, want)
					}
					return head
				case result := <-done:
					t.Fatalf("writer returned before scanning sequence %d: %+v", want, result)
				case <-ctx.Done():
					t.Fatalf("writer did not scan sequence %d", want)
				}
				return treeHead{}
			}
			first := waitForScan(1)
			appendTestTree(t, log, testTreeID, 1, "true")
			if tc.want == ErrTreeCorrupt {
				path := filepath.Join(dir, logName)
				data := readTestFile(t, path)
				tail := bytes.Replace(data[first.End:], []byte(`"payload":true`), []byte(`"payload":null`), 1)
				writeTreeTestPath(t, path, append(data[:first.End], tail...))
			}
			resume <- struct{}{}
			second := waitForScan(2)
			if second.End <= first.End {
				t.Fatalf("writer did not capture the new boundary: %+v after %+v", second, first)
			}
			readCtx, stopRead := context.WithTimeout(ctx, time.Second)
			defer stopRead()
			replay, err := log.OpenReplay(readCtx, testTreeID, 0)
			if tc.want == ErrTreeCorrupt {
				if replay != nil || !errors.Is(err, ErrTreeCorrupt) {
					t.Fatalf("reader during corrupt rescan = %v, %v", replay, err)
				}
			} else {
				if err != nil {
					t.Fatalf("reader blocked by rescan: %v", err)
				}
				if replay.head != second {
					t.Errorf("reader saw %+v, want %+v", replay.head, second)
				}
				if err := replay.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// Keep a shared lock while the rescan finishes. A stale writer
			// can return its result without taking another exclusive lock.
			shared, err := lockIO(readCtx, filepath.Join(dir, ioLockName), false)
			if err != nil {
				t.Fatal(err)
			}
			defer unlockFile(shared)
			before := readTreeTestFiles(t, dir)
			resume <- struct{}{}
			select {
			case result := <-done:
				if result.seq != 0 || !errors.Is(result.err, tc.want) {
					t.Fatalf("stale append after rescan = %+v, want %v", result, tc.want)
				}
				if tc.want == ErrTreeCorrupt && !strings.Contains(result.err.Error(), fmt.Sprintf("at offset %d:", first.End)) {
					t.Fatalf("rescan reported the wrong offset: %v", result.err)
				}
			case <-readCtx.Done():
				t.Fatal("stale writer did not finish under the shared lock")
			}
			assertTreeFilesUnchanged(t, dir, before)
		})
	}
}

func TestTreeFileCrossProcessLockCancellation(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	appendTestTree(t, log, testTreeID, 0, `"first"`)
	dir := filepath.Join(log.dir, testTreeID)
	before := readTreeTestFiles(t, dir)
	release := startIOLockProcess(t, filepath.Join(dir, ioLockName))
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	waiting := make(chan struct{})
	ctx = ioWaitContext{ctx, sync.OnceFunc(func() { close(waiting) })}
	write := make(chan testTreeAppendResult, 1)
	go func() {
		seq, err := log.Append(ctx, testTreeID, 1, "example", json.RawMessage("null"))
		write <- testTreeAppendResult{seq, err}
	}()
	read := make(chan error, 1)
	go func() {
		replay, err := log.OpenReplay(ctx, testTreeID, 0)
		if replay != nil {
			_ = replay.Close()
			err = fmt.Errorf("obtained a snapshot while io.lock was held: %v", err)
		}
		read <- err
	}()
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("tree A did not start waiting for the lock")
	}
	ctxB, cancelB := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelB()
	if seq, err := log.Append(ctxB, otherTestTreeID, 0, "example", json.RawMessage("null")); seq != 1 || err != nil {
		t.Fatalf("initial append to tree B while A was locked = %d, %v", seq, err)
	}
	if seq, err := log.Append(ctxB, otherTestTreeID, 1, "example", json.RawMessage("false")); seq != 2 || err != nil {
		t.Fatalf("append to tree B while A was locked = %d, %v", seq, err)
	}
	select {
	case result := <-write:
		t.Fatalf("contended writer returned before cancellation: %+v", result)
	case err := <-read:
		t.Fatalf("contended reader returned before cancellation: %v", err)
	default:
	}
	cause := errors.New("cancel tree A only")
	cancel(cause)
	select {
	case result := <-write:
		if result.seq != 0 || !errors.Is(result.err, cause) {
			t.Fatalf("contended writer = %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("contended writer did not cancel")
	}
	select {
	case err := <-read:
		if !errors.Is(err, cause) {
			t.Fatalf("contended reader = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("contended reader did not cancel")
	}
	release()
	assertTreeFilesUnchanged(t, dir, before)
	assertTreePayloads(t, log, otherTestTreeID, 0, "null", "false")
}

func TestTreeFileLockWaitDeadline(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	if treeLockTimeout != 3*time.Second || log.lockTimeout != treeLockTimeout {
		t.Fatalf("default lock wait = %s, shared timeout %s; want 3s", log.lockTimeout, treeLockTimeout)
	}
	log.lockTimeout = 100 * time.Millisecond
	appendTestTree(t, log, testTreeID, 0, "null")
	dir := filepath.Join(log.dir, testTreeID)
	before := readTreeTestFiles(t, dir)
	// A writer can obtain its shared snapshot, but cannot acquire its
	// exclusive lock while this independent shared lock is held.
	lock, err := lockIO(t.Context(), filepath.Join(dir, ioLockName), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockFile(lock)
	synctest.Test(t, func(t *testing.T) {
		for _, caller := range []time.Duration{40 * time.Millisecond, time.Second} {
			ctx, cancel := context.WithTimeout(t.Context(), caller)
			start := time.Now()
			seq, err := log.Append(ctx, testTreeID, 1, "example", json.RawMessage("false"))
			elapsed := time.Since(start)
			cancel()
			if want := min(caller, log.lockTimeout); seq != 0 || !errors.Is(err, context.DeadlineExceeded) || elapsed != want {
				t.Fatalf("append with caller deadline %s = %d, %v after %s; want timeout after %s", caller, seq, err, elapsed, want)
			}
		}
	})
	assertTreeFilesUnchanged(t, dir, before)
}

func assertTreePayloads(t *testing.T, log *TreeLog, id string, after int64, payloads ...string) {
	t.Helper()
	replay := openTestTreeReplay(t, log, id, after)
	page := nextTestTreePage(t, replay, 64)
	if len(page) != len(payloads) {
		t.Fatalf("tree %s replay after %d has %d events, want %d", id, after, len(page), len(payloads))
	}
	for i, event := range page {
		if event.Seq != after+int64(i)+1 || string(event.Payload) != payloads[i] {
			t.Fatalf("tree %s replay event %d = %+v (%s)", id, i, event, event.Payload)
		}
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
}

func readTreeTestFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		files[entry.Name()] = readTestFile(t, filepath.Join(dir, entry.Name()))
	}
	return files
}

func assertTreeFilesUnchanged(t *testing.T, dir string, before map[string][]byte) {
	t.Helper()
	if after := readTreeTestFiles(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("tree files changed in %s", dir)
	}
}

func requireTreeProcessExit(t *testing.T, config, action, payload string, expected int64) {
	t.Helper()
	output, err := treeTestProcess(t, config, action, payload, expected).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != treeTestProcessExit {
		t.Fatalf("%s helper = %v, %s", action, err, output)
	}
}

func TestTreeFilePublishFailureBeforeFirstCommit(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	failure := errors.New("cannot sync the staged tree")
	log.syncDirectory = func(path string) error {
		if strings.HasPrefix(filepath.Base(path), ".create-") {
			return failure
		}
		return syncDir(path)
	}
	if seq, err := log.Append(t.Context(), testTreeID, 0, "example", json.RawMessage("null")); seq != 0 || !errors.Is(err, failure) || errors.Is(err, ErrTreeCommitUnknown) {
		t.Fatalf("failed first append = %d, %v", seq, err)
	}
	if entries, err := os.ReadDir(log.dir); err != nil || len(entries) != 0 {
		t.Fatalf("failed first append left files = %v, %v", entries, err)
	}
	requireTreeProcessExit(t, config, "exit-before-create", `"staged"`, 0)
	if replay, err := log.OpenReplay(t.Context(), testTreeID, 0); replay != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replay after interrupted first append = %v, %v", replay, err)
	}
	entries, err := os.ReadDir(log.dir)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".create-") {
		t.Fatalf("tree root after interrupted first append = %v, %v", entries, err)
	}
	staged := readTreeTestFiles(t, filepath.Join(log.dir, entries[0].Name()))
	if len(staged) != 3 || len(staged[logName]) == 0 || len(staged[treeCommitName]) == 0 {
		t.Fatal("process did not exit after staging the formal files")
	}
	if _, ok := staged[ioLockName]; !ok {
		t.Fatal("staged tree is missing its lock")
	}
	log.syncDirectory = syncDir
	appendTestTree(t, log, testTreeID, 0, `"retried"`)
	assertTreePayloads(t, log, testTreeID, 0, `"retried"`)
}

func TestTreeFileUncommittedTail(t *testing.T) {
	for _, action := range []string{"short-write", "exit-after-log-sync", "cancel-after-log-sync"} {
		t.Run(action, func(t *testing.T) {
			config := t.TempDir()
			log := openTestTreeLog(t, config)
			appendTestTree(t, log, testTreeID, 0, `"first"`)
			dir := filepath.Join(log.dir, testTreeID)
			committed := readTreeTestFiles(t, dir)
			dirtyPayload := `"` + strings.Repeat("pending", 128) + `"`
			switch action {
			case "short-write":
				log.writeLine = func(file *os.File, data []byte, offset int64) error {
					if err := writeSync(file, data[:len(data)/2], offset, file.Sync); err != nil {
						return err
					}
					return io.ErrShortWrite
				}
				seq, err := log.Append(t.Context(), testTreeID, 1, "example", json.RawMessage(dirtyPayload))
				if seq != 0 || !errors.Is(err, io.ErrShortWrite) || errors.Is(err, ErrTreeCommitUnknown) {
					t.Fatalf("short write = %d, %v", seq, err)
				}
				log = openTestTreeLog(t, config)
			case "exit-after-log-sync":
				requireTreeProcessExit(t, config, action, dirtyPayload, 1)
			case "cancel-after-log-sync":
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				cause := errors.New("canceled before publishing the marker")
				write := log.writeLine
				log.writeLine = func(file *os.File, data []byte, offset int64) error {
					err := write(file, data, offset)
					cancel(cause)
					return err
				}
				seq, err := log.Append(ctx, testTreeID, 1, "example", json.RawMessage(dirtyPayload))
				if seq != 0 || !errors.Is(err, cause) || errors.Is(err, ErrTreeCommitUnknown) {
					t.Fatalf("canceled append = %d, %v", seq, err)
				}
				log.writeLine = write
			}
			dirty := readTreeTestFiles(t, dir)
			if len(dirty) != 3 || !bytes.Equal(dirty[treeCommitName], committed[treeCommitName]) ||
				!bytes.HasPrefix(dirty[logName], committed[logName]) || len(dirty[logName]) <= len(committed[logName]) {
				t.Fatal("failure did not leave an uncommitted tail behind the original marker")
			}
			tail := dirty[logName][len(committed[logName]):]
			if action == "short-write" {
				if bytes.Contains(tail, []byte("\n")) {
					t.Fatal("the short-write fixture left a complete line")
				}
			} else if event, err := decodeTreeEvent(tail, 2); err != nil || string(event.Payload) != dirtyPayload {
				t.Fatalf("the uncommitted tail was not a complete valid event: %v", err)
			}
			assertTreePayloads(t, log, testTreeID, 0, `"first"`)
			assertTreeFilesUnchanged(t, dir, dirty)
			if seq, err := log.Append(t.Context(), testTreeID, 0, "example", json.RawMessage("null")); seq != 0 || !errors.Is(err, ErrTreeSeqConflict) {
				t.Fatalf("stale retry with a dirty tail = %d, %v", seq, err)
			}
			assertTreeFilesUnchanged(t, dir, dirty)
			appendTestTree(t, log, testTreeID, 1, `"clean"`)
			assertTreePayloads(t, log, testTreeID, 0, `"first"`, `"clean"`)
			clean := readTreeTestFiles(t, dir)
			head, err := decodeTreeHead(clean[treeCommitName])
			if err != nil || head.Seq != 2 || head.End != int64(len(clean[logName])) ||
				!bytes.HasPrefix(clean[logName], committed[logName]) || len(clean[logName]) >= len(dirty[logName]) {
				t.Fatalf("recovery changed the prefix or did not remove the full tail: %+v, %v", head, err)
			}
		})
	}
}

func TestTreeFileExitBeforeCommitReplace(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	appendTestTree(t, log, testTreeID, 0, `"first"`)
	dir := filepath.Join(log.dir, testTreeID)
	committed := readTreeTestFiles(t, dir)
	const payload = `"awaiting replace"`
	requireTreeProcessExit(t, config, "exit-before-commit-replace", payload, 1)
	dirty := readTreeTestFiles(t, dir)
	prefix := committed[logName]
	if len(dirty) != 4 || !bytes.Equal(dirty[treeCommitName], committed[treeCommitName]) ||
		!bytes.HasPrefix(dirty[logName], prefix) || len(dirty[logName]) <= len(prefix) {
		t.Fatal("process did not leave a temporary marker and tail behind the original commit")
	}
	for name, marker := range dirty {
		if name == treeCommitName || name == logName || name == ioLockName {
			continue
		}
		head, err := decodeTreeHead(marker)
		if !strings.HasPrefix(name, ".commit-") || err != nil || head != (treeHead{Seq: 2, End: int64(len(dirty[logName]))}) {
			t.Fatalf("temporary commit marker %s = %+v, %v", name, head, err)
		}
	}
	event, err := decodeTreeEvent(dirty[logName][len(prefix):], 2)
	if err != nil || string(event.Payload) != payload {
		t.Fatalf("tail left by process = %+v, %v", event, err)
	}
	assertTreePayloads(t, log, testTreeID, 0, `"first"`)
	assertTreeFilesUnchanged(t, dir, dirty)

	appendTestTree(t, log, testTreeID, 1, payload)
	assertTreePayloads(t, log, testTreeID, 0, `"first"`, payload)
	published := readTreeTestFiles(t, dir)
	head, err := decodeTreeHead(published[treeCommitName])
	if err != nil || head != (treeHead{Seq: 2, End: int64(len(published[logName]))}) ||
		!bytes.HasPrefix(published[logName], prefix) {
		t.Fatalf("retry changed the committed prefix or left extra log bytes: %+v, %v", head, err)
	}
	if seq, err := log.Append(t.Context(), testTreeID, 1, "example", json.RawMessage(payload)); seq != 0 || !errors.Is(err, ErrTreeSeqConflict) {
		t.Fatalf("retry after successful commit = %d, %v", seq, err)
	}
	assertTreeFilesUnchanged(t, dir, published)
}

func TestTreeFileCommitResultUnknownAndLostReply(t *testing.T) {
	for _, action := range []string{"directory-sync-failure", "exit-after-replace"} {
		t.Run(action, func(t *testing.T) {
			config := t.TempDir()
			log := openTestTreeLog(t, config)
			appendTestTree(t, log, testTreeID, 0, `"first"`)
			dir := filepath.Join(log.dir, testTreeID)
			prefix := readTestFile(t, filepath.Join(dir, logName))
			switch action {
			case "directory-sync-failure":
				failure := errors.New("directory sync after replacement")
				log.syncDirectory = func(path string) error {
					if path == dir {
						return failure
					}
					return syncDir(path)
				}
				seq, err := log.Append(t.Context(), testTreeID, 1, "example", json.RawMessage(`"second"`))
				if seq != 0 || !errors.Is(err, ErrTreeCommitUnknown) || !errors.Is(err, failure) {
					t.Fatalf("unknown commit result = %d, %v", seq, err)
				}
			case "exit-after-replace":
				requireTreeProcessExit(t, config, action, `"second"`, 1)
			}
			reopened := openTestTreeLog(t, config)
			assertTreePayloads(t, reopened, testTreeID, 0, `"first"`, `"second"`)
			published := readTreeTestFiles(t, dir)
			head, err := decodeTreeHead(published[treeCommitName])
			if err != nil || head.Seq != 2 || head.End != int64(len(published[logName])) ||
				!bytes.HasPrefix(published[logName], prefix) {
				t.Fatalf("invalid state after replacement = %+v, %v", head, err)
			}
			if seq, err := reopened.Append(t.Context(), testTreeID, 1, "example", json.RawMessage(`"second"`)); seq != 0 || !errors.Is(err, ErrTreeSeqConflict) {
				t.Fatalf("retry of the same commit = %d, %v", seq, err)
			}
			assertTreeFilesUnchanged(t, dir, published)
			appendTestTree(t, reopened, testTreeID, 2, `"third"`)
			if !bytes.HasPrefix(readTestFile(t, filepath.Join(dir, logName)), published[logName]) {
				t.Fatal("later append truncated a published event")
			}
			assertTreePayloads(t, reopened, testTreeID, 0, `"first"`, `"second"`, `"third"`)
		})
	}
}

func TestTreeFileLateCancellationKeepsCommit(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	dir := filepath.Join(log.dir, testTreeID)
	for _, expected := range []int64{0, 1} {
		ctx, cancel := context.WithCancelCause(t.Context())
		cause := errors.New("after durable publication")
		log.syncDirectory = func(path string) error {
			if err := syncDir(path); err != nil {
				return err
			}
			target := dir
			if expected == 0 {
				target = log.dir
			}
			if _, err := os.Stat(dir); err == nil && path == target {
				cancel(cause)
			}
			return nil
		}
		seq, err := log.Append(ctx, testTreeID, expected, "example", json.RawMessage("null"))
		if seq != expected+1 || err != nil || !errors.Is(context.Cause(ctx), cause) {
			t.Errorf("append canceled after durable publication = %d, %v, context %v", seq, err, context.Cause(ctx))
		}
		cancel(nil)
	}
	assertTreePayloads(t, log, testTreeID, 0, "null", "null")
}

const testTreeStamp = "2026-12-04T12:34:56.123Z"

var testTreeCRCTable = crc32.MakeTable(crc32.Castagnoli)

func treeTestEnvelope(version int, field, value string) []byte {
	return fmt.Appendf(nil, "{\"v\":%d,\"crc\":\"%08x\",\"%s\":%s}\n",
		version, crc32.Checksum([]byte(value), testTreeCRCTable), field, value)
}

func treeTestEvent(seq int64, stamp, typ, payload string) string {
	return fmt.Sprintf(`{"seq":%d,"at":%q,"type":%q,"payload":%s}`, seq, stamp, typ, payload)
}

func treeTestLine(seq int64, payload string) []byte {
	return treeTestEnvelope(2, "event", treeTestEvent(seq, testTreeStamp, "example", payload))
}

func treeTestMark(seq, end int64) []byte {
	return treeTestEnvelope(2, "head", fmt.Sprintf(`{"seq":%d,"end":%d}`, seq, end))
}

func writeTreeTestPath(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedTreeWireFiles(t *testing.T, log *TreeLog, lines ...[]byte) (string, int64) {
	t.Helper()
	return seedTreeWireFilesForID(t, log, testTreeID, lines...)
}

func seedTreeWireFilesForID(t *testing.T, log *TreeLog, id string, lines ...[]byte) (string, int64) {
	t.Helper()
	dir := filepath.Join(log.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Join(lines, nil)
	end := int64(len(data))
	writeTreeTestPath(t, filepath.Join(dir, logName), data)
	writeTreeTestPath(t, filepath.Join(dir, treeCommitName), treeTestMark(int64(len(lines)), end))
	writeTreeTestPath(t, filepath.Join(dir, ioLockName), nil)
	return dir, end
}

func assertTreeCorruption(t *testing.T, log *TreeLog, dir string, after, expected, offset int64) {
	t.Helper()
	before := readTreeTestFiles(t, dir)
	location := fmt.Sprintf("tree %q at offset %d:", testTreeID, offset)
	isCorruption := func(err error) bool {
		return errors.Is(err, ErrTreeCorrupt) && !errors.Is(err, fs.ErrNotExist) && strings.Contains(err.Error(), location)
	}
	if replay, err := log.OpenReplay(t.Context(), testTreeID, after); replay != nil || !isCorruption(err) {
		t.Fatalf("replay = %v, %v; want corruption at %s", replay, err, location)
	}
	assertTreeFilesUnchanged(t, dir, before)
	if seq, err := log.Append(t.Context(), testTreeID, expected, "example", json.RawMessage("null")); seq != 0 || !isCorruption(err) {
		t.Fatalf("append = %d, %v; want corruption at %s", seq, err, location)
	}
	assertTreeFilesUnchanged(t, dir, before)
}

func TestTreeFileCommittedEventCorruption(t *testing.T) {
	cases := []struct {
		name   string
		change func(int64, []byte) []byte
	}{
		{"wrong version", func(_ int64, line []byte) []byte {
			return bytes.Replace(line, []byte(`"v":2`), []byte(`"v":1`), 1)
		}},
		{"bad CRC", func(_ int64, line []byte) []byte {
			return bytes.Replace(line, []byte("null"), []byte("true"), 1)
		}},
		{"invalid JSON", func(seq int64, _ []byte) []byte {
			return treeTestLine(seq, "[}")
		}},
		{"bad UTF-8", func(seq int64, _ []byte) []byte {
			return treeTestLine(seq, string([]byte{'"', 0xff, '"'}))
		}},
		{"missing LF", func(_ int64, line []byte) []byte {
			return line[:len(line)-1]
		}},
		{"skipped seq", func(seq int64, _ []byte) []byte {
			return treeTestLine(seq+1, "null")
		}},
		{"repeated seq", func(seq int64, _ []byte) []byte {
			return treeTestLine(seq-1, "null")
		}},
		{"oversized line", func(seq int64, _ []byte) []byte {
			return treeTestLine(seq, `"`+strings.Repeat("x", treeMaxLineBytes)+`"`)
		}},
		{"case-folded envelope key", func(_ int64, line []byte) []byte {
			return bytes.Replace(line, []byte(`"v":2`), []byte(`"V":2`), 1)
		}},
		{"duplicate envelope key", func(_ int64, line []byte) []byte {
			return bytes.Replace(line, []byte(`"v":2`), []byte(`"v":1,"v":2`), 1)
		}},
		{"case-folded event duplicate", func(seq int64, _ []byte) []byte {
			raw := strings.Replace(treeTestEvent(seq, testTreeStamp, "example", "null"), `"payload":null`, `"Payload":false,"payload":null`, 1)
			return treeTestEnvelope(2, "event", raw)
		}},
		{"escaped event duplicate", func(seq int64, _ []byte) []byte {
			raw := strings.Replace(treeTestEvent(seq, testTreeStamp, "example", "null"), `"payload":null`, `"\u0070ayload":false,"payload":null`, 1)
			return treeTestEnvelope(2, "event", raw)
		}},
		{"unknown event field", func(seq int64, _ []byte) []byte {
			raw := treeTestEvent(seq, testTreeStamp, "example", "null")
			return treeTestEnvelope(2, "event", raw[:len(raw)-1]+`,"extra":0}`)
		}},
		{"missing event field", func(seq int64, _ []byte) []byte {
			raw := strings.Replace(treeTestEvent(seq, testTreeStamp, "example", "null"), `,"payload":null`, "", 1)
			return treeTestEnvelope(2, "event", raw)
		}},
		{"invalid event type", func(seq int64, _ []byte) []byte {
			return treeTestEnvelope(2, "event", treeTestEvent(seq, testTreeStamp, "Example", "null"))
		}},
		{"offset timestamp", func(seq int64, _ []byte) []byte {
			return treeTestEnvelope(2, "event", treeTestEvent(seq, "2026-12-04T12:34:56+00:00", "example", "null"))
		}},
		{"non-RFC3339 fraction", func(seq int64, _ []byte) []byte {
			return treeTestEnvelope(2, "event", treeTestEvent(seq, "2026-12-04T12:34:56,123Z", "example", "null"))
		}},
	}
	for _, tc := range cases {
		for index, place := range []string{"before-cursor", "middle", "last"} {
			t.Run(tc.name+"/"+place, func(t *testing.T) {
				log := openTestTreeLog(t, t.TempDir())
				lines := [][]byte{treeTestLine(1, "null"), treeTestLine(2, "null"), treeTestLine(3, "null")}
				var offset int64
				for _, line := range lines[:index] {
					offset += int64(len(line))
				}
				lines[index] = tc.change(int64(index+1), lines[index])
				dir, end := seedTreeWireFiles(t, log, lines...)
				if index == len(lines)-1 && tc.name == "missing LF" {
					offset = end - 1
				}
				assertTreeCorruption(t, log, dir, 1, 3, offset)
			})
		}
	}
}

func TestTreeFileCommitMarkerAndFilesCorruption(t *testing.T) {
	for _, name := range []string{treeCommitName, logName, ioLockName} {
		t.Run("missing "+name, func(t *testing.T) {
			log := openTestTreeLog(t, t.TempDir())
			dir, _ := seedTreeWireFiles(t, log, treeTestLine(1, "null"))
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			assertTreeCorruption(t, log, dir, 0, 1, 0)
		})
	}
	cases := []struct {
		name   string
		marker func(int64) []byte
		offset func(int64) int64
	}{
		{"negative end", func(_ int64) []byte { return treeTestMark(1, -1) }, nil},
		{"zero end", func(_ int64) []byte { return treeTestMark(1, 0) }, nil},
		{"past EOF", func(end int64) []byte { return treeTestMark(1, end+1) }, func(end int64) int64 { return end + 1 }},
		{"end before LF", func(end int64) []byte { return treeTestMark(1, end-1) }, func(end int64) int64 { return end - 2 }},
		{"zero sequence", func(end int64) []byte { return treeTestMark(0, end) }, nil},
		{"sequence beyond events", func(end int64) []byte { return treeTestMark(2, end) }, func(end int64) int64 { return end }},
		{"bad CRC", func(end int64) []byte {
			return bytes.Replace(treeTestMark(1, end), []byte(`"seq":1`), []byte(`"seq":2`), 1)
		}, nil},
		{"wrong version", func(end int64) []byte {
			return bytes.Replace(treeTestMark(1, end), []byte(`"v":2`), []byte(`"v":1`), 1)
		}, nil},
		{"case-folded marker envelope key", func(end int64) []byte {
			return bytes.Replace(treeTestMark(1, end), []byte(`"head"`), []byte(`"Head"`), 1)
		}, nil},
		{"duplicate marker envelope key", func(end int64) []byte {
			return bytes.Replace(treeTestMark(1, end), []byte(`"v":2`), []byte(`"v":1,"v":2`), 1)
		}, nil},
		{"case-folded head key", func(end int64) []byte {
			return treeTestEnvelope(2, "head", fmt.Sprintf(`{"SEQ":1,"end":%d}`, end))
		}, nil},
		{"duplicate head key", func(end int64) []byte {
			return treeTestEnvelope(2, "head", fmt.Sprintf(`{"seq":0,"seq":1,"end":%d}`, end))
		}, nil},
		{"unknown head field", func(end int64) []byte {
			return treeTestEnvelope(2, "head", fmt.Sprintf(`{"seq":1,"end":%d,"extra":0}`, end))
		}, nil},
		{"missing head field", func(_ int64) []byte { return treeTestEnvelope(2, "head", `{"seq":1}`) }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := openTestTreeLog(t, t.TempDir())
			dir, end := seedTreeWireFiles(t, log, treeTestLine(1, "null"))
			writeTreeTestPath(t, filepath.Join(dir, treeCommitName), tc.marker(end))
			var offset int64
			if tc.offset != nil {
				offset = tc.offset(end)
			}
			assertTreeCorruption(t, log, dir, 0, 1, offset)
		})
	}
	t.Run("more events than declared", func(t *testing.T) {
		log := openTestTreeLog(t, t.TempDir())
		first := treeTestLine(1, "null")
		dir, end := seedTreeWireFiles(t, log, first, treeTestLine(2, "null"))
		writeTreeTestPath(t, filepath.Join(dir, treeCommitName), treeTestMark(1, end))
		assertTreeCorruption(t, log, dir, 0, 1, int64(len(first)))
	})
}

func TestTreeFileChecksumUsesRawEventAndHeadValues(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	raw := fmt.Sprintf(`{ "payload" : null, "type": "example", "at": %q, "seq" : 1 }`, testTreeStamp)
	first := treeTestEnvelope(2, "event", raw)
	dir, end := seedTreeWireFiles(t, log, first)
	marker := treeTestEnvelope(2, "head", fmt.Sprintf(`{ "end" : %d, "seq": 1 }`, end))
	writeTreeTestPath(t, filepath.Join(dir, treeCommitName), marker)
	assertTreePayloads(t, log, testTreeID, 0, "null")
	appendTestTree(t, log, testTreeID, 1, "true")
	if !bytes.HasPrefix(readTestFile(t, filepath.Join(dir, logName)), first) {
		t.Fatal("append changed the first valid event's raw bytes")
	}
	assertTreePayloads(t, log, testTreeID, 0, "null", "true")
}

func TestTreeFileExactPageByteLimit(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	const maxEvent = 256 * 1024
	const maxPage = 16 * 1024 * 1024
	lines := make([][]byte, 0, 65)
	for seq := int64(1); seq <= 64; seq++ {
		empty := treeTestLine(seq, `""`)
		line := treeTestLine(seq, `"`+strings.Repeat("x", maxEvent-len(empty))+`"`)
		if len(line) != maxEvent {
			t.Fatalf("fixture line %d size = %d", seq, len(line))
		}
		lines = append(lines, line)
	}
	lines = append(lines, treeTestLine(65, "null"))
	_, _ = seedTreeWireFiles(t, log, lines...)
	replay := openTestTreeReplay(t, log, testTreeID, 0)
	page := nextTestTreePage(t, replay, 64)
	if len(page) != 64 || replay.offset != maxPage {
		t.Fatalf("full page = %d events at byte %d, want 64 events at %d", len(page), replay.offset, maxPage)
	}
	for i, event := range page {
		if event.Seq != int64(i+1) || len(event.Payload) < maxEvent-200 {
			t.Fatalf("event %d was lost or truncated: seq %d, %d payload bytes", i, event.Seq, len(event.Payload))
		}
	}
	page = nextTestTreePage(t, replay, 64)
	if len(page) != 1 || page[0].Seq != 65 || string(page[0].Payload) != "null" {
		t.Fatalf("page after the byte limit = %+v", page)
	}
}

package session

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestFileStoreIOLockDeadlineAndRelease(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	dir := store.sessionDir(item.ID)
	logPath := filepath.Join(dir, logName)
	before := readTestFile(t, logPath)
	releaseIO := startIOLockProcess(t, filepath.Join(dir, ioLockName))

	deadline := time.Now().Add(3 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	waiting := make(chan struct{})
	writeCtx := ioWaitContext{ctx, sync.OnceFunc(func() { close(waiting) })}
	writeDone, readDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := store.AppendWithLease(writeCtx, item.ID, token, providerapi.Message{Content: "late"}, providerapi.Usage{})
		writeDone <- err
	}()
	go func() {
		_, err := store.Records(ctx, item.ID, 0)
		readDone <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("writer did not wait for io.lock")
	}
	released := make(chan error, 1)
	go func() { released <- store.Release(ctx, item.ID, token) }()
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Release waited for the writer's io.lock")
	}
	for _, result := range []<-chan error{writeDone, readDone} {
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("contended I/O = %v", err)
			}
		case <-time.After(time.Until(deadline) + time.Second):
			t.Fatal("contended I/O exceeded its deadline")
		}
	}
	if time.Now().Before(deadline) {
		t.Fatal("I/O returned before the deadline")
	}
	releaseIO()
	if after := readTestFile(t, logPath); !bytes.Equal(after, before) {
		t.Fatal("log changed after the canceled writer returned")
	}
	next := acquireTestTurn(t, store, item.ID)
	appendTestRecord(t, store, item.ID, next, providerapi.Message{Content: "next turn"}, providerapi.Usage{})
	records, err := store.Records(t.Context(), item.ID, 0)
	if err != nil || len(records) != 1 || records[0].Message.Content != "next turn" {
		t.Fatalf("post-deadline records = %+v, %v", records, err)
	}
}

func TestFileStoreRechecksLeaseAfterIOLockWait(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	dir := store.sessionDir(item.ID)
	releaseIO := startIOLockProcess(t, filepath.Join(dir, ioLockName))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		writeCtx := ioWaitContext{ctx, sync.OnceFunc(func() { close(waiting) })}
		_, err := store.AppendWithLease(writeCtx, item.ID, token, providerapi.Message{Content: "stale"}, providerapi.Usage{})
		done <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("writer did not wait for io.lock")
	}
	if err := store.Release(ctx, item.ID, token); err != nil {
		t.Fatal(err)
	}
	next := acquireTestTurn(t, store, item.ID)
	releaseIO()
	if err := <-done; !errors.Is(err, ErrBusy) {
		t.Fatalf("stale writer = %v", err)
	}
	appendTestRecord(t, store, item.ID, next, providerapi.Message{Content: "new lease"}, providerapi.Usage{})
	records, err := store.Records(t.Context(), item.ID, 0)
	if err != nil || len(records) != 1 || records[0].Message.Content != "new lease" {
		t.Fatalf("post-handoff records = %+v, %v", records, err)
	}
}

func TestFileStoreAcquireRepairUsesIOLockDeadline(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	dir := store.sessionDir(item.ID)
	logPath := filepath.Join(dir, logName)
	committed := readTestFile(t, logPath)
	appendTestBytes(t, logPath, []byte(`{"partial":`))
	before := readTestFile(t, logPath)
	releaseIO := startIOLockProcess(t, filepath.Join(dir, ioLockName))
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := store.Acquire(ctx, item.ID)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire with partial tail = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Acquire was blocked past its deadline")
	}
	releaseIO()
	if after := readTestFile(t, logPath); !bytes.Equal(after, before) {
		t.Fatal("canceled Acquire truncated the tail")
	}
	acquireTestTurn(t, store, item.ID)
	if after := readTestFile(t, logPath); !bytes.Equal(after, committed) {
		t.Fatal("next Acquire did not repair the tail")
	}
}

func TestFileStoreCloseInterruptsAcquireRepair(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	dir := store.sessionDir(item.ID)
	logPath := filepath.Join(dir, logName)
	committed := readTestFile(t, logPath)
	appendTestBytes(t, logPath, []byte(`{"partial":`))
	before := readTestFile(t, logPath)
	releaseIO := startIOLockProcess(t, filepath.Join(dir, ioLockName))

	started := make(chan struct{})
	acquired := make(chan error, 1)
	go func() {
		close(started)
		_, err := store.Acquire(context.Background(), item.ID)
		acquired <- err
	}()
	<-started
	select {
	case err := <-acquired:
		t.Fatalf("Acquire returned before Close: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	turnPath := filepath.Join(dir, lockName)
	if lock, err := lockFile(turnPath); !errors.Is(err, ErrBusy) {
		if lock != nil {
			_ = unlockFile(lock)
		}
		t.Fatalf("Acquire did not hold turn.lock while waiting for io.lock: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not interrupt the in-flight Acquire")
	}
	// Check the OS lock before allowing the other process to release io.lock.
	lock, err := lockFile(turnPath)
	if err != nil {
		t.Fatalf("turn.lock after Close = %v", err)
	}
	if err := unlockFile(lock); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-acquired:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("interrupted Acquire = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Acquire did not return after Close")
	}
	if after := readTestFile(t, logPath); !bytes.Equal(after, before) {
		t.Fatal("closing Acquire modified the partial tail")
	}
	releaseIO()
	other := openTestStore(t, store.dir)
	acquireTestTurn(t, other, item.ID)
	if after := readTestFile(t, logPath); !bytes.Equal(after, committed) {
		t.Fatal("another Store did not repair the tail after acquiring the turn")
	}
}

func TestFileStoreCommittedAppendSkipsMetaAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
		item := createTestSession(t, store, Session{Workspace: "workspace", Mode: Plan, Model: "test/model"})
		token := acquireTestTurn(t, store, item.ID)
		metaPath := filepath.Join(store.sessionDir(item.ID), metaName)
		before := readTestFile(t, metaPath)
		info, err := os.Stat(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		store.syncLog = func(log *os.File) error {
			if err := log.Sync(); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		}
		message := providerapi.Message{Role: providerapi.RoleUser, Content: "title from committed log"}
		id, err := store.AppendWithLease(ctx, item.ID, token, message, providerapi.Usage{})
		if id != 1 || err != nil || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("AppendWithLease = %d, %v; context = %v", id, err, ctx.Err())
		}
		after, err := os.Stat(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(after.ModTime()) || !bytes.Equal(before, readTestFile(t, metaPath)) {
			t.Fatal("the cache was published after the log sync exceeded its deadline")
		}
		reader := openTestStore(t, store.dir)
		records, err := reader.Records(t.Context(), item.ID, 0)
		if err != nil || len(records) != 1 || records[0].ID != id || records[0].Message.Content != message.Content {
			t.Fatalf("committed records = %+v, %v", records, err)
		}
		got, err := reader.Get(t.Context(), item.ID)
		if err != nil || got.Title != message.Content || got.UpdatedAt != records[0].CreatedAt ||
			got.Mode != item.Mode || got.Model != item.Model || got.Workspace != item.Workspace {
			t.Fatalf("rebuilt session metadata = %+v, %v", got, err)
		}
		if !bytes.Equal(before, readTestFile(t, metaPath)) {
			t.Fatal("reading committed records rewrote the stale cache")
		}
	})
}

type ioWaitContext struct {
	context.Context
	waiting func()
}

func (c ioWaitContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func startIOLockProcess(t *testing.T, path string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIOLockProcessHelper$")
	cmd.Env = append(os.Environ(), "STARSCODE_TEST_IO_LOCK="+path)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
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
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("I/O lock helper = %q, %v", line, err)
	}
	return func() {
		t.Helper()
		if err := stdin.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIOLockProcessHelper(t *testing.T) {
	path := os.Getenv("STARSCODE_TEST_IO_LOCK")
	if path == "" {
		return
	}
	lock, err := lockIO(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "locked")
	if _, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err := unlockFile(lock); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

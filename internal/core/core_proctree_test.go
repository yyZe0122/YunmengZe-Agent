package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type processTestDriver struct {
	*countingDriver
	lifeOnlyFirst bool
	ready         chan context.Context
	closed        chan processTestClose
}

func (d *processTestDriver) Open(life context.Context, _ driver.TurnSpec) (driver.Handle, error) {
	return &processTestHandle{backend: d, life: life}, nil
}

type processTestHandle struct {
	backend   *processTestDriver
	life      context.Context
	processes []*proctree.InteractiveProcess
	observed  []proctree.Termination
	cutoffs   []time.Time
}

type processTestClose struct {
	cutoff    time.Time
	cutoffs   []time.Time
	observed  []proctree.Termination
	rechecked []proctree.Termination
}

type gatedProcessWork struct {
	context.Context
	gate <-chan struct{}
}

func (work gatedProcessWork) Done() <-chan struct{} {
	<-work.gate
	return work.Context.Done()
}

func (*processTestHandle) Ref() string { return "managed-fixture" }

func (h *processTestHandle) RunTurn(ctx context.Context, _ string, _ driver.TurnOptions) (string, error) {
	type blockedIO struct {
		read, write <-chan error
		work        context.Context
	}
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	defer openGate()
	var blocks []blockedIO
	for i := range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCoreManagedProcessFixture$", "--", "block")
		p, err := proctree.StartInteractive(cmd)
		if err != nil {
			return "", err
		}
		h.processes = append(h.processes, p)
		work := ctx
		if i == 0 && h.backend.lifeOnlyFirst {
			work = h.life
		}
		if i == 0 {
			p.ShutdownOnCancel(gatedProcessWork{work, gate})
		} else {
			p.ShutdownOnCancel(work)
		}
		reader := bufio.NewReader(p.Stdout)
		if line, err := reader.ReadString('\n'); line != "ready\n" || err != nil {
			return "", fmt.Errorf("managed fixture readiness %q: %v", line, err)
		}
		read, write := make(chan error, 1), make(chan error, 1)
		started := make(chan struct{}, 2)
		go func() {
			started <- struct{}{}
			_, readErr := io.Copy(io.Discard, reader)
			_, stderrErr := io.Copy(io.Discard, p.Stderr)
			read <- errors.Join(readErr, stderrErr)
		}()
		go func() {
			started <- struct{}{}
			_, err := p.Stdin.Write(bytes.Repeat([]byte{'x'}, 1<<20))
			write <- err
		}()
		<-started
		<-started
		blocks = append(blocks, blockedIO{read, write, work})
	}
	h.backend.ready <- ctx
	<-blocks[0].work.Done()
	// The owner has published its cutoff, but the cancellation callback for
	// the first process is still gated while Release starts cleanup.
	h.processes[0].Release()
	openGate()

	// These reads and writes must finish before Core can call Handle.Close.
	var runErr error
	for i, block := range blocks {
		if err := <-block.write; err == nil {
			runErr = errors.Join(runErr, errors.New("blocked write unexpectedly succeeded"))
		}
		runErr = errors.Join(runErr, <-block.read)
		cutoff := proctree.TeardownDeadline(block.work)
		h.cutoffs = append(h.cutoffs, cutoff)
		cleanup, cancel := proctree.TeardownContext(block.work, cutoff)
		h.observed = append(h.observed, h.processes[i].ShutdownContext(cleanup))
		cancel()
	}
	return "", errors.Join(context.Cause(ctx), runErr)
}

func (h *processTestHandle) Close(cleanup context.Context) error {
	cutoff, _ := cleanup.Deadline()
	result := processTestClose{cutoff: cutoff, cutoffs: h.cutoffs, observed: h.observed}
	var err error
	for _, p := range h.processes {
		got := p.ShutdownContext(cleanup)
		result.rechecked = append(result.rechecked, got)
		err = errors.Join(err, got.Err)
		p.Release()
	}
	h.backend.closed <- result
	return err
}

func TestCoreManagedProcessesShareRunAndShutdownCutoff(t *testing.T) {
	for _, closeCore := range []bool{false, true} {
		name := "CancelRun"
		if closeCore {
			name = "Core.Close"
		}
		t.Run(name, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeCoreConfig(t, config, "http://127.0.0.1")
			backend := &processTestDriver{
				countingDriver: &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects}},
				lifeOnlyFirst:  closeCore,
				ready:          make(chan context.Context, 1), closed: make(chan processTestClose, 1),
			}
			listener := newTestListener()
			c, err := start(t.Context(), config, startOptions{
				listen: listener.listen, log: session.NewMemoryTreeLog(), drivers: []driverRegistration{{"managed", backend}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			started, err := c.StartTurn(localipc.StartTurnParams{Workspace: workspace, Input: "block", Driver: new("managed")})
			if err != nil {
				t.Fatal(err)
			}
			var work context.Context
			select {
			case work = <-backend.ready:
			case premature := <-backend.closed:
				t.Fatalf("driver closed before work: %+v", premature)
			case <-time.After(6 * time.Second):
				t.Fatal("driver did not start both processes")
			}
			coreClosed := make(chan error, 1)
			if closeCore {
				go func() { coreClosed <- c.Close() }()
			} else if err := c.CancelRun(localipc.RunParams{TreeID: started.TreeID, RunID: started.RunID}); err != nil {
				t.Fatal(err)
			}
			var got processTestClose
			select {
			case got = <-backend.closed:
			case <-time.After(4 * time.Second):
				t.Fatal("work cancellation did not unblock the driver before Handle.Close")
			}
			var signal driver.Cancellation
			if cause := context.Cause(work); !errors.As(cause, &signal) {
				t.Fatalf("scheduled work cancellation = %v", cause)
			}
			want := signal.At.Add(closeGrace)
			if got.cutoff != want || len(got.cutoffs) != 2 || got.cutoffs[0] != want || got.cutoffs[1] != want {
				t.Fatalf("run cutoffs %v, handle cutoff %v, want %v", got.cutoffs, got.cutoff, want)
			}
			for i, term := range got.rechecked {
				if term.Scope != proctree.Tree || term.Err != nil || term != got.observed[i] {
					t.Fatalf("process %d close result %+v, got before Handle.Close %+v", i, term, got.observed[i])
				}
			}
			if closeCore {
				if err := <-coreClosed; err != nil {
					t.Fatal(err)
				}
			} else {
				awaitTurn(t, listener, started, cancelled)
			}
		})
	}
}

func TestCoreManagedProcessFixture(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 || os.Args[sep+1] != "block" {
		return
	}
	fmt.Fprintln(os.Stdout, "ready")
	time.Sleep(30 * time.Second)
	os.Exit(93)
}

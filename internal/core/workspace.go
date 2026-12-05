package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/native"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const errInvalidWorkspace = localipc.CommandError("invalid_workspace")

type workspaceEngine interface {
	driver.TurnRunner
	NewSession(context.Context, session.Mode, string) (session.Session, error)
	GetSession(context.Context, string) (session.Session, error)
	CloseBy(time.Time) error
}

type engineFactory func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error)

type nativeEngine struct {
	*agent.Engine
	driver.TurnRunner
}

func openNative(ctx context.Context, config, dir string, options agent.OpenOptions) (workspaceEngine, error) {
	engine, err := agent.Open(ctx, config, dir, options)
	if err != nil {
		return nil, err
	}
	runner, err := native.NewTurnRunner(engine)
	if err != nil {
		return nil, errors.Join(err, engine.Close())
	}
	return nativeEngine{Engine: engine, TurnRunner: runner}, nil
}

type workspace struct {
	path string
	info os.FileInfo
	id   string

	ready  chan struct{}
	engine workspaceEngine
	err    error
	stale  bool // protected by Core.mu
}

func resolveWorkspace(path string) (string, os.FileInfo, string, error) {
	if !filepath.IsAbs(path) || !utf8.ValidString(path) {
		return "", nil, "", errors.New("workspace must be an absolute directory path")
	}
	original, originalID, err := directoryInfo(path)
	if err != nil {
		return "", nil, "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, "", err
	}
	actual, id, err := directoryInfo(resolved)
	if err != nil {
		return "", nil, "", err
	}
	if originalID != id || !os.SameFile(original, actual) {
		return "", nil, "", fmt.Errorf("workspace %q changed identity while resolving it", path)
	}
	return resolved, actual, id, nil
}

func directoryInfo(path string) (os.FileInfo, string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%q is not a directory", path)
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer dir.Close()
	info, err = dir.Stat()
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%q is not a directory", path)
	}
	id, err := directoryID(dir, info)
	if err != nil {
		return nil, "", err
	}
	return info, id, nil
}

func workspaceMatches(path string, info os.FileInfo, id string) bool {
	stored, storedID, err := directoryInfo(path)
	return err == nil && os.SameFile(stored, info) && storedID == id
}

func workspaceChanged(path string) error {
	return commandError(errInvalidWorkspace, fmt.Errorf("workspace %q changed directory identity", path))
}

func (c *Core) markWorkspaceStale(w *workspace) {
	c.mu.Lock()
	// Keep the old Engine owned by this Core until shutdown.
	w.stale = true
	c.mu.Unlock()
}

func (c *Core) workspace(path string, info os.FileInfo, id string) (*workspace, error) {
	var entry *workspace
	for {
		c.mu.Lock()
		if c.closing {
			c.mu.Unlock()
			return nil, errClosing
		}
		index := slices.IndexFunc(c.workspaces, func(w *workspace) bool {
			// Both identities came from open handles, including on Windows.
			return !w.stale && w.id == id && os.SameFile(w.info, info)
		})
		if index < 0 {
			entry = &workspace{path: path, info: info, id: id, ready: make(chan struct{})}
			c.workspaces = append(c.workspaces, entry)
			c.mu.Unlock()
			break
		}
		cached := c.workspaces[index]
		c.mu.Unlock()
		select {
		case <-cached.ready:
		case <-c.life.Done():
			return nil, errClosing
		}
		if cached.err != nil {
			c.mu.Lock()
			stale := cached.stale
			c.mu.Unlock()
			if stale && workspaceMatches(path, info, id) {
				continue
			}
			return nil, cached.err
		}
		if workspaceMatches(cached.path, info, id) {
			return cached, nil
		}
		c.markWorkspaceStale(cached)
	}

	engine, err := c.openWorkspace(path)
	stale := err == nil && !workspaceMatches(path, info, id)
	if stale {
		err = workspaceChanged(path)
	}
	c.mu.Lock()
	if c.closing && !stale {
		err = errClosing
	}
	deadline := c.deadline
	if err != nil {
		index := slices.Index(c.workspaces, entry)
		c.workspaces = slices.Delete(c.workspaces, index, index+1)
		entry.stale = stale
		if deadline.IsZero() {
			deadline = time.Now().Add(closeGrace)
		}
	} else {
		entry.engine = engine
	}
	entry.err = err
	close(entry.ready)
	c.mu.Unlock()
	if err != nil && engine != nil {
		c.recordShutdownError(engine.CloseBy(deadline))
	}
	return entry, err
}

func (c *Core) openWorkspace(path string) (workspaceEngine, error) {
	snapshot, err := c.loadSnapshot()
	if err != nil {
		return nil, err
	}
	configDir := c.endpoint.ConfigDir()
	engine, err := c.factory(c.life, configDir, path, agent.OpenOptions{
		Snapshot: snapshot, SessionDir: filepath.Join(configDir, "platform", "v2", "native-sessions"),
	})
	if err != nil {
		return nil, commandError("engine_error", err)
	}
	return engine, nil
}

func (c *Core) loadSnapshot() (*providerconfig.Snapshot, error) {
	c.configMu.Lock()
	defer c.configMu.Unlock()
	if c.life.Err() != nil {
		return nil, errClosing
	}
	if c.snapshot == nil {
		snapshot, err := providerconfig.LoadSnapshot(c.endpoint.ConfigDir())
		if err != nil {
			return nil, commandError("config_error", err)
		}
		c.snapshot = snapshot
	}
	return c.snapshot, nil
}

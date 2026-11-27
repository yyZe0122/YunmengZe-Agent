package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
)

func TestOfflineSessionCommands(t *testing.T) {
	home := filepath.Join(t.TempDir(), "uninitialized")
	t.Setenv("YMZ_HOME", home)
	ctx := t.Context()
	warning := "warning: \"ymz db check\" is deprecated; use \"ymz sessions check\"\n"
	for _, test := range []struct {
		args   []string
		stdout string
		stderr string
	}{
		{[]string{"sessions"}, "[]\n", ""},
		{[]string{"sessions", "check"}, "sessions OK\n", ""},
		{[]string{"db", "check"}, "sessions OK\n", warning},
	} {
		var out, errOut bytes.Buffer
		err := run(ctx, test.args, &out, &errOut)
		if err != nil || out.String() != test.stdout || errOut.String() != test.stderr {
			t.Fatalf("%v = %q, %q, %v", test.args, out.String(), errOut.String(), err)
		}
	}

	var out, errOut bytes.Buffer
	if err := run(ctx, []string{"paths"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var paths map[string]string
	want := map[string]string{"config": home, "sessions": filepath.Join(home, "sessions"), "workspace": cwd}
	if err := json.Unmarshal(out.Bytes(), &paths); err != nil || !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, %v, want %v", paths, err, want)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline commands touched the config directory: %v", err)
	}
}

func TestSessionsListIncludesCurrentWorkspaceRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("YMZ_HOME", home)
	ctx := t.Context()
	store, err := session.Open(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := store.Create(ctx, session.Session{Workspace: workspace, Title: "current", Model: "test/model", Mode: session.Plan})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []session.Session{
		{Workspace: filepath.Join(home, "other")},
		{Workspace: workspace, ParentID: root.ID},
	} {
		if _, err := store.Create(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	if err := run(ctx, []string{"sessions"}, &out, &errOut); err != nil || errOut.Len() != 0 {
		t.Fatalf("sessions = %v, %q", err, errOut.String())
	}
	var items []session.Session
	if err := json.Unmarshal(out.Bytes(), &items); err != nil || !reflect.DeepEqual(items, []session.Session{root}) {
		t.Fatalf("sessions = %s, %v", out.String(), err)
	}
}

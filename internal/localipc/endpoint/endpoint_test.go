package endpoint

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestEndpointKeyVector(t *testing.T) {
	const user = "S-1-5-21-1-2-3-1001"
	const path = `\\?\Volume{11111111-2222-3333-4444-555555555555}\STARSCODE\CONFIG`
	const want = "20bb61b1e61f8163e6820e9743ad94dd1617d24f9f8293e67ed7d3915e22eb04"
	if got := endpointKey(user, path); got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}
	if endpointKey("S-1-5-21-1-2-3-1002", path) == want || endpointKey(user, path+`\CHILD`) == want {
		t.Fatal("different user or directory reused the key")
	}
}

func TestEndpointRejectsInvalidInput(t *testing.T) {
	for _, path := range []string{"", " \t\n", "config\x00child", "config\xff"} {
		if ep, err := Resolve(path); ep.Key() != "" || err == nil || errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("Resolve(%q) = %v, %v", path, ep, err)
		}
	}
	ctx := context.Background()
	if l, err := Listen(ctx, Endpoint{}); l != nil || err == nil || errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Listen(zero) = %v, %v", l, err)
	}
	if c, err := Dial(ctx, Endpoint{}); c != nil || err == nil || errors.Is(err, ErrNotRunning) || errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Dial(zero) = %v, %v", c, err)
	}
	if c, err := DialOrLaunch(ctx, Endpoint{}, func(context.Context) error {
		t.Error("zero Endpoint reached launch")
		return nil
	}); c != nil || err == nil || errors.Is(err, ErrNotRunning) || errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("DialOrLaunch(zero) = %v, %v", c, err)
	}
}

func TestEndpointOtherPlatforms(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		return
	}
	if _, err := Resolve(t.TempDir()); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Resolve = %v, want errors.ErrUnsupported", err)
	}
}

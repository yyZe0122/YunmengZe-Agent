//go:build unix

package tui

import (
	"context"
	"os/signal"
	"syscall"
)

func notifyCoreHangup() (<-chan struct{}, func()) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP)
	return ctx.Done(), stop
}

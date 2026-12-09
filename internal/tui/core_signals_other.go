//go:build !unix

package tui

func notifyCoreHangup() (<-chan struct{}, func()) { return nil, func() {} }

//go:build !darwin

package agentenv

import "context"

func checkCodexManagedPreferences(context.Context) error { return nil }

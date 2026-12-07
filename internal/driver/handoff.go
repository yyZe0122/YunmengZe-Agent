package driver

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxHandoffBytes                       = 8 << 10
	InvalidHandoff         SelectionError = "invalid_handoff"
	HandoffUnsupported     SelectionError = "handoff_unsupported"
	HandoffContextOverflow SelectionError = "handoff_context_overflow"
	HandoffUnconfirmed     SelectionError = "handoff_delivery_unconfirmed"
)

// Handoff is the confirmed user text for a single new backend session.
// It travels only with the running turn.
type Handoff struct {
	body string
}

func NewHandoff(body string) (Handoff, error) {
	if len(body) > MaxHandoffBytes || !utf8.ValidString(body) || strings.TrimSpace(body) == "" {
		return Handoff{}, InvalidHandoff
	}
	return Handoff{body: body}, nil
}

func (h Handoff) Bytes() int     { return len(h.body) }
func (h Handoff) SHA256() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(h.body))) }

// UserMessage preserves the exact summary bytes and identifies their boundary.
func (h Handoff) UserMessage(input string) string {
	return "User-confirmed handoff summary (" + strconv.Itoa(h.Bytes()) + " UTF-8 bytes):\n" +
		h.body + "\n\nCurrent request:\n" + input
}

// HandoffReceipt confirms delivery to the current backend. A driver must stop
// the turn if the receipt cannot be committed.
type HandoffReceipt func(sha256 string) error

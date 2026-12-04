// Package endpoint provides authenticated local transports for Core.
package endpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"unicode/utf8"
)

var (
	ErrNotRunning       = errors.New("endpoint: core is not running")
	ErrAlreadyRunning   = errors.New("endpoint: core is already running")
	ErrIdentityMismatch = errors.New("endpoint: peer identity mismatch")
	ErrInsecureEndpoint = errors.New("endpoint: insecure endpoint path or permissions")
)

// Endpoint binds an OS address to a user and a canonical configuration directory.
// Its zero value is invalid. Use Resolve to obtain an Endpoint.
type Endpoint struct {
	address   string
	configDir string
	key       string
	identity  endpointIdentity
}

func (e Endpoint) Address() string   { return e.address }
func (e Endpoint) ConfigDir() string { return e.configDir }
func (e Endpoint) Key() string       { return e.key }

func (e Endpoint) validate() error {
	if e.key == "" {
		return errors.New("endpoint: use Resolve to obtain an endpoint")
	}
	return nil
}

// Resolve derives the endpoint without creating or changing the configuration directory.
func Resolve(configDir string) (Endpoint, error) {
	if strings.TrimSpace(configDir) == "" || strings.ContainsRune(configDir, 0) || !utf8.ValidString(configDir) {
		return Endpoint{}, errors.New("endpoint: invalid configuration directory")
	}
	return resolve(configDir)
}

func endpointKey(user, configDir string) string {
	sum := sha256.Sum256([]byte(user + "\x00" + configDir))
	return hex.EncodeToString(sum[:])
}

// Listen uses ctx only while taking ownership of the endpoint. Close releases it.
func Listen(ctx context.Context, ep Endpoint) (net.Listener, error) {
	if err := ep.validate(); err != nil {
		return nil, err
	}
	return listen(ctx, ep)
}

// Dial uses ctx only while connecting and checking the peer's identity.
func Dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	if err := ep.validate(); err != nil {
		return nil, err
	}
	return dial(ctx, ep)
}

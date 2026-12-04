//go:build !windows && !darwin && !linux

package endpoint

import (
	"context"
	"errors"
	"net"
)

type endpointIdentity struct{}

func resolve(string) (Endpoint, error) { return Endpoint{}, errors.ErrUnsupported }

func listen(context.Context, Endpoint) (net.Listener, error) { return nil, errors.ErrUnsupported }

func dial(context.Context, Endpoint) (net.Conn, error) { return nil, errors.ErrUnsupported }

package core

import (
	"context"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestEphemeralCorePipeDisconnectAndContextCancellation(t *testing.T) {
	for _, trigger := range []string{"disconnect", "signal"} {
		t.Run(trigger, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			config := t.TempDir()
			c, pipe, err := StartEphemeral(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			client := connectWire(t, pipe)
			if c.log.Persistent() || c.listener != nil || c.Endpoint().Address() != "" || c.bindInteractions != nil || c.configDir != config {
				t.Fatal("ephemeral Core shares persistent storage, endpoint or interaction binding")
			}
			resultWire[localipc.Empty](t, callWire(t, client, "ping", "ping", localipc.Empty{}), "ping")
			if trigger == "signal" {
				cancel()
			} else if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-c.done:
			case <-time.After(4 * time.Second):
				t.Fatal("ephemeral Core survived loss of its client")
			}
			if err := c.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

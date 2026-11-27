package providerhttp

import (
	"errors"
	"strings"
	"testing"
)

func TestSSEDistinguishesRawByteLimitFromEOF(t *testing.T) {
	const maximum = 64
	stream := "data: ok\r\n\r\n" + strings.Repeat(":\r\n", maximum*4/3+1)
	for _, test := range []struct {
		name string
		body string
		over bool
	}{
		{"natural EOF at limit", stream[:maximum*4], false},
		{"raw limit exhausted", stream, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var frames int
			err := SSE(strings.NewReader(test.body), maximum, func(_ string, data []byte) (bool, error) {
				frames++
				if string(data) != "ok" {
					t.Errorf("event data = %q, want ok", data)
				}
				return false, nil
			})
			if frames != 1 {
				t.Fatalf("read %d frames, want 1", frames)
			}
			if test.over {
				if err == nil || err.Error() != "provider stream exceeds configured limit" {
					t.Fatalf("SSE error = %v, want stream limit error", err)
				}
			} else if !errors.Is(err, ErrStreamEOF) {
				t.Fatalf("SSE error = %v, want ErrStreamEOF", err)
			}
		})
	}
}

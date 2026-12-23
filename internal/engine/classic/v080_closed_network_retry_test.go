package classic

import (
	"fmt"
	"net"
	"testing"
)

func TestIsTransientPlannerErrorClosedNetworkConnection(t *testing.T) {
	err := fmt.Errorf("classic openai: request failed: %w", &net.OpError{
		Op:  "write",
		Net: "tcp",
		Err: net.ErrClosed,
	})
	if !IsTransientPlannerError(err) {
		t.Fatalf("closed network connection should be retried while caller context remains active, got %v", err)
	}
}

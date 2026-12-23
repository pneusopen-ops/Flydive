package classic

import (
	"testing"
	"time"
)

func TestV080FasterInteractiveSettleDefaults(t *testing.T) {
	if defaultInterStepSettleDelay != 30*time.Millisecond {
		t.Fatalf("inter-step settle default = %s, want 30ms", defaultInterStepSettleDelay)
	}
	if defaultPostScrollSettleDelay != 100*time.Millisecond {
		t.Fatalf("post-scroll settle default = %s, want 100ms", defaultPostScrollSettleDelay)
	}
}

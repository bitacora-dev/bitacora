package systemd

import (
	"math"
	"testing"
)

func TestFormatUsecUnsetSystemdTimestamp(t *testing.T) {
	for _, value := range []uint64{0, math.MaxUint64} {
		if got := formatUsec(value); got != "" {
			t.Errorf("formatUsec(%d) = %q; want empty", value, got)
		}
	}
}

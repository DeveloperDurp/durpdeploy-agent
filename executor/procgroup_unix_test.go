//go:build unix

package executor

import (
	"math"
	"testing"
)

func TestValidProcessGroupID(t *testing.T) {
	// Exercise only the predicate. Never send a signal to a synthetic group.
	for _, id := range []int64{-1, 0, 1, 1 << 32, 1<<32 + 1} {
		if validProcessGroupID(int(id)) {
			t.Errorf("accepted invalid process group %d", id)
		}
	}
	for _, id := range []int{2, math.MaxInt32} {
		if !validProcessGroupID(id) {
			t.Errorf("rejected process group %d", id)
		}
	}
}

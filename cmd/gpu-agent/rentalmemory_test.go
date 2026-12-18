package main

import (
	"strings"
	"testing"

	"github.com/serverroom/gpu-marketplace/internal/vmrt"
)

func TestRentalMemoryOutcome(t *testing.T) {
	laptop := vmrt.Spec{TotalMemMB: 63698}
	for _, c := range []struct {
		spec vmrt.Spec
		gb   int
		want string
	}{
		{withCeiling(laptop, 52), 52, "Each rental gets 52 GB of memory from the next rental on"},
		{withCeiling(laptop, 60), 60, "the most the agent gives on this machine, under the 60 GB chosen"},
		{laptop, 0, "the agent's own memory again: 56 GB"},
		{func() vmrt.Spec { s := withCeiling(laptop, 52); s.Unified = true; return s }(), 52, "uses its memory pool"},
	} {
		if got := rentalMemoryOutcome(c.spec, c.gb); !strings.Contains(got, c.want) {
			t.Errorf("%d GB: %q lacks %q", c.gb, got, c.want)
		}
	}
}

func withCeiling(s vmrt.Spec, gb int) vmrt.Spec {
	s.RentalMemoryMB = gb * 1024
	return s
}

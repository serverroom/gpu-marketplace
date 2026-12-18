package vmrt

import "testing"

func TestGuestMemoryOSReserve(t *testing.T) {
	cases := []struct {
		name             string
		total, osReserve int
		want             int
	}{
		{"linux 64 GB keeps a tenth", 65406, 0, 65406 - 6540},
		{"windows 64 GB keeps a tenth plus 4 GB", 65406, 4096, 65406 - 6540 - 4096},
		{"windows 16 GB keeps the 4 GB floor plus 4 GB", 16384, 4096, 16384 - 4096 - 4096},
		{"windows 8 GB keeps the floor plus 4 GB: too small", 8192, 4096, 0},
	}
	for _, c := range cases {
		got := Spec{TotalMemMB: c.total, OSReserveMB: c.osReserve}.GuestMemoryMB()
		if got != c.want {
			t.Errorf("%s: GuestMemoryMB() = %d, want %d", c.name, got, c.want)
		}
	}
}

// A host's ceiling (setup --rental-memory-gb) only ever lowers what a rental
// gets: the 62 GB laptop of chat 7677 rents 52 GB instead of 55 and keeps 10
// for its desktop. Never above the agent's own figure, never on a unified
// machine (its rental memory is its GPU's), never under the 2 GB minimum.
func TestGuestMemoryHostCeiling(t *testing.T) {
	laptop := 63698 // 62.2 GB
	own := laptop - laptop/10
	cases := []struct {
		name string
		spec Spec
		want int
	}{
		{"no ceiling: the agent's own", Spec{TotalMemMB: laptop}, own},
		{"52 GB chosen", Spec{TotalMemMB: laptop, RentalMemoryMB: 52 * 1024}, 52 * 1024},
		{"more than the agent gives is not given", Spec{TotalMemMB: laptop, RentalMemoryMB: 60 * 1024}, own},
		{"a unified machine keeps its pool", Spec{TotalMemMB: laptop, RentalMemoryMB: 52 * 1024, Unified: true}, own},
		{"windows: the ceiling under the OS reserve", Spec{TotalMemMB: laptop, OSReserveMB: 4096, RentalMemoryMB: 40 * 1024}, 40 * 1024},
		{"under the 2 GB minimum: too small", Spec{TotalMemMB: laptop, RentalMemoryMB: 1024}, 0},
	}
	for _, c := range cases {
		if got := c.spec.GuestMemoryMB(); got != c.want {
			t.Errorf("%s: GuestMemoryMB() = %d, want %d", c.name, got, c.want)
		}
	}
}

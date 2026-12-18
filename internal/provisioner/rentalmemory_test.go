package provisioner

import (
	"testing"
)

// chat 7677: a 62 GB laptop whose desktop leaves ~53 GB free read as busy
// forever, since a rental took the machine's less a tenth (55 GB). With the
// host's ceiling (setup --rental-memory-gb 52) a rental gets 52 GB, the
// listing says so, and 53 GB free is enough.
func TestTheHostsRentalMemoryCeiling(t *testing.T) {
	noRelay(t)
	old := RentalMemoryChoice
	t.Cleanup(func() { RentalMemoryChoice = old })
	h := hostedHost(t)
	h.Files["/proc/meminfo"] = []byte("MemTotal:       65228000 kB\nMemAvailable:   55574528 kB\n") // 62.2 GB, 53 GB free

	RentalMemoryChoice = func() int { return 0 }
	c := Detect(h, "linux", "amd64", dataDir, version).Capability()
	if c.HostBusy == nil || c.HostBusy.MemoryShortGB < 1 || c.Guest == nil || c.Guest.MemoryGB != 55 {
		t.Fatalf("no ceiling: guest %+v host_busy %+v", c.Guest, c.HostBusy)
	}

	RentalMemoryChoice = func() int { return 52 * 1024 }
	p := Detect(h, "linux", "amd64", dataDir, version)
	if spec, _ := p.RuntimeSpec(); spec.GuestMemoryMB() != 52*1024 {
		t.Fatalf("spec memory = %d MB", spec.GuestMemoryMB())
	}
	c = p.Capability()
	if c.Guest == nil || c.Guest.MemoryGB != 52 {
		t.Fatalf("guest = %+v", c.Guest)
	}
	if c.HostBusy != nil && c.HostBusy.MemoryShortGB != 0 {
		t.Errorf("53 GB free must cover a 52 GB rental: host_busy %+v", c.HostBusy)
	}

	// A ceiling above what the agent gives changes nothing.
	RentalMemoryChoice = func() int { return 60 * 1024 }
	if c := Detect(h, "linux", "amd64", dataDir, version).Capability(); c.Guest == nil || c.Guest.MemoryGB != 55 {
		t.Errorf("a 60 GB ceiling: guest %+v", c.Guest)
	}
}

package provisioner

import (
	"strings"
	"testing"

	"github.com/serverroom/gpu-marketplace/internal/vmrt/fakehost"
)

// agxOrin is a Jetson AGX Orin 64GB Developer Kit on JetPack 7.2.2 with the
// container runtime and the toolkit's csv-mode CDI spec in place; its GPU's
// nodes are the video group's, as Jetson Linux's udev rules make them.
func agxOrin(t *testing.T) *fakehost.Host {
	t.Helper()
	h := fakehost.New()
	h.Files["/proc/device-tree/compatible"] = []byte("nvidia,p3737-0000+p3701-0005\x00nvidia,p3701-0005\x00nvidia,tegra234\x00")
	h.Files["/proc/device-tree/model"] = []byte("NVIDIA Jetson AGX Orin Developer Kit\x00")
	h.Files["/proc/meminfo"] = []byte("MemTotal:       65848164 kB\nMemAvailable:   60000000 kB\n")
	h.Files["/etc/nv_tegra_release"] = []byte("# R39 (release), REVISION: 2.2, GCID: 41712345, BOARD: generic, EABI: aarch64\n")
	h.Files["/etc/os-release"] = []byte("PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n")
	h.Files["/etc/subuid"] = []byte("containers:2147483647:2147483648\n")
	h.Files["/etc/cdi/nvidia.json"] = []byte(`{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu",
		"devices":[{"name":"all","containerEdits":{"deviceNodes":[{"path":"/dev/nvmap"},{"path":"/dev/nvhost-ctrl-gpu"},{"path":"/dev/nvgpu/igpu0/ctrl"}]}}],
		"containerEdits":{"mounts":[{"hostPath":"/usr/lib/aarch64-linux-gnu/nvidia/libcuda.so.1","containerPath":"/usr/lib/aarch64-linux-gnu/nvidia/libcuda.so.1"}]}}`)
	for _, n := range []string{"/dev/nvmap", "/dev/nvhost-ctrl-gpu", "/dev/nvgpu/igpu0/ctrl"} {
		h.Files[n] = nil
	}
	h.Outputs["podman version --format {{.Client.Version}}"] = "4.9.3\n"
	h.Outputs["stat -L -c %a %g %n"] = "660 44 /dev/nvmap\n660 44 /dev/nvhost-ctrl-gpu\n660 44 /dev/nvgpu/igpu0/ctrl\n"
	h.Files[dataDir] = nil
	h.Outputs["df --output=avail"] = " Avail\n  900G\n"
	h.Outputs["df -B1G --output=source,target,fstype,avail "+dataDir] = "Filesystem Mounted on Type Avail\n/dev/nvme0n1p1 / ext4 900G\n"
	return h
}

func TestAJetsonAGXOrinRentsAsAContainerSharingItsGPU(t *testing.T) {
	p := detectARM(t, agxOrin(t))
	c := p.Capability()
	if c.Kind != KindContainerJetson || !p.IsContainer() {
		t.Fatalf("kind %q", c.Kind)
	}
	if c.GPUCount == nil || *c.GPUCount != 1 || len(c.GPUs) != 1 {
		t.Fatalf("gpus %v %+v", c.GPUCount, c.GPUs)
	}
	if g := c.GPUs[0]; g.Model != "NVIDIA Jetson AGX Orin 64GB" || !g.Unified || !c.UnifiedMemory {
		t.Errorf("gpu %+v, unified %v", g, c.UnifiedMemory)
	}
	// What still stands between it and renters is its own container test
	// boot, and nothing of a microVM's or of nvidia-smi's.
	if len(c.Reasons) == 0 {
		t.Fatal("ready before any container test boot")
	}
	for _, r := range c.Reasons {
		if !strings.Contains(r, "test boot") {
			t.Errorf("reason %q", r)
		}
	}
	spec, _ := p.RuntimeSpec()
	if len(spec.GPUs) != 1 || spec.GPUs[0] != "tegra:tegra234" || !spec.SharedGPU || !spec.Unified {
		t.Errorf("spec gpus %v shared %v unified %v", spec.GPUs, spec.SharedGPU, spec.Unified)
	}
}

func TestAJetsonOnJetPack6IsToldToFlashJetPack7(t *testing.T) {
	h := agxOrin(t)
	h.Files["/etc/nv_tegra_release"] = []byte("# R36 (release), REVISION: 4.3, GCID: 38968081, BOARD: generic, EABI: aarch64\n")
	h.Outputs["podman version --format {{.Client.Version}}"] = "3.4.4\n"
	c := detectARM(t, h).Capability()
	if c.Ready || c.Kind != KindContainerJetson || len(c.Reasons) != 1 {
		t.Fatalf("ready %v kind %q reasons %v", c.Ready, c.Kind, c.Reasons)
	}
	if r := c.Reasons[0]; !strings.Contains(r, "JetPack 6") || !strings.Contains(r, "JetPack 7.2 or later") || !strings.Contains(r, "3.4") {
		t.Errorf("reason %q", r)
	}
}

func TestAJetsonWithoutItsReleaseFileIsNotGuessedAt(t *testing.T) {
	h := agxOrin(t)
	delete(h.Files, "/etc/nv_tegra_release")
	c := detectARM(t, h).Capability()
	if c.Ready || len(c.Reasons) != 1 || !strings.Contains(c.Reasons[0], "/etc/nv_tegra_release") {
		t.Fatalf("ready %v reasons %v", c.Ready, c.Reasons)
	}
}

func TestAJetsonThatIsNoOrinIsToldOnlyOrinsRent(t *testing.T) {
	h := agxOrin(t)
	h.Files["/proc/device-tree/compatible"] = []byte("nvidia,p2972-0000\x00nvidia,tegra194\x00")
	h.Files["/proc/device-tree/model"] = []byte("Jetson-AGX\x00")
	c := detectARM(t, h).Capability()
	if c.Ready || c.GPUCount == nil || *c.GPUCount != 0 || len(c.GPUs) != 0 {
		t.Fatalf("ready %v gpus %v %+v", c.Ready, c.GPUCount, c.GPUs)
	}
	if len(c.Reasons) != 1 || !strings.Contains(c.Reasons[0], "Jetson Orin") || !strings.Contains(c.Reasons[0], "tegra194") {
		t.Errorf("reasons %v", c.Reasons)
	}
}

func TestAJetsonWhoseGPUOnlyRootCanOpenIsTold(t *testing.T) {
	h := agxOrin(t)
	h.Outputs["stat -L -c %a %g %n"] = "600 0 /dev/nvmap\n660 44 /dev/nvhost-ctrl-gpu\n660 44 /dev/nvgpu/igpu0/ctrl\n"
	c := detectARM(t, h).Capability()
	found := false
	for _, r := range c.Reasons {
		found = found || strings.Contains(r, "/dev/nvmap can be opened only by root")
	}
	if c.Ready || !found {
		t.Fatalf("ready %v reasons %v", c.Ready, c.Reasons)
	}
}

func TestAJetsonWithNoGPUDeviceInItsCDISpecIsTold(t *testing.T) {
	h := agxOrin(t)
	h.Files["/etc/cdi/nvidia.json"] = []byte(`{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","devices":[{"name":"0","containerEdits":{}}]}`)
	c := detectARM(t, h).Capability()
	found := false
	for _, r := range c.Reasons {
		found = found || strings.Contains(r, `no device "all"`)
	}
	if c.Ready || !found {
		t.Fatalf("ready %v reasons %v", c.Ready, c.Reasons)
	}
}

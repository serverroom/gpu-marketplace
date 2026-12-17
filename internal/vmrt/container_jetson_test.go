package vmrt

import (
	"strings"
	"testing"

	"github.com/serverroom/gpu-marketplace/internal/vmrt/fakehost"
)

func jetsonHost() *fakehost.Host {
	h := fakehost.New()
	h.Files["/proc/device-tree/compatible"] = []byte("nvidia,p3737-0000+p3701-0005\x00nvidia,p3701-0005\x00nvidia,tegra234\x00")
	h.Files[containerCDIPath] = []byte(`{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu",
		"devices":[{"name":"all","containerEdits":{"deviceNodes":[{"path":"/dev/nvmap"},{"path":"/dev/dri/renderD128"}]}}]}`)
	h.Files["/dev/nvmap"] = nil
	h.Files["/dev/dri/renderD128"] = nil
	return h
}

func TestAJetsonsCDISpecIsCheckedByItsOwnNodes(t *testing.T) {
	h := jetsonHost()
	// A platform DRM node has no PCI vendor: on a Jetson it is not a problem.
	if p := ContainerCDIProblem(h); p != "" {
		t.Fatalf("a good spec: %q", p)
	}
	delete(h.Files, "/dev/dri/renderD128")
	if p := ContainerCDIProblem(h); !strings.Contains(p, "/dev/dri/renderD128, which does not exist") {
		t.Errorf("a missing node: %q", p)
	}
	h.Files[containerCDIPath] = []byte(`{"devices":[{"name":"0"}]}`)
	if p := ContainerCDIProblem(h); !strings.Contains(p, `no device "all"`) {
		t.Errorf("no device all: %q", p)
	}
	h.Files[containerCDIPath] = []byte(`{"devices":[{"name":"all"}]}`)
	if p := ContainerCDIProblem(h); !strings.Contains(p, "names no device node") {
		t.Errorf("no node: %q", p)
	}
	delete(h.Files, containerCDIPath)
	if p := ContainerCDIProblem(h); !strings.Contains(p, "missing or unreadable") {
		t.Errorf("no spec: %q", p)
	}
}

func TestTheCDISpecOfAJetsonIsMadeInCSVMode(t *testing.T) {
	h := jetsonHost()
	if err := generateContainerCDI(h, nil); err != nil {
		t.Fatal(err)
	}
	if !h.Ran("run nvidia-ctk cdi generate --format=json --output=" + containerCDIPath + " --mode=csv") {
		t.Errorf("calls %v", h.Calls)
	}
	other := fakehost.New()
	other.Files[containerCDIPath] = []byte(`{"devices":[]}`)
	if err := generateContainerCDI(other, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range other.Calls {
		if strings.Contains(c, "--mode=csv") {
			t.Errorf("a machine that is no Jetson: %q", c)
		}
	}
}

func TestAJetsonsGPUGroupsAreReadFromItsNodes(t *testing.T) {
	h := jetsonHost()
	h.Outputs["stat -L -c"] = "660 44 /dev/nvmap\n660 992 /dev/dri/renderD128\n"
	if gids, p := JetsonGPUGroups(h); p != "" || len(gids) != 2 || gids[0] != 44 || gids[1] != 992 {
		t.Errorf("video and render: %v %q", gids, p)
	}
	h.Outputs["stat -L -c"] = "666 44 /dev/nvmap\n666 992 /dev/dri/renderD128\n"
	if gids, p := JetsonGPUGroups(h); p != "" || len(gids) != 0 {
		t.Errorf("open to all: %v %q", gids, p)
	}
	h.Outputs["stat -L -c"] = "660 0 /dev/nvmap\n"
	if _, p := JetsonGPUGroups(h); !strings.Contains(p, "only by root") {
		t.Errorf("root's group is never mapped: %q", p)
	}
}

func TestARentalOnAJetsonGetsItsGPUGroupsAndNothingElse(t *testing.T) {
	h := jetsonHost()
	spec := Spec{Arch: "arm64", DataDir: "/var/lib/gpu-agent", GPUs: []string{"tegra:tegra234"}, SharedGPU: true, Unified: true,
		TotalMemMB: 65536, CPUs: 12, DiskGB: 200}
	rt := NewContainer(h, spec, nil, ContainerImageRef, JetsonCDIRefs(), nil)
	rt.SetJetson([]int{44, 992})
	args := strings.Join(rt.runArgs("gpu-rental-r1", "/k", "/v", "/r", "/s", StartOptions{}), " ")
	for _, want := range []string{
		"--userns=auto:size=65536,gidmapping=44:44:1,gidmapping=992:992:1",
		"--env GPUAGENT_GPU_GIDS=44 992",
		"--device nvidia.com/gpu=all",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	// Any other machine's rental maps no host group.
	plain := NewContainer(h, spec, nil, ContainerImageRef, []string{"nvidia.com/gpu=GPU-1"}, nil)
	args = strings.Join(plain.runArgs("gpu-rental-r1", "/k", "/v", "/r", "/s", StartOptions{}), " ")
	if !strings.Contains(args, "--userns=auto:size=65536 ") || strings.Contains(args, "gidmapping") || strings.Contains(args, "GPUAGENT_GPU_GIDS") {
		t.Errorf("a machine that is no Jetson: %s", args)
	}
}

func TestAJetsonsTestBootIsDecidedByCUDA(t *testing.T) {
	clean := StopResult{Wiped: true, GPUClean: true}
	rep := ParseSerial("GPUAGENT-SELFTEST BEGIN\nGPUAGENT-SELFTEST CUDA 0, Orin, 62857\nGPUAGENT-SELFTEST INTERNET ok\nGPUAGENT-SELFTEST END\n")
	if len(rep.CUDA) != 1 || rep.CUDA[0].Name != "Orin" || rep.CUDA[0].MemoryMB != 62857 {
		t.Fatalf("cuda rows %+v", rep.CUDA)
	}
	if passed, gpu, problems := EvaluateContainer(rep, true, 1, nil, true, clean); !passed || !gpu {
		t.Errorf("CUDA saw the GPU: %v %v %v", passed, gpu, problems)
	}
	rep = ParseSerial("GPUAGENT-SELFTEST BEGIN\nGPUAGENT-SELFTEST CUDAFAIL cuInit returned 999\nGPUAGENT-SELFTEST INTERNET ok\nGPUAGENT-SELFTEST END\n")
	if passed, _, problems := EvaluateContainer(rep, true, 1, nil, true, clean); passed || len(problems) != 1 || !strings.Contains(problems[0], "cuInit returned 999") {
		t.Errorf("CUDA failed: %v %v", passed, problems)
	}
	// With no CUDA probe, nvidia-smi decides, as before.
	rep = ParseSerial("GPUAGENT-SELFTEST BEGIN\nGPUAGENT-SELFTEST INTERNET ok\nGPUAGENT-SELFTEST END\n")
	if passed, _, problems := EvaluateContainer(rep, true, 1, nil, true, clean); passed || !strings.Contains(strings.Join(problems, ";"), "saw 0 of 1 GPUs") {
		t.Errorf("no probe: %v %v", passed, problems)
	}
}

func TestOnlyAJetsonsProbeAsksCUDA(t *testing.T) {
	if strings.Contains(probeScript(nil, false), "libcuda") {
		t.Error("the probe of a machine that is no Jetson asks CUDA")
	}
	if s := probeScript(nil, true); !strings.Contains(s, `ctypes.CDLL("libcuda.so.1")`) || !strings.Contains(s, "say END") {
		t.Errorf("a Jetson's probe: %s", s)
	}
}

func TestTheEntrypointPutsTheRenterInTheGPUsGroupsOnly(t *testing.T) {
	if !strings.Contains(containerEntrypoint, "GPUAGENT_GPU_GIDS") || !strings.Contains(containerEntrypoint, "*[!0-9]*|0) continue") {
		t.Error("the entrypoint does not take the GPU's groups, or would take root's")
	}
}

func TestPodmanVersionIsRead(t *testing.T) {
	h := fakehost.New()
	h.Outputs["podman version --format {{.Client.Version}}"] = "4.9.3\n"
	if !PodmanTakesCDI(h) {
		t.Error("4.9.3")
	}
	h.Outputs["podman version --format {{.Client.Version}}"] = "3.4.4\n"
	if PodmanTakesCDI(h) {
		t.Error("3.4.4")
	}
	h.Outputs["podman version --format {{.Client.Version}}"] = "5.4.2\n"
	if !PodmanTakesCDI(h) {
		t.Error("5.4.2")
	}
}

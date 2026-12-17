package provisioner

import (
	"fmt"
	"time"

	"github.com/serverroom/gpu-marketplace/internal/control"
	"github.com/serverroom/gpu-marketplace/internal/jetson"
	"github.com/serverroom/gpu-marketplace/internal/netguard"
	"github.com/serverroom/gpu-marketplace/internal/vmrt"
)

// KindContainerJetson is the hardened container a Jetson Orin rents as: the
// DGX Spark's container (KindContainer), its GPU shared over CDI from the
// Jetson's own driver in the NVIDIA Container Toolkit's csv mode. A Jetson's
// GPU is part of its SoC and on no PCI bus, so no microVM can be given it.
const KindContainerJetson = "container-jetson"

// jetsonReasons are the checks a Jetson has before the container's own: it is
// an Orin, and its podman can take the GPU over CDI (JetPack 7.2 or later).
// done is true when nothing after them can pass.
func jetsonReasons(h vmrt.Host, b jetson.Board) (findings []Finding, done bool) {
	add := func(kind ReasonKind, format string, a ...interface{}) {
		findings = append(findings, Finding{Kind: kind, Text: fmt.Sprintf(format, a...)})
	}
	if !b.Orin() {
		what := "NVIDIA Jetson (" + b.Tegra + ")"
		if b.Model != "" {
			what = b.Model + " (" + b.Tegra + ")"
		}
		add(ReasonHuman, "this machine is an %s; the agent rents a Jetson Orin (AGX Orin, Orin NX or Orin Nano) only", what)
		return findings, true
	}
	if _, err := h.LookPath("podman"); err == nil && !vmrt.PodmanTakesCDI(h) {
		major, minor := vmrt.PodmanVersion(h)
		if b.L4TMajor > 0 && b.L4TMajor < jetson.MinL4TMajor {
			add(ReasonHuman, "this Jetson runs %s (Jetson Linux R%d), whose podman (%d.%d) cannot give the GPU to a container: flash JetPack 7.2 or later (Jetson Linux R%d, Ubuntu 24.04) and the agent carries on by itself", b.JetPack(), b.L4TMajor, major, minor, jetson.MinL4TMajor)
		} else {
			add(ReasonHuman, "podman %d.%d cannot give the GPU to a container (it takes podman 4.1 or later; JetPack 7.2 ships 4.9)", major, minor)
		}
		return findings, true
	}
	if b.L4TMajor == 0 {
		add(ReasonHuman, "the Jetson Linux release could not be read (/etc/nv_tegra_release is missing): this agent rents a Jetson on JetPack 7.2 or later")
		return findings, true
	}
	if b.L4TMajor < jetson.MinL4TMajor {
		add(ReasonHuman, "this Jetson runs %s (Jetson Linux R%d): flash JetPack 7.2 or later (Jetson Linux R%d, Ubuntu 24.04) and the agent carries on by itself", b.JetPack(), b.L4TMajor, jetson.MinL4TMajor)
		return findings, true
	}
	return findings, false
}

// jetsonVerifier is the look at a Jetson's GPU once a rental's container is
// gone. The rental's processes died with the container (Stop asks only once
// podman confirms it gone), and the host's own programs keep their share of
// the GPU throughout, so what can still be wrong is the GPU itself: a device
// node the rental was given no longer there.
func jetsonVerifier(h vmrt.Host) func([]vmrt.BoundDevice) bool {
	return func([]vmrt.BoundDevice) bool {
		return vmrt.JetsonCDIProblem(h) == ""
	}
}

// detectJetson builds a provisioner for a Jetson. Called from Detect on an
// arm64 Linux machine whose device tree names an NVIDIA Tegra SoC.
func detectJetson(h vmrt.Host, goos, arch, dataDir, version string, spec vmrt.Spec, rep HostReport, b jetson.Board) *Provisioner {
	// The GPU sits on no PCI bus: the rental's records name it by its SoC,
	// and it reaches the rental through the host's own driver, shared, as
	// WSL's does (SharedGPU). It has no memory of its own.
	spec.GPUs = []string{b.GPUID()}
	spec.SharedGPU = true
	spec.Unified = true

	findings, done := jetsonReasons(h, b)
	var gids []int
	if !done {
		findings = containerReasons(h, spec, version, findings, true)
		var problem string
		if gids, problem = vmrt.JetsonGPUGroups(h); problem != "" {
			findings = append(findings, Finding{Kind: ReasonHuman, Text: problem})
		}
	}
	var reasons []string
	for _, f := range findings {
		reasons = append(reasons, f.Text)
	}

	fence := netguard.New(h, netguard.Bridge, vmrt.GuestSubnet, netguard.HostNetworks)
	crt := vmrt.NewContainer(h, spec, fence, vmrt.ContainerImageRef, vmrt.JetsonCDIRefs(), jetsonVerifier(h))
	crt.SetJetson(gids)

	p := New(crt, VendorContainerNV, spec.GPUs, true)
	p.host = h
	p.dataDir = dataDir
	p.version = version
	p.findings = findings
	p.now = time.Now
	p.redetect = func() *Provisioner { return Detect(h, goos, arch, dataDir, version) }
	p.midRental = crt.Present()
	// The GPU is shared, never held back from the host: what keeps a rental
	// from starting is only memory the host is using, which its GPU shares.
	p.readHostUse = func() vmrt.HostUse {
		var u vmrt.HostUse
		if need, free := spec.GuestMemoryMB(), vmrt.MemAvailableMB(h); need > 0 && free >= 0 && free < need {
			u.MemoryShortMB = need - free
		}
		return u
	}

	count := 0
	if b.Orin() {
		count = 1
	}
	guest := &control.Guest{VCPUs: spec.GuestCPUs(), MemoryGB: spec.GuestMemoryMB() / 1024, DiskGB: spec.DiskGB, CPU: spec.GuestCPUName}
	cap := control.Capability{
		Ready:         len(reasons) == 0,
		Kind:          KindContainerJetson,
		GPUCount:      &count,
		Guest:         guest,
		Reasons:       reasons,
		Notes:         machineNotes(h, spec),
		AgentVersion:  version,
		UnifiedMemory: true,
		VMUser:        "renter",
		Excluded:      rep.Excluded,
		Identity:      rep.Identity,
		NetLimits:     netLimitsCapability(h, spec),
	}
	if b.Orin() {
		cap.GPUs = append(cap.GPUs, control.GPU{Model: b.Name(), Unified: true, Driver: "nvidia"})
	}
	if t, err := vmrt.LoadContainerTest(h, dataDir); err == nil && t != nil {
		cap.SelfTest = &control.SelfTestSummary{Passed: t.Passed, GPUVerified: t.GPUVerified, At: t.At, AgentVersion: t.AgentVersion}
	}
	p.capability = cap
	return p
}

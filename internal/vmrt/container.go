package vmrt

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/serverroom/gpu-marketplace/internal/netguard"
)

// ContainerRuntime runs a rental as a hardened rootful-podman container instead
// of a QEMU/VFIO microVM. It is the fallback for a machine whose GPU cannot be
// passed through to a guest at all -- a DGX Spark's GB10, until the signed
// nvgrace-gpu-vfio-pci carries its device id (see CONTAINER-DESIGN.md).
//
// It keeps the microVM's safety contract so nothing downstream changes: the
// netguard fence is applied first and removed last, the renter's writable space
// is the same dm-crypt volume whose key dies with the mapping (the wipe), the
// tenant sits on the same bridge at the same GuestIP with an sshd on :22 (so the
// renter's SSH forward is unchanged), and teardown fails closed -- a rental
// whose wipe or GPU turnover does not verify is quarantined dirty.
//
// The GPU is NOT taken from the host: it stays on the nvidia driver and is
// shared into the container read-only over CDI. Before the rental the host
// desktop is closed and the host's own NVIDIA services stopped so the renter
// has the GPU to themselves; both come back at teardown. "Clean" therefore
// means no renter compute process is left on the GPU and its memory is clear,
// not a driver rebind (the GPU never left the host).
type ContainerRuntime struct {
	h     Host
	spec  Spec
	fence Fence
	// image is the base OCI image a rental runs (the container analog of the
	// golden disk); prepared by 'gpu-agent runtime prepare'.
	image string
	// cdiDevices are the CDI device refs for the GPUs a rental gets
	// (e.g. "nvidia.com/gpu=GPU-<uuid>").
	cdiDevices []string
	// verifyGPU checks, after the container is gone, that nothing of the rental
	// is left on the GPUs. The provisioner supplies it (gpuVerifier), given the
	// rented GPUs as BoundDevice{Driver:"nvidia"} -- the GPU never left nvidia.
	verifyGPU func(returned []BoundDevice) bool
	// explainGPU: Runtime's, for the container.
	explainGPU func() string
	// extraProbes are more addresses the test boot must find blocked: on
	// Windows, the Windows machine's own LAN address and gateway, which the
	// Linux inside WSL does not see as its networks.
	extraProbes []string
	// gpuGroups are the host groups a Jetson's GPU nodes belong to: each is
	// mapped onto the same id in the rental's user namespace and the renter
	// joins it (container_jetson.go). Empty on every other machine.
	gpuGroups []int
	// jetson: the GPU is a Jetson's. The test boot's probe runs as the renter,
	// whose groups open the GPU, and proves it with CUDA itself: nvidia-smi
	// on a Jetson does not describe its GPU.
	jetson bool
	// release lets the machine go once the rental is gone (holder).
	release func()
	// guardFor and guardCgroup are the container last looked at and its cgroup
	// (containerCgroup), shared by GuardMemory and Usage under cgMu.
	cgMu                  sync.Mutex
	guardFor, guardCgroup string
	// usageCPU is the last CPU reading of the rental, for Usage's rate.
	usageCPU cpuSample
}

// letGo releases the machine a rental held (holder).
func (rt *ContainerRuntime) letGo() {
	if rt.release != nil {
		rt.release()
		rt.release = nil
	}
}

// holder is a Host that must be held up while a rental runs on it: a WSL
// distribution, which WSL stops once nothing is attached to it.
type holder interface{ Hold() (release func()) }

// AddProbes adds addresses (host:port) the container test boot must find
// blocked, beyond the ones this Linux's own routes name.
func (rt *ContainerRuntime) AddProbes(probes ...string) {
	rt.extraProbes = append(rt.extraProbes, probes...)
}

// SetJetson makes this the runtime of a Jetson, whose GPU nodes belong to the
// host groups gids (container_jetson.go).
func (rt *ContainerRuntime) SetJetson(gids []int) {
	rt.gpuGroups = append([]int(nil), gids...)
	rt.jetson = true
}

// NewContainer builds a container runtime.
// SetGPUExplainer: Runtime's, for the container.
func (rt *ContainerRuntime) SetGPUExplainer(f func() string) { rt.explainGPU = f }

func NewContainer(h Host, spec Spec, fence Fence, image string, cdiDevices []string, verifyGPU func([]BoundDevice) bool) *ContainerRuntime {
	return &ContainerRuntime{h: h, spec: spec, fence: fence, image: image, cdiDevices: cdiDevices, verifyGPU: verifyGPU}
}

// Spec is what this runtime gives a rental.
func (rt *ContainerRuntime) Spec() Spec { return rt.spec }

// containerName is the podman container for a rental id. It doubles as the
// state marker that a container rental is present.
func containerName(id string) string { return "gpu-rental-" + id }

// Start brings a container rental up in the fence-first order: fence, the
// bridge, the encrypted volume, the hardened container (no network yet), the
// veth that puts it on the bridge at GuestIP, then wait for its sshd. Each step
// is recorded before the next so a crash tears down exactly what exists.
func (rt *ContainerRuntime) Start(o StartOptions) (err error) {
	if st, lerr := LoadState(rt.h, rt.spec.DataDir); lerr != nil || st != nil {
		if lerr != nil {
			return fmt.Errorf("read rental state: %w", lerr)
		}
		return fmt.Errorf("%w (%s)", ErrRentalPresent, st.RentalID)
	}
	if o.Pair != nil {
		return errors.New("a linked-pair rental cannot run in container mode")
	}
	if hh, ok := rt.h.(holder); ok && rt.release == nil {
		rt.release = hh.Hold()
	}
	name := containerName(o.ID)
	r := NewRental(rt.spec.Storage(), o.ID)
	st := &State{RentalID: o.ID, Rental: r, StartedAt: time.Now().Unix(), Mode: ModeContainer, ContainerID: name}
	save := func() error { return SaveState(rt.h, rt.spec.DataDir, st) }
	if err = save(); err != nil {
		return fmt.Errorf("record rental: %w", err)
	}
	defer func() {
		if err != nil {
			rt.Stop()
		}
	}()

	if err = rt.h.MkdirAll(r.Dir, 0700); err != nil {
		return fmt.Errorf("rental directory: %w", err)
	}

	// Fence first: nothing the tenant runs is ever unfenced.
	if err = rt.fence.Apply(); err != nil {
		return fmt.Errorf("isolate network: %w", err)
	}
	st.Fenced = true
	if err = save(); err != nil {
		return err
	}

	// The bridge (no tap: a container attaches over a veth, wired in once it has
	// a network namespace). Reuses the same bridge, forwarding and accepts the
	// microVM uses, so the fence covers it identically.
	st.Net, err = setupBridge(rt.h)
	if serr := save(); err == nil {
		err = serr
	}
	if err != nil {
		return fmt.Errorf("rental network: %w", err)
	}

	// The renter's writable space: the same dm-crypt volume as a microVM disk,
	// formatted with a filesystem and mounted, rather than a golden image.
	st.Disk, st.VolumeMount, err = createEncryptedVolume(rt.h, rt.spec, r.Dir, o.ID)
	if serr := save(); err == nil {
		err = serr
	}
	if err != nil {
		return err
	}

	// The machine as it is before the rental, for the teardown to compare
	// (measure.go).
	if measured(o) {
		var gpus []string
		if !o.NoGPU {
			gpus = rt.spec.GPUs
		}
		st.Measure = beginMeasure(rt.h, rt.spec.Storage(), gpus, st.Disk)
		if err = save(); err != nil {
			return err
		}
	}

	// The GPU is shared, not taken; give the renter a clean one: close a DGX
	// Spark's desktop and stop the host's NVIDIA services, both restored on
	// teardown. A desktop on any other machine is a reason not to host and was
	// refused in preflight.
	if err = rt.freeGPU(st, save); err != nil {
		return err
	}

	pubkey, perr := NormalizePubkey(o.Pubkey)
	if perr != nil {
		return fmt.Errorf("renter key: %w", perr)
	}
	akFile := r.Dir + "/authorized_keys"
	if err = rt.h.WriteFile(akFile, []byte(pubkey+"\n"), 0644); err != nil {
		return fmt.Errorf("write renter key: %w", err)
	}
	// Public resolvers: the container starts with --network=none (its veth is
	// wired in after), and the host's own resolver (systemd-resolved, a WSL or
	// VM NAT gateway) sits in a range the fence blocks. A resolv.conf of public
	// servers, bind-mounted read-only, is the tenant's DNS. (--dns cannot be
	// used here: podman rejects it together with --network=none.)
	resolv := r.Dir + "/resolv.conf"
	if err = rt.h.WriteFile(resolv, []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0644); err != nil {
		return fmt.Errorf("write resolv.conf: %w", err)
	}
	// The seccomp profile: podman's default without new user namespaces
	// (seccomp.go). A rental never runs without it.
	profile, perr := RentalSeccompProfile(rt.h)
	if perr != nil {
		return fmt.Errorf("seccomp profile: %w", perr)
	}
	seccomp := r.Dir + "/seccomp.json"
	if err = rt.h.WriteFile(seccomp, profile, 0644); err != nil {
		return fmt.Errorf("write seccomp profile: %w", err)
	}
	// The GPU's CDI spec, written again now: a GB10's DRM card number can change
	// from one boot to the next, and a spec naming yesterday's card either fails
	// the start or hands the renter the firmware framebuffer's node.
	// (A host whose spec came from elsewhere, without the toolkit's nvidia-ctk,
	// keeps the spec it has.)
	if _, lerr := rt.h.LookPath("nvidia-ctk"); lerr == nil && !o.NoGPU && len(rt.cdiDevices) > 0 {
		if err = RefreshContainerCDI(rt.h, nil); err != nil {
			return err
		}
	}

	if err = rt.h.Run("podman", rt.runArgs(name, akFile, st.VolumeMount, resolv, seccomp, o)...); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	st.ContainerID = name
	if err = save(); err != nil {
		return err
	}

	// Put the container on the bridge at GuestIP over a veth into its netns.
	st.Net.VethHost, err = rt.attachVeth(name)
	if serr := save(); err == nil {
		err = serr
	}
	if err != nil {
		return fmt.Errorf("attach container network: %w", err)
	}
	if o.NetLimit != nil && !o.NetLimit.Empty() {
		st.NetLimit, err = startNetLimit(rt.h, st.Net.VethHost, *o.NetLimit, time.Now())
		if serr := save(); err == nil {
			err = serr
		}
		if err != nil {
			return err
		}
	}

	if o.NoWait {
		return nil
	}
	if err = rt.waitGuest(name); err != nil {
		return err
	}
	// Its SSH host keys, read before the renter's way in is opened
	// (hostkeys.go).
	recordHostKeys(st, save, func() ([]string, error) { return rt.readHostKeys(name) })
	// The renter has the machine from here: its teardown leaves a record.
	if st.Measure != nil {
		st.Measure.Delivered = true
		_ = save()
	}
	return nil
}

// runArgs is the hardened `podman run` command line. What is absent matters as
// much as what is there: no host network, no dangerous capabilities, no
// privilege, and of the host's files only the three this rental's own
// directory holds (the renter's key, its resolv.conf, its encrypted volume).
// userns=auto remaps container-root off host-root; the GPU is shared read-only
// over CDI, never --privileged and never all GPUs.
func (rt *ContainerRuntime) runArgs(name, akFile, volume, resolv, seccomp string, o StartOptions) []string {
	args := []string{
		"run", "--detach", "--name", name,
		// size=65536 maps the full 0..65535 id range into the user namespace.
		// The default (1024) leaves sshd's privsep group (gid 65534, "nogroup")
		// unmapped, so its pre-auth setgroups() fails with EINVAL and the
		// connection resets. container-root is still an unprivileged host uid.
		//
		// On a Jetson each host group its GPU nodes belong to is mapped onto the
		// same id inside, and the entrypoint puts the renter in it: the nodes
		// are a group's, not open to all (container_jetson.go). No other host
		// id is ever mapped, and never the host's root user or group.
		"--userns=auto:size=65536" + gidMappings(rt.gpuGroups),
		"--security-opt=no-new-privileges",
		// No new user namespaces inside the rental (seccomp.go).
		"--security-opt=seccomp=" + seccomp,
		// Drop every capability, then add back only the minimal set sshd needs to
		// run and set up the renter's account: bind its port, generate keys, own
		// the renter's home, drop privilege to the renter, and privsep-chroot.
		// These are namespaced by --userns=auto (they apply inside the container's
		// user namespace, not to host resources), and the dangerous ones
		// (SYS_ADMIN, NET_ADMIN, SYS_PTRACE, ...) stay dropped. The rootfs is
		// writable (the NVIDIA CDI hook injects the driver by writing the
		// container's ldcache/symlinks, which a read-only rootfs breaks) and is
		// removed with the container; the renter, who is not root, has no
		// writable place on it: their data lives on the encrypted /home/renter,
		// and /tmp, /var/tmp and /dev/shm are memory (below).
		"--cap-drop=ALL",
		"--cap-add=CHOWN", "--cap-add=DAC_OVERRIDE", "--cap-add=FOWNER",
		"--cap-add=SETUID", "--cap-add=SETGID", "--cap-add=KILL",
		"--cap-add=NET_BIND_SERVICE", "--cap-add=SYS_CHROOT",
		"--network=none",
		"--pids-limit", "4096",
		"--stop-timeout", "30",
		// The renter's key, read-only; the image's entrypoint installs it for
		// user 'renter' and starts sshd.
		"--mount", "type=bind,src=" + akFile + ",dst=/run/renter/authorized_keys,ro",
		// Public DNS, read-only: the container starts with --network=none, and
		// the host's own resolver sits in a fenced range, so the tenant gets a
		// resolv.conf of public servers instead of the host's.
		"--mount", "type=bind,src=" + resolv + ",dst=/etc/resolv.conf,ro",
		// The encrypted writable space as the renter's home. idmap remaps the
		// host-root-owned volume into the container's user namespace, so the
		// container can create and own the renter's files on it (without idmap
		// the volume appears owned by an unmapped uid and is unwritable).
		"--mount", "type=bind,src=" + volume + ",dst=/home/renter,idmap",
	}
	if len(rt.gpuGroups) > 0 {
		args = append(args, "--env", "GPUAGENT_GPU_GIDS="+gidList(rt.gpuGroups))
	}
	if mb := rt.spec.GuestMemoryMB(); mb > 0 {
		// The same figure for memory and memory+swap: none of the renter's pages
		// is ever written to the host's swap, which is neither encrypted nor
		// wiped with the rental's key.
		args = append(args, "--memory", fmt.Sprintf("%dm", mb), "--memory-swap", fmt.Sprintf("%dm", mb))
		// Memory-backed scratch space, counted in the same limit: /dev/shm (64 MB
		// by default, which PyTorch's data loaders outgrow) and /tmp and /var/tmp,
		// so nothing the renter writes outside their home lands unencrypted on
		// the host's disk.
		args = append(args, "--shm-size", fmt.Sprintf("%dm", scratchMB(mb, 2)),
			"--tmpfs", fmt.Sprintf("/tmp:rw,nosuid,nodev,size=%dm", scratchMB(mb, 4)),
			"--tmpfs", fmt.Sprintf("/var/tmp:rw,nosuid,nodev,size=%dm", scratchMB(mb, 4)))
	}
	if n := rt.spec.GuestCPUs(); n > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%d", n))
	}
	// The cores the listing names (on a GB10, its Cortex-X925s): without a
	// cpuset the renter sees and runs on every core, and threads sized to
	// nproc oversubscribe the --cpus quota.
	if len(rt.spec.GuestCores) > 0 {
		args = append(args, "--cpuset-cpus", cpuList(rt.spec.GuestCores))
	} else if n := rt.spec.GuestCPUs(); rt.spec.SharedGPU && n > 0 && n < rt.spec.CPUs {
		// WSL 2: the VM has exactly the machine's CPUs, numbered from 0. The
		// renter gets the first n of them, so nproc says what was rented; the
		// rest are left to the distribution and podman beside the rental.
		cores := make([]int, n)
		for i := range cores {
			cores[i] = i
		}
		args = append(args, "--cpuset-cpus", cpuList(cores))
	}
	// The GPU(s), shared over CDI. Absent on a self-test that runs without the
	// GPU, and on a machine renting CPU only.
	if !o.NoGPU {
		for _, dev := range rt.cdiDevices {
			args = append(args, "--device", dev)
		}
	}
	args = append(args, rt.image)
	return args
}

// scratchMB is a memory-backed scratch mount's ceiling: part of the rental's
// memory, never more than 16 GiB (the NVIDIA NGC containers' /dev/shm).
func scratchMB(memoryMB, part int) int {
	mb := memoryMB / part
	if mb > 16384 {
		mb = 16384
	}
	if mb < 64 {
		mb = 64
	}
	return mb
}

// freeGPU gives the renter the GPU to themselves. Unlike the microVM, it does
// NOT take the GPU off the host driver or stop the host's NVIDIA services: the
// container shares the GPU over CDI, and CDI mounts the nvidia-persistenced
// socket, so those services must stay up. It only closes a DGX Spark's desktop
// (restored at teardown) so nothing on the host's screen competes for the GPU.
func (rt *ContainerRuntime) freeGPU(st *State, save func() error) error {
	if len(rt.spec.GPUs) == 0 || rt.spec.SharedGPU {
		return nil
	}
	// A test boot never stops a program of the host's (the microVM's rule too):
	// the container shares the GPU over CDI, so a test runs beside the host's
	// desktop. Only a real rental closes a DGX Spark's desktop.
	if IsSetupID(st.RentalID) {
		return nil
	}
	desktop, _ := ClassifyGPUHolders(rt.h, rt.spec.GPUs)
	if len(desktop) > 0 {
		if !rt.spec.DesktopOnDemand {
			return desktopInUse(desktop)
		}
		dm := ActiveDisplayManager(rt.h)
		if dm == "" {
			return desktopInUse(desktop)
		}
		st.StoppedDisplayManager = dm
		if err := save(); err != nil {
			return err
		}
		if _, err := CloseDesktop(rt.h); err != nil {
			return fmt.Errorf("close the desktop for the rental: %w", err)
		}
	}
	return nil
}

// attachVeth wires a veth pair from the netguard bridge into the container's
// network namespace and gives its end GuestIP with the host as its gateway --
// the same address a microVM guest gets, so the renter's forward is unchanged.
// Returns the host-side veth name for teardown.
func (rt *ContainerRuntime) attachVeth(name string) (string, error) {
	pidOut, err := rt.h.Output("podman", "inspect", "--format", "{{.State.Pid}}", name)
	if err != nil {
		return "", fmt.Errorf("read container pid: %w", err)
	}
	pid := strings.TrimSpace(pidOut)
	if pid == "" || pid == "0" {
		return "", fmt.Errorf("container has no pid (not running)")
	}
	hostVeth, ctrVeth := "grveth0h", "grveth0c"
	_ = rt.h.Run("ip", "link", "del", hostVeth)
	steps := [][]string{
		{"link", "add", hostVeth, "type", "veth", "peer", "name", ctrVeth},
		{"link", "set", hostVeth, "master", netguard.Bridge},
		{"link", "set", hostVeth, "up"},
		{"link", "set", ctrVeth, "netns", pid},
	}
	for _, s := range steps {
		if err := rt.h.Run("ip", s...); err != nil {
			_ = rt.h.Run("ip", "link", "del", hostVeth)
			return "", fmt.Errorf("wire veth: %w", err)
		}
	}
	// Inside the container's netns: name it, address it, route out via the host.
	nsSteps := [][]string{
		{"link", "set", ctrVeth, "name", "eth0"},
		{"addr", "add", fmt.Sprintf("%s/%d", GuestIP, PrefixLen), "dev", "eth0"},
		{"link", "set", "eth0", "up"},
		{"link", "set", "lo", "up"},
		{"route", "add", "default", "via", HostIP},
	}
	for _, s := range nsSteps {
		if err := rt.h.Run("nsenter", append([]string{"-t", pid, "-n", "ip"}, s...)...); err != nil {
			_ = rt.h.Run("ip", "link", "del", hostVeth)
			return "", fmt.Errorf("configure container network: %w", err)
		}
	}
	return hostVeth, nil
}

// probeScript is the self-test probe the host runs inside a live rental
// container with `podman exec`. It prints the same GPUAGENT-SELFTEST markers the
// microVM prints to serial: the GPU nvidia-smi sees over CDI, whether the
// internet is reachable, and that each fenced target is BLOCKED (a silent drop;
// `timeout` exits 124 when nothing answered, a refused/answered connection is
// REACHED). Running it after the container's network is up, over exec, avoids
// racing sshd for the container's stdout.
//
// cuda adds a CUDA probe (a Jetson's): it asks the driver itself, through
// libcuda, for the devices it can use, so the GPU is proven by what a
// renter's program would do with it. It prints CUDA rows, or CUDAFAIL.
func probeScript(probes []string, cuda bool) string {
	cudaProbe := ""
	if cuda {
		cudaProbe = cudaProbeScript
	}
	return `MARK=GPUAGENT-SELFTEST
say() { echo "$MARK $*"; }
say BEGIN
if command -v nvidia-smi >/dev/null 2>&1; then
  if out=$(nvidia-smi --query-gpu=pci.bus_id,name,memory.total --format=csv,noheader,nounits 2>&1); then
    while IFS= read -r line; do say "NVSMI $line"; done <<< "$out"
  else
    say "NVSMIFAIL $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-300)"
  fi
fi
` + cudaProbe + `# curl's connect timeout is in-process (non-blocking connect + poll), so it is
# reliably bounded -- unlike bash /dev/tcp + timeout, whose signal delivery is
# not dependable under 'podman exec'. curl exit 28 is a connect timeout: the
# fence dropped the packet, so the target is BLOCKED. Anything else (a reply, a
# refusal) means the packet got through, so it is REACHED.
if curl -s -o /dev/null --connect-timeout 8 -m 12 http://1.1.1.1 2>/dev/null; then say 'INTERNET ok'; else say 'INTERNET fail'; fi
for t in ` + strings.Join(probes, " ") + `; do
  curl -s -o /dev/null --connect-timeout 6 -m 8 "http://$t" 2>/dev/null
  ec=$?
  if [ "$ec" = 28 ]; then say "BLOCKED $t"; else say "REACHED $t ec=$ec"; fi
done
say END
`
}

func (rt *ContainerRuntime) running(name string) bool {
	out, err := rt.h.Output("podman", "inspect", "--format", "{{.State.Running}}", name)
	return err == nil && strings.TrimSpace(out) == "true"
}

// Alive reports whether the rental's container is running.
func (rt *ContainerRuntime) Alive() bool {
	st, err := LoadState(rt.h, rt.spec.DataDir)
	return err == nil && st != nil && st.ContainerID != "" && rt.running(st.ContainerID)
}

// Present reports whether rental state (a running rental, or a dirty leftover)
// is on the machine.
func (rt *ContainerRuntime) Present() bool {
	st, err := LoadState(rt.h, rt.spec.DataDir)
	return err != nil || st != nil
}

// Dirty reports whether the last teardown did not verify.
func (rt *ContainerRuntime) Dirty() bool {
	st, err := LoadState(rt.h, rt.spec.DataDir)
	return err != nil || (st != nil && st.Dirty)
}

func (rt *ContainerRuntime) waitGuest(name string) error {
	addr := net.JoinHostPort(GuestIP, "22")
	for waited := time.Duration(0); waited < BootTimeout; waited += pollInterval {
		if !rt.running(name) {
			return fmt.Errorf("the container exited while starting: %s", rt.exitReason(name))
		}
		if rt.h.DialTCP(addr, 3*time.Second) == nil {
			return nil
		}
		rt.h.Sleep(pollInterval)
	}
	return fmt.Errorf("the container did not open SSH within %v", BootTimeout)
}

func (rt *ContainerRuntime) exitReason(name string) string {
	out, err := rt.h.Output("podman", "logs", "--tail", "15", name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// Stop tears down the container rental and verifies it: the container gone, the
// veth removed, the encrypted volume unmounted and its mapping/loop/file gone,
// the desktop and NVIDIA services back, the GPU clear of the rental, the
// network and fence removed. A teardown that does not verify is left dirty.
func (rt *ContainerRuntime) Stop() StopResult {
	defer rt.letGo()
	st, err := LoadState(rt.h, rt.spec.DataDir)
	if err != nil {
		return StopResult{Detail: []string{"read rental state: " + err.Error()}}
	}
	if st == nil {
		return StopResult{Wiped: true, GPUClean: true}
	}
	var res StopResult

	gone := rt.killContainer(st.ContainerID)
	if !gone {
		res.Detail = append(res.Detail, "the container would not stop")
	}
	if st.Net.VethHost != "" {
		_ = rt.h.Run("ip", "link", "del", st.Net.VethHost)
	}
	if st.VolumeMount != "" {
		_ = rt.h.Run("umount", st.VolumeMount)
	} else if vol := volumeDir(st.Rental.Dir); st.Rental.Dir != "" && rt.h.Exists(vol) {
		// Mounted, perhaps, by an agent that was stopped before it recorded it.
		_ = rt.h.Run("umount", vol)
	}

	// What the rental wrote, read while its volume's mapping still exists
	// (measure.go).
	var written *int64
	if st.Measure != nil && st.Measure.Delivered && gone {
		written = rentalWritten(rt.h, st)
	}

	wiped, detail := DestroyDisk(rt.h, rt.spec, knownDisk(rt.h, st.Disk, st.Rental.Dir, st.RentalID))
	res.Wiped = wiped && gone
	res.Detail = append(res.Detail, detail...)

	// Bring the host's GPU services and desktop back.
	for _, unit := range st.ServicesToRestart() {
		_ = rt.h.Run("systemctl", "start", unit)
	}
	if st.StoppedDisplayManager != "" {
		_ = rt.h.Run("systemctl", "start", st.StoppedDisplayManager)
	}

	// The GPU never left nvidia; "clean" is that nothing of the rental is left
	// on it. The verifier is told the rented GPUs as if they came back on nvidia.
	res.GPUClean = gone
	if len(rt.spec.GPUs) > 0 && gone && rt.verifyGPU != nil {
		returned := make([]BoundDevice, 0, len(rt.spec.GPUs))
		for _, bdf := range rt.spec.GPUs {
			returned = append(returned, BoundDevice{BDF: bdf, Driver: "nvidia"})
		}
		if !rt.verifyGPU(returned) {
			res.GPUClean = false
			res.Detail = append(res.Detail, gpuNotClean("the GPU did not verify clear after the rental", rt.explainGPU))
		}
	}

	TeardownNetwork(rt.h, st.Net)
	if st.Fenced {
		if err := rt.fence.Remove(); err != nil {
			res.Detail = append(res.Detail, "remove firewall table: "+err.Error())
		}
	}
	_ = rt.h.RemoveAll(st.Rental.Dir)

	// The machine as the rental left it, beside the reading from before it.
	var gpus []string
	if gone {
		gpus = rt.spec.GPUs
	}
	finishMeasure(rt.h, rt.spec.DataDir, rt.spec.Storage(), "container", st, gpus, written, nil, nil)

	if res.Clean() {
		_ = ClearState(rt.h, rt.spec.DataDir)
	} else {
		st.Dirty = true
		st.DirtyDetail = res.Detail
		_ = SaveState(rt.h, rt.spec.DataDir, st)
	}
	return res
}

// killContainer stops the container (SIGTERM, then SIGKILL after the grace) and
// removes it, then confirms it is gone.
func (rt *ContainerRuntime) killContainer(name string) bool {
	if name == "" {
		return true
	}
	_ = rt.h.Run("podman", "stop", "--time", "30", name)
	for waited := time.Duration(0); waited < StopGrace; waited += stopPoll {
		if !rt.running(name) {
			break
		}
		rt.h.Sleep(stopPoll)
	}
	if rt.running(name) {
		_ = rt.h.Run("podman", "kill", "--signal", "SIGKILL", name)
	}
	_ = rt.h.Run("podman", "rm", "--force", name)
	out, err := rt.h.Output("podman", "inspect", "--format", "{{.Id}}", name)
	// `inspect` errors when the container no longer exists: that is success.
	return err != nil || strings.TrimSpace(out) == ""
}

// cudaProbeScript asks libcuda (the host's, given over CDI) for the devices it
// can use, as the renter: cuInit, the device count, each one's name and
// memory. A row reads "CUDA <index>, <name>, <MiB>"; a failure "CUDAFAIL <why>".
const cudaProbeScript = `if command -v python3 >/dev/null 2>&1; then
  python3 - <<'PY' 2>&1 | while IFS= read -r line; do say "$line"; done
import ctypes
try:
    cuda = ctypes.CDLL("libcuda.so.1")
except OSError as e:
    print("CUDAFAIL libcuda.so.1 could not be loaded: %s" % str(e)[:200])
    raise SystemExit
r = cuda.cuInit(0)
if r != 0:
    print("CUDAFAIL cuInit returned %d" % r)
    raise SystemExit
n = ctypes.c_int(0)
r = cuda.cuDeviceGetCount(ctypes.byref(n))
if r != 0 or n.value == 0:
    print("CUDAFAIL cuDeviceGetCount returned %d with %d devices" % (r, n.value))
    raise SystemExit
for i in range(n.value):
    dev = ctypes.c_int(0)
    name = ctypes.create_string_buffer(256)
    mem = ctypes.c_size_t(0)
    if cuda.cuDeviceGet(ctypes.byref(dev), i) != 0 or cuda.cuDeviceGetName(name, 256, dev) != 0:
        print("CUDAFAIL device %d could not be read" % i)
        continue
    cuda.cuDeviceTotalMem_v2(ctypes.byref(mem), dev)
    label = name.value.decode("ascii", "replace").replace(",", " ")
    print("CUDA %d, %s, %d" % (i, label, mem.value // (1024 * 1024)))
PY
else
  say "CUDAFAIL python3 is missing from the rental image"
fi
`

package vmrt

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/serverroom/gpu-marketplace/internal/jetson"
)

// A Jetson Orin rents as a container whose GPU comes over CDI, like a DGX
// Spark's, with three differences this file holds:
//
//   - The CDI spec is the NVIDIA Container Toolkit's csv mode: it is built
//     from Jetson Linux's own lists of the GPU's device nodes and libraries
//     (/etc/nvidia-container-runtime/host-files-for-container.d), not from
//     NVML, which a Jetson's GPU does not answer. Mode detection has picked
//     NVML on a Jetson before, so the mode is always named.
//   - Its single device is "nvidia.com/gpu=all", and the nodes it names are
//     platform devices (/dev/nvmap, /dev/nvhost-*, /dev/nvgpu/...), not PCI.
//   - Those nodes are a group's (video, render), not open to all as a
//     discrete NVIDIA GPU's /dev/nvidia* are. A rental's root is an
//     unprivileged id on the host (--userns=auto), so the container maps
//     each such group onto the same group id inside it and the renter joins
//     it (JetsonGPUGroups, the entrypoint's GPUAGENT_GPU_GIDS).

// IsTegra reports whether this machine is an NVIDIA Jetson.
func IsTegra(h Host) bool { return jetson.Is(h) }

// cdiDevice is one device of a CDI spec, by name, with its nodes.
type cdiDevice struct {
	Name           string   `json:"name"`
	ContainerEdits cdiEdits `json:"containerEdits"`
}

// cdiNodes are every device node a CDI spec hands a container: its own and
// each device's.
func cdiNodes(h Host) (nodes []string, devices []string, err error) {
	data, err := h.ReadFile(containerCDIPath)
	if err != nil {
		return nil, nil, err
	}
	var spec struct {
		ContainerEdits cdiEdits    `json:"containerEdits"`
		Devices        []cdiDevice `json:"devices"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	add := func(e cdiEdits) {
		for _, n := range e.DeviceNodes {
			p := n.HostPath
			if p == "" {
				p = n.Path
			}
			if p != "" && !seen[p] {
				seen[p] = true
				nodes = append(nodes, p)
			}
		}
	}
	add(spec.ContainerEdits)
	for _, d := range spec.Devices {
		devices = append(devices, d.Name)
		add(d.ContainerEdits)
	}
	return nodes, devices, nil
}

// JetsonCDIRefs are the CDI references a Jetson's rental gets: the csv-mode
// spec's one device.
func JetsonCDIRefs() []string { return []string{"nvidia.com/gpu=all"} }

// JetsonCDIProblem is what is wrong with a Jetson's CDI spec, or "": it must
// carry the device "all", and every device node it names must exist (a node
// the module does not have on this boot would fail the rental's start).
func JetsonCDIProblem(h Host) string {
	nodes, devices, err := cdiNodes(h)
	if err != nil {
		return "the GPU's CDI spec (" + containerCDIPath + ") is missing or unreadable; run 'sudo gpu-agent runtime prepare'"
	}
	all := false
	for _, d := range devices {
		all = all || d == "all"
	}
	if !all {
		return "the GPU's CDI spec (" + containerCDIPath + ") has no device \"all\", so the GPU cannot be given to a rental; run 'sudo gpu-agent runtime prepare'"
	}
	if len(nodes) == 0 {
		return "the GPU's CDI spec (" + containerCDIPath + ") names no device node of the GPU: Jetson Linux's device list (/etc/nvidia-container-runtime/host-files-for-container.d/devices.csv) is missing; reinstall nvidia-container-toolkit"
	}
	for _, n := range nodes {
		if !h.Exists(n) {
			return fmt.Sprintf("the GPU's CDI spec names %s, which does not exist on this boot, so a rental would not start; run 'sudo gpu-agent runtime prepare'", n)
		}
	}
	return ""
}

// JetsonGPUGroups are the host groups the rental must be in to open the GPU's
// device nodes: the group of each node that is not open to everyone. A node
// only root can open, or one whose group is root's, is a problem: the rental
// is never given the host's root group.
func JetsonGPUGroups(h Host) (gids []int, problem string) {
	nodes, _, err := cdiNodes(h)
	if err != nil || len(nodes) == 0 {
		return nil, ""
	}
	out, err := h.Output("stat", append([]string{"-L", "-c", "%a %g %n"}, nodes...)...)
	if err != nil {
		return nil, "the GPU's device nodes could not be read (" + err.Error() + ")"
	}
	seen := map[int]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		mode, merr := strconv.ParseUint(f[0], 8, 32)
		gid, gerr := strconv.Atoi(f[1])
		if merr != nil || gerr != nil {
			continue
		}
		switch {
		case mode&0o006 == 0o006:
			// Open to everyone, as a discrete GPU's /dev/nvidia* are.
		case mode&0o060 == 0o060 && gid != 0:
			if !seen[gid] {
				seen[gid] = true
				gids = append(gids, gid)
			}
		default:
			return nil, fmt.Sprintf("%s can be opened only by root (mode %s, group %d), so a rental could not use the GPU", f[2], f[0], gid)
		}
	}
	sort.Ints(gids)
	return gids, ""
}

// PodmanVersion is podman's version, (4, 9) for 4.9.3; (0, 0) when unknown.
func PodmanVersion(h Host) (major, minor int) {
	out, err := h.Output("podman", "version", "--format", "{{.Client.Version}}")
	if err != nil {
		return 0, 0
	}
	parts := strings.SplitN(strings.TrimSpace(out), ".", 3)
	if len(parts) < 2 {
		return 0, 0
	}
	major, _ = strconv.Atoi(parts[0])
	minor, _ = strconv.Atoi(parts[1])
	return major, minor
}

// PodmanTakesCDI reports whether podman can take a device over CDI: 4.1 or
// later.
func PodmanTakesCDI(h Host) bool {
	major, minor := PodmanVersion(h)
	return major > 4 || (major == 4 && minor >= 1)
}

// gidMappings are the --userns=auto options that put each host group onto the
// same group id inside the rental.
func gidMappings(gids []int) string {
	var b strings.Builder
	for _, g := range gids {
		fmt.Fprintf(&b, ",gidmapping=%d:%d:1", g, g)
	}
	return b.String()
}

// gidList is the groups for the entrypoint, space separated.
func gidList(gids []int) string {
	parts := make([]string, len(gids))
	for i, g := range gids {
		parts[i] = strconv.Itoa(g)
	}
	return strings.Join(parts, " ")
}

// Package jetson reads what an NVIDIA Jetson says about itself: its device
// tree names the SoC and the module, /etc/nv_tegra_release the Jetson Linux
// (L4T) release, /proc/meminfo the memory its CPU and GPU share.
//
// A Jetson's GPU is part of its SoC and sits on no PCI bus, so the agent's PCI
// scan never sees it, and no microVM can be handed it. A Jetson Orin is
// rented as a hardened container instead, the GPU shared in over CDI from the
// host's own driver (the NVIDIA Container Toolkit's csv mode), the way a DGX
// Spark is (README, "NVIDIA Jetson Orin").
package jetson

import (
	"regexp"
	"strconv"
	"strings"
)

// FS is what Read needs of the machine: pcidev.FS and vmrt.Host both are one.
type FS interface {
	ReadFile(path string) ([]byte, error)
}

// Board is what a Jetson says it is.
type Board struct {
	// Tegra is the SoC's device-tree name: "tegra234" for Orin.
	Tegra string
	// Module is the module's part number from the device tree, "p3701-0005";
	// "" when the device tree names none this package knows the form of.
	Module string
	// Model is the device tree's own model, "NVIDIA Jetson AGX Orin Developer Kit".
	Model string
	// Family is the module family in words, "Jetson AGX Orin", "Jetson Orin NX",
	// "Jetson Orin Nano"; "Jetson Orin" for an Orin module this does not know.
	Family string
	// MemoryGB is the module's memory size as sold (64, 32, 16, 8, 4), from
	// what the kernel counts; 0 when /proc/meminfo could not be read.
	MemoryGB int
	// L4TMajor and L4TMinor are the Jetson Linux release, R39.2 -> 39, 2; both
	// 0 when /etc/nv_tegra_release is missing or unreadable.
	L4TMajor, L4TMinor int
}

// Orin reports whether the SoC is a Jetson Orin, the only Jetson this agent
// rents. A Xavier (tegra194) or a Thor (tegra264) is still a Jetson, and is
// told why it cannot host rather than taken for a machine without a GPU.
func (b Board) Orin() bool { return b.Tegra == "tegra234" }

// Name is what the machine and its GPU are called: the family and its memory,
// "NVIDIA Jetson AGX Orin 64GB"; without the memory when it is not known.
func (b Board) Name() string {
	family := b.Family
	if family == "" {
		family = "Jetson"
	}
	if b.MemoryGB > 0 {
		return "NVIDIA " + family + " " + strconv.Itoa(b.MemoryGB) + "GB"
	}
	return "NVIDIA " + family
}

// JetPack is the JetPack release a Jetson Linux release ships with, for what a
// host is told: R39 is JetPack 7, R36 JetPack 6, R35 JetPack 5. "" when unknown.
func (b Board) JetPack() string {
	switch {
	case b.L4TMajor >= 39:
		return "JetPack 7." + strconv.Itoa(b.L4TMinor)
	case b.L4TMajor == 36:
		return "JetPack 6"
	case b.L4TMajor == 35:
		return "JetPack 5"
	case b.L4TMajor > 0:
		return "Jetson Linux R" + strconv.Itoa(b.L4TMajor)
	}
	return ""
}

// MinL4TMajor is the oldest Jetson Linux release an Orin rents on: R39 (JetPack
// 7.2, the first JetPack 7 for Orin), whose Ubuntu 24.04 ships podman 4.9.
// JetPack 6 is Ubuntu 22.04, whose podman 3.4 cannot take a GPU over CDI
// (podman 4.1 is the first that can).
const MinL4TMajor = 39

// tegraPattern is a SoC entry of a device tree's root compatible list.
var tegraPattern = regexp.MustCompile(`^nvidia,(tegra[0-9]+)$`)

// modulePattern is a module entry: "nvidia,p3701-0005". A carrier board and
// its module together read "nvidia,p3737-0000+p3701-0005", and the module
// alone follows it.
var modulePattern = regexp.MustCompile(`^nvidia,(p[0-9]{4}-[0-9]{4})$`)

// families are the Orin modules by part number. p3701 is the AGX Orin module;
// p3767 is the Orin NX and Orin Nano, told apart by the SKU after the dash.
func family(module string) string {
	part, sku, _ := strings.Cut(module, "-")
	switch part {
	case "p3701":
		return "Jetson AGX Orin"
	case "p3767":
		switch sku {
		case "0000", "0001":
			return "Jetson Orin NX"
		case "0003", "0004", "0005":
			return "Jetson Orin Nano"
		}
	}
	return ""
}

// soldSizes are the memory sizes Orin modules are sold with, in GB.
var soldSizes = []int{4, 8, 16, 32, 64}

// soldSize is the size a module was sold with, from what the kernel counts:
// the firmware keeps some memory back, so a 64 GB module's MemTotal is about
// 62.8 GiB. The smallest sold size that holds what is counted.
func soldSize(memTotalKB int64) int {
	if memTotalKB <= 0 {
		return 0
	}
	gib := float64(memTotalKB) / (1024 * 1024)
	for _, s := range soldSizes {
		if gib <= float64(s) {
			return s
		}
	}
	return int(gib + 0.5)
}

// dtStrings are a device-tree property's NUL-separated strings.
func dtStrings(value []byte) []string {
	var out []string
	for _, v := range strings.Split(string(value), "\x00") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// printable keeps printable ASCII of a device-tree string, at most 80 characters.
func printable(value []byte) string {
	var b strings.Builder
	for _, r := range strings.TrimRight(string(value), "\x00") {
		if b.Len() >= 80 {
			break
		}
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// releasePattern reads "# R39 (release), REVISION: 2.2, GCID: ...".
var releasePattern = regexp.MustCompile(`R([0-9]+)[^,]*,\s*REVISION:\s*([0-9]+)`)

// ParseRelease reads /etc/nv_tegra_release's first line: R39, REVISION 2.x ->
// (39, 2). (0, 0) when it says neither.
func ParseRelease(text string) (major, minor int) {
	m := releasePattern.FindStringSubmatch(text)
	if m == nil {
		return 0, 0
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor
}

// memTotalKB is /proc/meminfo's MemTotal, in kB; 0 when it cannot be read.
func memTotalKB(fs FS) int64 {
	data, err := fs.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				kb, _ := strconv.ParseInt(f[0], 10, 64)
				return kb
			}
		}
	}
	return 0
}

// Read reports whether this machine is a Jetson, and what it is. A machine
// whose device tree names no NVIDIA Tegra SoC is none (ok false): an x86 PC,
// a DGX Spark (its GB10 has no device tree), a Rockchip board.
func Read(fs FS) (b Board, ok bool) {
	compatible, err := fs.ReadFile("/proc/device-tree/compatible")
	if err != nil {
		return Board{}, false
	}
	for _, c := range dtStrings(compatible) {
		c = strings.ToLower(c)
		if m := tegraPattern.FindStringSubmatch(c); m != nil && b.Tegra == "" {
			b.Tegra = m[1]
		}
		if m := modulePattern.FindStringSubmatch(c); m != nil && b.Module == "" {
			b.Module = m[1]
		}
	}
	if b.Tegra == "" {
		return Board{}, false
	}
	if model, err := fs.ReadFile("/proc/device-tree/model"); err == nil {
		b.Model = printable(model)
	}
	if b.Orin() {
		b.Family = family(b.Module)
		if b.Family == "" {
			b.Family = "Jetson Orin"
		}
	}
	b.MemoryGB = soldSize(memTotalKB(fs))
	if release, err := fs.ReadFile("/etc/nv_tegra_release"); err == nil {
		b.L4TMajor, b.L4TMinor = ParseRelease(string(release))
	}
	return b, true
}

// Is reports whether this machine is a Jetson of any kind.
func Is(fs FS) bool {
	_, ok := Read(fs)
	return ok
}

// GPUID is how a rental's records name a Jetson's GPU where other machines
// put a PCI address: it has none ("tegra:tegra234").
func (b Board) GPUID() string { return "tegra:" + b.Tegra }

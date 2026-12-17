package stats

import (
	"strconv"
	"strings"

	"github.com/serverroom/gpu-marketplace/internal/jetson"
	"github.com/serverroom/gpu-marketplace/internal/pcidev"
)

// A Jetson Orin's GPU is part of its SoC, on no PCI bus, and unlike an RK3588's
// Mali it IS rented: a container rental gets it over CDI (internal/jetson).
// So it is listed as the machine's GPU, not marked integrated, with the
// module's memory as its memory, which the CPU shares. nvidia-smi on a Jetson
// says little or nothing, so the figures come from the kernel: the GPU's load
// (per mille) and its thermal zone.

// jetsonLoadPaths are where Jetson Linux puts the GPU's load, by release.
var jetsonLoadPaths = []string{
	"/sys/devices/platform/bus@0/17000000.gpu/load",
	"/sys/devices/platform/17000000.gpu/load",
	"/sys/devices/gpu.0/load",
}

// jetsonGPUs is a Jetson Orin's GPU, or nil on any other machine (and on a
// Jetson that is not an Orin: nothing rents its GPU, so it is not listed).
func jetsonGPUs(fs pcidev.FS) []GPUInfo {
	b, ok := jetson.Read(fs)
	if !ok || !b.Orin() {
		return nil
	}
	g := GPUInfo{Model: b.Name(), UnifiedMemory: true, TempC: jetsonGPUTemp(fs)}
	for _, p := range jetsonLoadPaths {
		if data, err := fs.ReadFile(p); err == nil {
			if v, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && v >= 0 && v <= 1000 {
				g.UtilizationPct = float64(v) / 10
				break
			}
		}
	}
	return []GPUInfo{g}
}

// jetsonGPUTemp is the GPU's thermal zone in whole degrees, 0 when none says.
func jetsonGPUTemp(fs pcidev.FS) int {
	types, _ := fs.Glob("/sys/class/thermal/thermal_zone*/type")
	for _, t := range types {
		name, err := fs.ReadFile(t)
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(name)), "gpu-thermal") {
			continue
		}
		data, err := fs.ReadFile(strings.TrimSuffix(t, "type") + "temp")
		if err != nil {
			return 0
		}
		milli, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || milli <= 0 {
			return 0
		}
		return milli / 1000
	}
	return 0
}

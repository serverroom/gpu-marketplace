package stats

import (
	"os"
	"runtime"
	"time"

	"github.com/serverroom/gpu-marketplace/internal/pcidev"
)

// CPUInfo holds CPU details.
type CPUInfo struct {
	Model    string  `json:"model"`
	Cores    int     `json:"cores"`
	Threads  int     `json:"threads"`
	UsagePct float64 `json:"usage_pct"`
	// CoresDetail is an ARM machine's core mix, "4× Cortex-A76 + 4× Cortex-A55"
	// (omitted on x86).
	CoresDetail string `json:"cores_detail,omitempty"`
	// TempC is the hottest thermal zone (Linux), 0 when unknown.
	TempC int `json:"temp_c,omitempty"`
}

// MemoryInfo holds memory details.
type MemoryInfo struct {
	TotalGB     float64 `json:"total_gb"`
	AvailableGB float64 `json:"available_gb"`
}

// GPUInfo holds GPU details.
type GPUInfo struct {
	Model          string  `json:"model"`
	VRAMTotalGB    float64 `json:"vram_total_gb"`
	VRAMUsedGB     float64 `json:"vram_used_gb"`
	TempC          int     `json:"temp_c"`
	UtilizationPct float64 `json:"utilization_pct"`
	// UnifiedMemory: this GPU has no memory of its own and uses the machine's
	// memory pool, so VRAMTotalGB is that pool (shared with the CPU), not extra.
	UnifiedMemory bool `json:"unified_memory,omitempty"`
	// Integrated: the processor's own GPU, which rentals never take (listed so
	// the marketplace can say it is not included). Absent before v0.2.3.
	Integrated bool `json:"integrated,omitempty"`
	// Driver is the kernel driver the host runs a SoC's own GPU with ("mali" on
	// a board maker's kernel, "panthor" or "panfrost" on mainline); omitted for
	// every other GPU, when none is bound, and by agents up to v0.3.10.
	Driver string `json:"driver,omitempty"`
	// bdf is the GPU's PCI address, where the source says it.
	bdf string
}

// DiskInfo holds disk details.
type DiskInfo struct {
	TotalGB float64 `json:"total_gb"`
	FreeGB  float64 `json:"free_gb"`
}

// SystemStats is the full stats response.
type SystemStats struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	// Board is what the machine is: the device tree's model on an ARM board
	// ("Radxa ROCK 5B"), the DMI product name elsewhere; omitted when unknown.
	Board         string     `json:"board,omitempty"`
	CPU           CPUInfo    `json:"cpu"`
	Memory        MemoryInfo `json:"memory"`
	GPUs          []GPUInfo  `json:"gpus"`
	Disk          DiskInfo   `json:"disk"`
	Status        string     `json:"status"`
	UptimeSeconds int64      `json:"uptime_seconds"`
	CollectedAt   string     `json:"collected_at"`
	// Accelerators are what an ARM SoC carries beside its cores and its GPU:
	// its NPU (npu_soc.go). No rental is given one; they are listed so the
	// marketplace can name them and say they are not included. Omitted on a
	// machine that has none, and by agents up to v0.3.10.
	Accelerators []Accelerator `json:"accelerators,omitempty"`
}

// Collect gathers all system stats.
func Collect() (*SystemStats, error) {
	hostname, _ := os.Hostname()

	cpu, err := collectCPU()
	if err != nil {
		cpu = CPUInfo{Model: "unknown", Cores: runtime.NumCPU(), Threads: runtime.NumCPU()}
	}

	mem, err := collectMemory()
	if err != nil {
		mem = MemoryInfo{}
	}

	gpus := gatedGPUs(collectGPUs)
	fillUnifiedMemory(gpus, mem)
	board := ""
	var accelerators []Accelerator
	if runtime.GOOS == "linux" {
		board = linuxBoard()
		accelerators = socAccelerators(pcidev.OS{})
		cpu.TempC = hottestZone()
		if runtime.GOARCH == "arm64" {
			var models []string
			for _, g := range gpus {
				models = append(models, g.Model)
			}
			cpu.Model, cpu.CoresDetail = linuxArmCPU(models)
		}
	}

	disk, err := collectDisk()
	if err != nil {
		disk = DiskInfo{}
	}

	return &SystemStats{
		Hostname:    hostname,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Board:       board,
		CPU:         cpu,
		Memory:      mem,
		GPUs:        gpus,
		Disk:        disk,
		Status:      "free",
		CollectedAt: time.Now().UTC().Format(time.RFC3339),
		// The SoC's NPU (npu_soc.go).
		Accelerators: accelerators,
	}, nil
}

// collectGPUs tries all GPU detection methods.
func collectGPUs() []GPUInfo {
	// A Jetson Orin's GPU sits on no PCI bus and is the one a rental gets
	// (gpu_jetson.go); nvidia-smi on a Jetson does not describe it.
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		if gpus := jetsonGPUs(pcidev.OS{}); len(gpus) > 0 {
			return gpus
		}
	}
	// Try NVIDIA first. On Linux the processor's own GPU is listed too,
	// marked integrated (gpu_integrated.go).
	gpus, err := collectNVIDIA()
	if err == nil && len(gpus) > 0 {
		if runtime.GOOS == "linux" {
			return withIntegrated(gpus, pcidev.OS{})
		}
		return gpus
	}

	// Try AMD
	gpus, err = collectAMD()
	if err == nil && len(gpus) > 0 {
		if runtime.GOOS == "linux" {
			return withIntegrated(gpus, pcidev.OS{})
		}
		return gpus
	}

	// Try Apple Silicon (macOS)
	if runtime.GOOS == "darwin" {
		gpus, err = collectAppleGPU()
		if err == nil && len(gpus) > 0 {
			return gpus
		}
	}

	// Any other GPU on Linux, straight from the PCI bus
	if runtime.GOOS == "linux" {
		if gpus := gpusFromPCI(pcidev.OS{}); len(gpus) > 0 {
			return withIntegrated(gpus, pcidev.OS{})
		}
		return withIntegrated([]GPUInfo{}, pcidev.OS{})
	}

	return []GPUInfo{}
}

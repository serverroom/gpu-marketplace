package stats

import (
	"errors"
	"path"
	"sort"
	"testing"
)

type jetsonFS map[string]string

func (f jetsonFS) ReadFile(p string) ([]byte, error) {
	if v, ok := f[p]; ok {
		return []byte(v), nil
	}
	return nil, errors.New("no such file")
}

func (f jetsonFS) Readlink(p string) (string, error) { return "", errors.New("not a link") }

func (f jetsonFS) Glob(pattern string) ([]string, error) {
	var out []string
	for k := range f {
		if ok, _ := path.Match(pattern, k); ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

func TestAJetsonOrinsGPUIsListedAsTheOneARentalGets(t *testing.T) {
	fs := jetsonFS{
		"/proc/device-tree/compatible":                  "nvidia,p3737-0000+p3701-0005\x00nvidia,p3701-0005\x00nvidia,tegra234\x00",
		"/proc/meminfo":                                 "MemTotal:       65848164 kB\n",
		"/sys/devices/platform/bus@0/17000000.gpu/load": "312\n",
		"/sys/class/thermal/thermal_zone0/type":         "cpu-thermal\n",
		"/sys/class/thermal/thermal_zone0/temp":         "51000\n",
		"/sys/class/thermal/thermal_zone1/type":         "gpu-thermal\n",
		"/sys/class/thermal/thermal_zone1/temp":         "47500\n",
	}
	gpus := jetsonGPUs(fs)
	if len(gpus) != 1 {
		t.Fatalf("gpus %+v", gpus)
	}
	g := gpus[0]
	if g.Model != "NVIDIA Jetson AGX Orin 64GB" || !g.UnifiedMemory || g.Integrated {
		t.Errorf("gpu %+v", g)
	}
	if g.UtilizationPct != 31.2 || g.TempC != 47 {
		t.Errorf("load %v temp %d", g.UtilizationPct, g.TempC)
	}
	fillUnifiedMemory(gpus, MemoryInfo{TotalGB: 62.8, AvailableGB: 60})
	if gpus[0].VRAMTotalGB != 62.8 {
		t.Errorf("memory %v", gpus[0].VRAMTotalGB)
	}
}

func TestOnlyAnOrinsGPUIsListedThisWay(t *testing.T) {
	if gpus := jetsonGPUs(jetsonFS{"/proc/device-tree/compatible": "nvidia,p2972-0000\x00nvidia,tegra194\x00"}); gpus != nil {
		t.Errorf("a Xavier: %+v", gpus)
	}
	if gpus := jetsonGPUs(jetsonFS{"/proc/device-tree/compatible": "radxa,rock-5b\x00rockchip,rk3588\x00"}); gpus != nil {
		t.Errorf("a Rockchip board: %+v", gpus)
	}
}

func TestAnOrinsCPUIsNamed(t *testing.T) {
	if got := SoCName([]byte("nvidia,p3701-0005\x00nvidia,tegra234\x00")); got != "NVIDIA Orin" {
		t.Errorf("soc %q", got)
	}
	if got := CoreName("0x41", "0xd42"); got != "Cortex-A78AE" {
		t.Errorf("core %q", got)
	}
}

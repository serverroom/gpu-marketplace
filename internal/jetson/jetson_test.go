package jetson

import (
	"errors"
	"testing"
)

type files map[string]string

func (f files) ReadFile(p string) ([]byte, error) {
	if v, ok := f[p]; ok {
		return []byte(v), nil
	}
	return nil, errors.New("no such file")
}

// agxOrin64 is a Jetson AGX Orin 64GB Developer Kit on JetPack 7.2.2.
func agxOrin64() files {
	return files{
		"/proc/device-tree/compatible": "nvidia,p3737-0000+p3701-0005\x00nvidia,p3701-0005\x00nvidia,tegra234\x00",
		"/proc/device-tree/model":      "NVIDIA Jetson AGX Orin Developer Kit\x00",
		"/proc/meminfo":                "MemTotal:       65848164 kB\nMemFree:        60000000 kB\n",
		"/etc/nv_tegra_release":        "# R39 (release), REVISION: 2.2, GCID: 41712345, BOARD: generic, EABI: aarch64, DATE: Mon Nov 30 00:00:00 UTC 2026\n",
	}
}

func TestAnAGXOrinSaysWhatItIs(t *testing.T) {
	b, ok := Read(agxOrin64())
	if !ok || !b.Orin() {
		t.Fatalf("not read as an Orin: %+v %v", b, ok)
	}
	if b.Module != "p3701-0005" || b.Family != "Jetson AGX Orin" || b.MemoryGB != 64 {
		t.Fatalf("module %q family %q memory %d", b.Module, b.Family, b.MemoryGB)
	}
	if b.Name() != "NVIDIA Jetson AGX Orin 64GB" {
		t.Fatalf("name %q", b.Name())
	}
	if b.Model != "NVIDIA Jetson AGX Orin Developer Kit" {
		t.Fatalf("model %q", b.Model)
	}
	if b.L4TMajor != 39 || b.L4TMinor != 2 || b.JetPack() != "JetPack 7.2" {
		t.Fatalf("release %d.%d %q", b.L4TMajor, b.L4TMinor, b.JetPack())
	}
	if b.GPUID() != "tegra:tegra234" {
		t.Fatalf("gpu id %q", b.GPUID())
	}
}

func TestTheModulesAreToldApart(t *testing.T) {
	cases := []struct {
		module string
		kb     string
		want   string
	}{
		{"p3701-0004", "32000000", "NVIDIA Jetson AGX Orin 32GB"},
		{"p3767-0000", "15900000", "NVIDIA Jetson Orin NX 16GB"},
		{"p3767-0001", "7800000", "NVIDIA Jetson Orin NX 8GB"},
		{"p3767-0005", "7800000", "NVIDIA Jetson Orin Nano 8GB"},
		{"p3767-0004", "3600000", "NVIDIA Jetson Orin Nano 4GB"},
		{"p9999-0000", "7800000", "NVIDIA Jetson Orin 8GB"},
	}
	for _, c := range cases {
		f := agxOrin64()
		f["/proc/device-tree/compatible"] = "nvidia,p3768-0000+" + c.module + "\x00nvidia," + c.module + "\x00nvidia,tegra234\x00"
		f["/proc/meminfo"] = "MemTotal: " + c.kb + " kB\n"
		b, ok := Read(f)
		if !ok || b.Name() != c.want {
			t.Errorf("%s: %q (ok %v), want %q", c.module, b.Name(), ok, c.want)
		}
	}
}

func TestJetPack6IsReadAsOlderThanTheAgentRentsOn(t *testing.T) {
	f := agxOrin64()
	f["/etc/nv_tegra_release"] = "# R36 (release), REVISION: 4.3, GCID: 38968081, BOARD: generic, EABI: aarch64\n"
	b, _ := Read(f)
	if b.L4TMajor != 36 || b.L4TMajor >= MinL4TMajor || b.JetPack() != "JetPack 6" {
		t.Fatalf("read %d.%d %q", b.L4TMajor, b.L4TMinor, b.JetPack())
	}
}

func TestOtherJetsonsAreJetsonsButNotOrins(t *testing.T) {
	f := agxOrin64()
	f["/proc/device-tree/compatible"] = "nvidia,p2972-0000\x00nvidia,tegra194\x00"
	b, ok := Read(f)
	if !ok || b.Orin() || b.Tegra != "tegra194" {
		t.Fatalf("xavier read as %+v %v", b, ok)
	}
}

func TestAMachineWithNoTegraIsNoJetson(t *testing.T) {
	if Is(files{}) {
		t.Fatal("a machine with no device tree read as a Jetson")
	}
	if Is(files{"/proc/device-tree/compatible": "radxa,rock-5b\x00rockchip,rk3588\x00"}) {
		t.Fatal("a Rockchip board read as a Jetson")
	}
}

func TestAMissingReleaseFileLeavesTheReleaseUnknown(t *testing.T) {
	f := agxOrin64()
	delete(f, "/etc/nv_tegra_release")
	delete(f, "/proc/meminfo")
	b, ok := Read(f)
	if !ok || b.L4TMajor != 0 || b.JetPack() != "" || b.Name() != "NVIDIA Jetson AGX Orin" {
		t.Fatalf("read %+v", b)
	}
}

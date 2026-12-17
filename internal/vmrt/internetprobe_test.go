package vmrt

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// One unreachable address must not fail the check: 1.1.1.1 dropped by a host's
// ISP while the rest of the internet answers (chat #7663).
func TestInternetProbeAnyTargetPasses(t *testing.T) {
	out := runInternetProbe(t, map[string]int{"www.cloudflare.com": 6, "www.google.com": 6, "1.1.1.1": 28})
	if out != "ok 1.0.0.1" {
		t.Fatalf("probe = %q, want ok 1.0.0.1", out)
	}
	if out := runInternetProbe(t, nil); out != "ok www.cloudflare.com" {
		t.Fatalf("probe = %q, want the first target", out)
	}
}

func TestInternetProbeNamesEveryFailure(t *testing.T) {
	out := runInternetProbe(t, map[string]int{"www.cloudflare.com": 6, "www.google.com": 7,
		"1.1.1.1": 28, "1.0.0.1": 35, "8.8.8.8": 56, "9.9.9.9": 47})
	want := "fail www.cloudflare.com=dns www.google.com=refused 1.1.1.1=timeout 1.0.0.1=tls 8.8.8.8=http 9.9.9.9=err47"
	if out != want {
		t.Fatalf("probe = %q\nwant    %q", out, want)
	}
	rep := ParseSerial("GPUAGENT-SELFTEST BEGIN\nGPUAGENT-SELFTEST INTERNET " + out + "\nGPUAGENT-SELFTEST END\n")
	if rep.Internet != "fail" || len(rep.InternetTried) != 6 {
		t.Fatalf("parsed %q %v", rep.Internet, rep.InternetTried)
	}
	msg := internetProblem("the VM", rep.InternetTried)
	for _, w := range []string{"www.cloudflare.com (the name did not resolve)", "1.1.1.1:443 (no answer)",
		"1.0.0.1:443 (connected, but the TLS handshake failed)", "9.9.9.9:443 (curl exit 47)"} {
		if !strings.Contains(msg, w) {
			t.Errorf("problem %q lacks %q", msg, w)
		}
	}
}

// Address targets are certificate-unchecked (reachability only), names are not.
func TestInternetProbeChecksNamesCertificates(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	runInternetProbeLog(t, map[string]int{"www.cloudflare.com": 7, "www.google.com": 7}, log)
	b, _ := os.ReadFile(log)
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		named := strings.Contains(line, "www.")
		if named == strings.Contains(line, " -k ") {
			t.Errorf("curl call %q: -k must be used for addresses only", line)
		}
		if !strings.Contains(line, "--connect-timeout 3 -m 5") {
			t.Errorf("curl call %q is not bounded", line)
		}
	}
}

// What the guest printed is untrusted: only known shapes reach a message.
func TestParseInternetDropsJunk(t *testing.T) {
	v, tried := parseInternet("fail 1.1.1.1=timeout $(reboot)=dns evil=<b>x</b> 8.8.8.8=refused " + strings.Repeat("a=dns ", 50))
	if v != "fail" {
		t.Fatalf("verdict %q", v)
	}
	if len(tried) != len(internetTargets) || tried[0] != "1.1.1.1:443 (no answer)" || tried[1] != "8.8.8.8:443 (connection refused)" {
		t.Fatalf("tried = %v", tried)
	}
	clean := regexp.MustCompile(`^[a-z0-9.:-]+ \([a-zA-Z0-9 ,:]+\)$`)
	for _, s := range tried {
		if !clean.MatchString(s) {
			t.Errorf("junk got through: %q", s)
		}
	}
	if v, tried := parseInternet("ok 1.0.0.1"); v != "ok" || tried != nil {
		t.Fatalf("ok parsed as %q %v", v, tried)
	}
	// An old agent's bare words still parse.
	if v, _ := parseInternet("ok"); v != "ok" {
		t.Fatal("bare ok")
	}
	if rep := ParseSerial("GPUAGENT-SELFTEST INTERNET fail\n"); rep.Internet != "fail" || rep.InternetTried != nil {
		t.Fatalf("bare fail: %+v", rep)
	}
	if msg := internetProblem("the container", nil); msg != "the container could not reach the internet" {
		t.Fatal(msg)
	}
}

func TestProbeScriptsCarryEveryTarget(t *testing.T) {
	vm, err := selfTestScript([]string{"10.254.254.1:22"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{"vm": vm, "container": probeScript([]string{"10.254.254.1:22"}, false)} {
		for _, u := range internetTargets {
			if !strings.Contains(s, u) {
				t.Errorf("%s script lacks %s", name, u)
			}
		}
		if !strings.Contains(s, "INTERNET $(internet_probe)") || strings.Contains(s, "http://1.1.1.1 ") {
			t.Errorf("%s script does not use the new check", name)
		}
		if bash := lookBash(); bash != "" {
			if out, err := exec.Command(bash, "-n", "-c", s).CombinedOutput(); err != nil {
				t.Errorf("%s script does not parse: %v %s", name, err, out)
			}
		}
	}
}

func lookBash() string {
	b, err := exec.LookPath("bash")
	if err != nil || (runtime.GOOS == "windows" && strings.Contains(strings.ToLower(b), `\windows\system32\`)) {
		return "" // WSL's launcher, not a bash
	}
	return b
}

func runInternetProbe(t *testing.T, fail map[string]int) string {
	return runInternetProbeLog(t, fail, filepath.Join(t.TempDir(), "calls"))
}

// runInternetProbeLog runs internet_probe with a fake curl that exits with
// fail[host] (0 when absent) and logs its arguments.
func runInternetProbeLog(t *testing.T, fail map[string]int, log string) string {
	t.Helper()
	bash := lookBash()
	if bash == "" {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	var cases strings.Builder
	for h, ec := range fail {
		cases.WriteString("  *//" + h + "/*) exit " + strconv.Itoa(ec) + " ;;\n")
	}
	fake := "#!/bin/bash\necho \"$*\" >> '" + filepath.ToSlash(log) + "'\nfor a; do u=$a; done\ncase \"$u\" in\n" + cases.String() + "esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(fake), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-c", "PATH=\"$FAKEBIN:$PATH\"\n"+internetProbeShell()+"internet_probe")
	cmd.Env = append(os.Environ(), "FAKEBIN="+toBashPath(dir))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func toBashPath(p string) string {
	if runtime.GOOS != "windows" || len(p) < 2 || p[1] != ':' {
		return p
	}
	return "/" + strings.ToLower(p[:1]) + filepath.ToSlash(p[2:])
}

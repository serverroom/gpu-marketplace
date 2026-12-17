package vmrt

import (
	"fmt"
	"regexp"
	"strings"
)

// The test boot's internet check. One address can be unreachable from a host's
// network while the internet is fine (some ISPs and home routers swallow
// 1.1.1.1), so the check tries several targets, over HTTPS, and passes on the
// first that answers (worst case 6 x 5 s). Each gets a short, curl-bounded timeout (curl's own
// timeouts are in-process, so they hold under `podman exec` too, where bash's
// /dev/tcp + timeout does not). Any HTTPS answer counts, whatever its status:
// the point is that the guest got out, not what the site said. Nothing is sent
// but the request line, and the body is discarded.
//
// A domain target also proves DNS; an address target does not need it. Address
// targets skip certificate checks (-k): the certificate of a bare address is
// not what is being tested, and a failed handshake would still be reported.
var internetTargets = []string{
	"https://www.cloudflare.com/",
	"https://www.google.com/generate_204",
	"https://1.1.1.1/",
	"https://1.0.0.1/",
	"https://8.8.8.8/",
	"https://9.9.9.9/",
}

// internetProbeShell is bash that prints one line: "ok <target>" for the first
// target that answered, or "fail" and, for each target tried, "<target>=<why>",
// where why is dns (the name did not resolve), refused, timeout (no answer:
// a silent drop), tls (connected, but the handshake failed), http (connected,
// but no HTTP answer), err<curl exit code>, or nocurl. A guest without curl
// falls back to a bare TCP connect to the address targets (port 443).
func internetProbeShell() string {
	return `internet_probe() {
  local fails="" t host ec why k
  for t in ` + strings.Join(internetTargets, " ") + `; do
    host=${t#https://}; host=${host%%/*}
    if command -v curl >/dev/null 2>&1; then
      case "$host" in *[!0-9.]*) k="" ;; *) k="-k" ;; esac
      curl -s $k -o /dev/null --connect-timeout 3 -m 5 "$t" 2>/dev/null
      ec=$?
    else
      case "$host" in *[!0-9.]*) continue ;; esac
      timeout 5 bash -c "exec 3<>/dev/tcp/$host/443" 2>/dev/null
      ec=$?; [ "$ec" = 124 ] && ec=28; [ "$ec" = 0 ] || [ "$ec" = 28 ] || ec=7
    fi
    if [ "$ec" = 0 ]; then echo "ok $host"; return; fi
    case "$ec" in
      6) why=dns ;; 7) why=refused ;; 28) why=timeout ;;
      35|51|53|54|58|59|60|66|77|80|83|90|91) why=tls ;;
      52|56) why=http ;; *) why=err$ec ;;
    esac
    command -v curl >/dev/null 2>&1 || why=nocurl-$why
    fails="$fails $host=$why"
  done
  echo "fail$fails"
}
`
}

// internetDetail matches one "<target>=<why>" of a failed internet check. What
// the guest printed is not trusted: only these shapes reach a problem message.
var internetDetail = regexp.MustCompile(`^([a-z0-9.-]{1,64})=((?:nocurl-)?(?:dns|refused|timeout|tls|http|err[0-9]{1,3}))$`)

var internetWhy = map[string]string{
	"dns":     "the name did not resolve",
	"refused": "connection refused",
	"timeout": "no answer",
	"tls":     "connected, but the TLS handshake failed",
	"http":    "connected, but no HTTP answer",
}

// parseInternet splits what the guest said after INTERNET into the verdict
// ("ok", "fail") and, for a failure, what was tried and why each failed.
func parseInternet(rest string) (verdict string, tried []string) {
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", nil
	}
	verdict = f[0]
	if verdict != "fail" {
		return verdict, nil
	}
	for _, tok := range f[1:] {
		m := internetDetail.FindStringSubmatch(tok)
		if m == nil || len(tried) >= len(internetTargets) {
			continue
		}
		why := strings.TrimPrefix(m[2], "nocurl-")
		text, ok := internetWhy[why]
		if !ok {
			text = "curl exit " + strings.TrimPrefix(why, "err")
		}
		if strings.HasPrefix(m[2], "nocurl-") {
			text += ", TCP only: no curl in the guest"
		}
		port := ":443"
		if strings.Trim(m[1], "0123456789.") != "" {
			port = "" // a name: https://<name>/
		}
		tried = append(tried, fmt.Sprintf("%s%s (%s)", m[1], port, text))
	}
	return verdict, tried
}

// internetProblem is the problem a failed internet check reports, naming what
// was tried when the guest said.
func internetProblem(where string, tried []string) string {
	s := where + " could not reach the internet"
	if len(tried) > 0 {
		s += ": tried " + strings.Join(tried, "; ")
	}
	return s
}

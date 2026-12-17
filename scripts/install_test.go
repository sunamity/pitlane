package scripts_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/server"
	"github.com/sunamity/pitlane/internal/tlspin"
	"github.com/sunamity/pitlane/scripts"
)

// The installer runs against the real server handler (GET /install.sh, /healthz, /dl/...),
// piped from curl as people run it, with stub tools in place of uname, Tailscale, Docker,
// Homebrew and pitlane itself. PATH holds only the stubs and a few real basics, so nothing on
// the host is installed, started or asked.

const fakePitlane = `#!/bin/sh
echo "pitlane $*" >>"$STUB_LOG"
case $1 in
version) echo "pitlane v0.0.0-test" ;;
doctor) echo "ok   version: pitlane v0.0.0-test"; exit "${STUB_DOCTOR_RC:-0}" ;;
machine)
	case $2 in
	join)
		echo "join-code=${PITLANE_JOIN_CODE:-}" >>"$STUB_LOG"
		if [ -f "$STUB_STATE/joined" ]; then
			echo "Already joined as \"box\" (agent config x); the join code was not used."
		elif [ -z "${PITLANE_JOIN_CODE:-}" ]; then
			echo "Waiting for approval… verification code KITE-4821"
			[ -f "$STUB_STATE/reject" ] && { echo "pitlane: join_rejected: join request KITE-4821 was rejected by admin" >&2; exit 2; }
			: >"$STUB_STATE/joined"
			echo "Joined as \"box\" (6 cpus, 16GiB)."
		else
			: >"$STUB_STATE/joined"
			echo "Joined as \"box\" (6 cpus, 16GiB)."
		fi ;;
	leave) echo "Removed the agent service and config." ;;
	remove) echo "remove server=${PITLANE_SERVER:-} token=${PITLANE_TOKEN:-}" >>"$STUB_LOG"; echo "removed $3" ;;
	esac ;;
tokens)
	# Admin only: STUB_ADMIN is the admin token the server accepts.
	echo "tokens server=${PITLANE_SERVER:-} token=${PITLANE_TOKEN:-}" >>"$STUB_LOG"
	[ -n "${STUB_ADMIN:-}" ] && [ "${PITLANE_TOKEN:-}" = "$STUB_ADMIN" ] ;;
esac
`

var stubs = map[string]string{
	"uname": `#!/bin/sh
case $1 in -s) echo "$STUB_OS" ;; -m) echo "$STUB_ARCH" ;; *) echo "$STUB_OS" ;; esac`,
	"sudo": `#!/bin/sh
echo "sudo $*" >>"$STUB_LOG"
exec "$@"`,
	"docker": `#!/bin/sh
echo "docker $*" >>"$STUB_LOG"
case $1 in info) [ -f "$STUB_STATE/docker-up" ] ;; *) exit 1 ;; esac`,
	"open": `#!/bin/sh
echo "open $*" >>"$STUB_LOG"
[ "$2" = OrbStack ] && : >"$STUB_STATE/docker-up"
[ "$2" = Tailscale ] && : >"$STUB_STATE/ts-daemon"
exit 0`,
	"brew": `#!/bin/sh
echo "brew $*" >>"$STUB_LOG"
env | grep -E '^(PITLANE_JOIN_CODE|TS_AUTHKEY)=' | sed 's/^/brew inherited /' >>"$STUB_LOG"
case $3 in
tailscale-app) mkdir -p "$PITLANE_APPS_DIR/Tailscale.app/Contents/MacOS" && cp "$STUB_DIR/tailscale" "$PITLANE_APPS_DIR/Tailscale.app/Contents/MacOS/Tailscale" ;;
orbstack) mkdir -p "$PITLANE_APPS_DIR/OrbStack.app" ;;
esac`,
	// launchctl print gui/UID answers while the user has a desktop session (state/no-gui: none,
	// as on a build machine reached over SSH).
	"launchctl": `#!/bin/sh
echo "launchctl $*" >>"$STUB_LOG"
case $1 in print) [ ! -f "$STUB_STATE/no-gui" ] ;; esac`,
	// ditto -x -k ZIP DIR: the test's zip is a stand-in; it unpacks to a bundle whose
	// executable is the zip's content (state/bad-zip: a zip that does not unpack).
	"ditto": `#!/bin/sh
echo "ditto $*" >>"$STUB_LOG"
[ -f "$STUB_STATE/bad-zip" ] && { echo "ditto: Couldn't read PKZip signature" >&2; exit 1; }
mkdir -p "$4/Pitlane.app/Contents/MacOS" && cp "$3" "$4/Pitlane.app/Contents/MacOS/Pitlane" && chmod 0755 "$4/Pitlane.app/Contents/MacOS/Pitlane"`,
	"pkill": `#!/bin/sh
echo "pkill $*" >>"$STUB_LOG"
exit 1`,
	"security": `#!/bin/sh
echo "security $*" >>"$STUB_LOG"`,
	"defaults": `#!/bin/sh
echo "defaults $*" >>"$STUB_LOG"`,
	"systemctl": `#!/bin/sh
echo "systemctl $*" >>"$STUB_LOG"`,
	// Not on PATH by default: tests that have Tailscale installed link it in; brew copies it.
	// The backend answers only once state/ts-daemon exists (the macOS app is started). The
	// "Ephemeral" field is synthetic: real Tailscale versions checked so far show no such marker.
	"tailscale": `#!/bin/sh
echo "tailscale $*" >>"$STUB_LOG"
env | grep -E '^(PITLANE_JOIN_CODE|TS_AUTHKEY)=' | sed 's/^/tailscale inherited /' >>"$STUB_LOG"
[ -f "$STUB_STATE/ts-daemon" ] || { echo "failed to connect to local tailscaled" >&2; exit 1; }
case $1 in
status)
	state=NeedsLogin
	[ -f "$STUB_STATE/ts-up" ] && state=Running
	eph=""
	[ -n "${STUB_EPHEMERAL:-}" ] && eph=',
    "Ephemeral": true'
	printf '{\n  "BackendState": "%s",\n  "Self": {\n    "HostName": "box"%s\n  },\n  "Peer": {}\n}\n' "$state" "$eph" ;;
up)
	[ -n "${STUB_TS_UP_FAIL:-}" ] && { echo "backend error: invalid key: unable to validate API key" >&2; exit 1; }
	for a in "$@"; do
		case $a in --auth-key=file:*) cp "${a#--auth-key=file:}" "$STUB_STATE/authkey" ;; esac
	done
	: >"$STUB_STATE/ts-up"
	[ -n "${STUB_NO_SERVER:-}" ] || : >"$STUB_STATE/server-up" ;;
esac`,
}

// Real tools the installer needs besides the stubs.
var basics = []string{"sh", "curl", "sed", "awk", "grep", "head", "id", "mktemp", "rm", "chmod", "cp", "mv", "mkdir",
	"dirname", "sleep", "cat", "date", "sha256sum", "shasum", "perl", "printf", "env", "ssh-keygen"}

type env struct {
	t                                 *testing.T
	url                               string
	dir, bin, apps, state, log, stubs string
	vars                              map[string]string
	gate                              atomic.Bool  // healthz answers only once state/server-up exists
	tamper                            atomic.Bool  // SHA256SUMS is changed after signing
	tamperBinary                      atomic.Bool  // the binary does not match the signed SHA256SUMS
	noSig                             atomic.Bool  // no SHA256SUMS.sig on the server
	binaryGets                        atomic.Int32 // GET /dl/pitlane-*
	key                               string       // the throwaway release key the served installer trusts
	pin                               string       // with TLS: the pin of the server's (self-signed) key
}

func newEnv(t *testing.T, osName, arch string) *env {
	t.Helper()
	return newEnvWith(t, osName, arch, false)
}

// newEnvWith is newEnv; with tls, the server answers over TLS with a self-signed certificate.
func newEnvWith(t *testing.T, osName, arch string, tls bool) *env {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("POSIX shell test")
	}
	e := &env{t: t, dir: t.TempDir()}
	e.bin = filepath.Join(e.dir, "bin")
	e.apps = filepath.Join(e.dir, "Applications")
	e.state = filepath.Join(e.dir, "state")
	e.log = filepath.Join(e.dir, "log")
	e.stubs = filepath.Join(e.dir, "stubs")
	path := filepath.Join(e.dir, "path")
	for _, d := range []string{e.apps, e.state, e.stubs, path, filepath.Join(e.dir, "home"), filepath.Join(e.dir, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range basics {
		p, err := exec.LookPath(b)
		if err != nil {
			if b == "sha256sum" || b == "shasum" || b == "perl" || b == "printf" || b == "env" {
				continue
			}
			t.Skipf("%s not found", b)
		}
		os.Symlink(p, filepath.Join(path, b))
	}
	for name, body := range stubs {
		os.WriteFile(filepath.Join(e.stubs, name), []byte(body+"\n"), 0o755)
		if name != "tailscale" {
			os.Symlink(filepath.Join(e.stubs, name), filepath.Join(path, name))
		}
	}

	// The real server, with fake release files in its downloads dir.
	ctx, cancel := context.WithCancel(context.Background())
	data := filepath.Join(e.dir, "data")
	srv, err := server.New(ctx, server.Options{DataDir: data, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	dl := server.DefaultDownloadsDir(data)
	os.MkdirAll(dl, 0o755)
	var sums strings.Builder
	for _, n := range api.DownloadFiles[:4] {
		os.WriteFile(filepath.Join(dl, n), []byte(fakePitlane), 0o644)
		sum := sha256.Sum256([]byte(fakePitlane))
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + n + "\n")
	}
	os.WriteFile(filepath.Join(dl, "SHA256SUMS"), []byte(sums.String()), 0o644)
	// A throwaway release key, made and used with the real ssh-keygen; the served installer
	// trusts it instead of the release key.
	keyFile := filepath.Join(e.dir, "release-key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", keyFile).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", keyFile, "-n", build.ReleaseNamespace, filepath.Join(dl, "SHA256SUMS")).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen -Y sign: %v: %s", err, out)
	}
	pub, _ := os.ReadFile(keyFile + ".pub")
	e.key = strings.TrimSpace(string(pub))
	installer := strings.Replace(string(scripts.Install), build.ReleaseSigningKey, e.key, 1)
	h := srv.Handler()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && e.gate.Load() && !e.exists("server-up") {
			http.Error(w, "unreachable", http.StatusServiceUnavailable)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/dl/pitlane-") {
			e.binaryGets.Add(1)
		}
		switch {
		case r.URL.Path == "/join/tailnet-key" && r.Method == "POST":
			b, _ := io.ReadAll(r.Body)
			os.WriteFile(filepath.Join(e.state, "tskey-request"), b, 0o644)
			io.WriteString(w, `{"auth_key":"tskey-auth-FROMSERVER","expires_at":"2030-01-01T00:00:00Z"}`)
			return
		case r.URL.Path == "/install.sh":
			io.WriteString(w, installer)
			return
		case r.URL.Path == "/dl/SHA256SUMS" && e.tamper.Load():
			io.WriteString(w, strings.Repeat("0", 64)+"  pitlane-"+osName+"-"+arch+"\n")
			return
		case r.URL.Path == "/dl/SHA256SUMS.sig" && e.noSig.Load():
			http.NotFound(w, r)
			return
		case strings.HasPrefix(r.URL.Path, "/dl/pitlane-") && e.tamperBinary.Load():
			io.WriteString(w, fakePitlane+"# evil\n")
			return
		}
		h.ServeHTTP(w, r)
	}))
	if tls {
		ts.StartTLS()
		e.pin = tlspin.Of(ts.Certificate())
	} else {
		ts.Start()
	}
	t.Cleanup(func() { ts.Close(); cancel(); srv.Close() })
	e.url = ts.URL

	unameArch := map[string]string{"amd64": "x86_64", "arm64": "arm64"}[arch]
	if osName == "linux" && arch == "arm64" {
		unameArch = "aarch64"
	}
	e.vars = map[string]string{
		"PATH": path, "HOME": filepath.Join(e.dir, "home"), "TMPDIR": filepath.Join(e.dir, "tmp"),
		"STUB_OS": map[string]string{"linux": "Linux", "darwin": "Darwin"}[osName], "STUB_ARCH": unameArch,
		"STUB_LOG": e.log, "STUB_STATE": e.state, "STUB_DIR": e.stubs,
		"PITLANE_BIN_DIR": e.bin, "PITLANE_APPS_DIR": e.apps, "PITLANE_INSTALL_SOCKETS": "",
		"PITLANE_INSTALL_POLL": "1", "PITLANE_INSTALL_TIMEOUT": "3",
		"PITLANE_SERVE_YAML": filepath.Join(e.dir, "serve.yaml"), // none: never the host's server
	}
	return e
}

func (e *env) exists(name string) bool {
	_, err := os.Stat(filepath.Join(e.state, name))
	return err == nil
}

func (e *env) touch(name string) { os.WriteFile(filepath.Join(e.state, name), nil, 0o644) }

// tailscaleOnPath installs the Tailscale stub as an existing CLI.
func (e *env) tailscaleOnPath() {
	e.touch("ts-daemon")
	os.Symlink(filepath.Join(e.stubs, "tailscale"), filepath.Join(e.vars["PATH"], "tailscale"))
}

// install runs `curl -fsSL <server>/install.sh | sh -s -- args...` in a new session (no
// terminal) and returns the exit code and the combined output.
func (e *env) install(shell string, args ...string) (int, string) {
	e.t.Helper()
	cmd := exec.Command(shell, append([]string{"-c", `curl -fsSL "$0/install.sh" | ` + shell + ` -s -- "$@"`, e.url}, args...)...)
	return e.runCmd(cmd)
}

func (e *env) runCmd(cmd *exec.Cmd) (int, string) {
	e.t.Helper()
	cmd.Env = nil
	for k, v := range e.vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, string(out)
}

func (e *env) calls() string {
	b, _ := os.ReadFile(e.log)
	return string(b)
}

// shells are the POSIX shells to run the installer with: sh, and bash in POSIX mode (macOS's
// /bin/sh is bash 3.2 in POSIX mode).
func shells(t *testing.T) []string {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	out := []string{sh}
	if bash, err := exec.LookPath("bash"); err == nil {
		dir := t.TempDir()
		wrapper := filepath.Join(dir, "bash-posix")
		os.WriteFile(wrapper, []byte("#!"+sh+"\nexec "+bash+" --posix \"$@\"\n"), 0o755)
		out = append(out, wrapper)
	}
	return out
}

func mustContain(t *testing.T, what, s string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(s, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, s)
		}
	}
}

func TestInstallLinuxReachableAndRerun(t *testing.T) {
	for _, sh := range shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			e := newEnv(t, "linux", "amd64")
			e.touch("docker-up")
			code, out := e.install(sh, "--server", e.url+"/", "--code", "plj_x", "--name", "box", "--label", "a", "--label=b", "--no-service")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "Tailscale setup is not needed", "Container runtime: docker info", "checksum verified",
				"Installing pitlane to "+e.bin, "Pitlane machine ready.", "doctor:  all checks passed")
			got, err := os.ReadFile(filepath.Join(e.bin, "pitlane"))
			if err != nil || string(got) != fakePitlane {
				t.Fatalf("binary: %v", err)
			}
			calls := e.calls()
			// --code works, but join gets the code in its environment, never as an argument.
			mustContain(t, "calls", calls, "pitlane machine join --server "+e.url+" --skip-if-joined --name box --label a,b --no-service\njoin-code=plj_x\n", "pitlane doctor\n")
			if strings.Contains(calls, "--code") || strings.Contains(out, "plj_x") {
				t.Fatalf("the code was passed or shown:\n%s\n%s", calls, out)
			}
			if strings.Contains(calls, "tailscale") || strings.Contains(calls, "sudo") {
				t.Fatalf("touched Tailscale or sudo:\n%s", calls)
			}

			// Again: the binary is current, join keeps the earlier join (it restarts the agent
			// itself); the installer restarts nothing.
			// The invite's form: curl ... | PITLANE_JOIN_CODE=... sh -s -- --server ...
			e.vars["PITLANE_JOIN_CODE"] = "plj_y"
			code, out = e.install(sh, "--server", e.url)
			delete(e.vars, "PITLANE_JOIN_CODE")
			if code != 0 {
				t.Fatalf("rerun exit %d:\n%s", code, out)
			}
			mustContain(t, "rerun", out, "pitlane is up to date", "Already joined")
			if n := e.binaryGets.Load(); n != 1 {
				t.Fatalf("the binary was downloaded %d times; the rerun needs only SHA256SUMS", n)
			}
			mustContain(t, "rerun", e.calls(), "pitlane machine join --server "+e.url+" --skip-if-joined\njoin-code=plj_y\n")
			if strings.Contains(e.calls(), "systemctl") || strings.Contains(e.calls(), "launchctl") {
				t.Fatalf("the installer restarted the agent:\n%s", e.calls())
			}
			// An upgrade replaces the binary, then joins the same way.
			os.WriteFile(filepath.Join(e.bin, "pitlane"), []byte("#!/bin/sh\necho old\n"), 0o755)
			if code, out = e.install(sh, "--server", e.url, "--code", "plj_z"); code != 0 {
				t.Fatalf("upgrade exit %d:\n%s", code, out)
			}
			if got, _ := os.ReadFile(filepath.Join(e.bin, "pitlane")); string(got) != fakePitlane {
				t.Fatal("not upgraded")
			}
			mustContain(t, "upgrade", out, "Installing pitlane to", "Already joined")
		})
	}
}

// The installer refuses a tampered or unsigned SHA256SUMS, and a binary that does not match a
// signed SHA256SUMS; nothing is installed or run.
func TestInstallSignatureAndChecksum(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(e *env)
		want string
	}{
		"tampered sums": {func(e *env) { e.tamper.Store(true) }, "the signature of SHA256SUMS from the server does not verify"},
		"unsigned":      {func(e *env) { e.noSig.Store(true) }, "the server has no SHA256SUMS.sig"},
		"other key":     {func(e *env) { e.key = "" }, "does not verify"},
		"binary":        {func(e *env) { e.tamperBinary.Store(true) }, "checksum mismatch for pitlane-linux-arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "linux", "arm64")
			e.touch("docker-up")
			tc.set(e)
			var code int
			var out string
			if e.key == "" { // the installer as released, trusting the real release key
				script, _ := filepath.Abs("install.sh")
				code, out = e.runCmd(exec.Command(shells(t)[0], script, "--server", e.url, "--code", "c"))
			} else {
				code, out = e.install(shells(t)[0], "--server", e.url, "--code", "c")
			}
			if code == 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, want %q:\n%s", code, tc.want, out)
			}
			if _, err := os.Stat(filepath.Join(e.bin, "pitlane")); err == nil || strings.Contains(e.calls(), "pitlane ") {
				t.Fatal("installed or ran a binary that failed its check")
			}
		})
	}
}

// --insecure-skip-signature installs from an unsigned server, loudly.
func TestInstallInsecureSkipSignature(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.touch("docker-up")
	e.noSig.Store(true)
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--insecure-skip-signature")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "warning: --insecure-skip-signature: the release signature is NOT checked", "NOT verifying the signature", "checksum verified")
	if strings.Contains(out, "release signature verified") {
		t.Fatal("claimed a verified signature")
	}
}

// --verify-only checks a downloaded installer against the signed SHA256SUMS.
func TestInstallVerifyOnly(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	installer := filepath.Join(e.dir, "install.sh")
	code, out := e.runCmd(exec.Command("curl", "-fsS", "-o", installer, e.url+"/install.sh"))
	if code != 0 {
		t.Fatal(out)
	}
	// The served SHA256SUMS does not list install.sh yet.
	code, out = e.runCmd(exec.Command(shells(t)[0], installer, "--verify-only", "--server", e.url))
	if code == 0 || !strings.Contains(out, "no line for install.sh") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	e.addSigned("install.sh", installer)
	code, out = e.runCmd(exec.Command(shells(t)[0], installer, "--verify-only", "--server", e.url))
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "release signature verified", "matches install.sh of the signed release")
	if e.calls() != "" {
		t.Fatalf("--verify-only ran %s", e.calls())
	}
	os.WriteFile(installer, append(must(os.ReadFile(installer)), "# changed\n"...), 0o644)
	if code, out = e.runCmd(exec.Command(shells(t)[0], installer, "--verify-only", "--server", e.url)); code == 0 || !strings.Contains(out, "does not match the release") {
		t.Fatalf("a changed installer: exit %d:\n%s", code, out)
	}
	// Piped, there is no file to check.
	if code, out = e.install(shells(t)[0], "--verify-only", "--server", e.url); code == 0 || !strings.Contains(out, "download it first") {
		t.Fatalf("piped: exit %d:\n%s", code, out)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// addSigned adds a line for file (named name) to the server's SHA256SUMS and signs it again.
func (e *env) addSigned(name, file string) {
	e.t.Helper()
	dl := server.DefaultDownloadsDir(filepath.Join(e.dir, "data"))
	sum := sha256.Sum256(must(os.ReadFile(file)))
	sums := filepath.Join(dl, "SHA256SUMS")
	f, _ := os.OpenFile(sums, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	f.Close()
	os.Remove(sums + ".sig")
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", filepath.Join(e.dir, "release-key"), "-n", build.ReleaseNamespace, sums).CombinedOutput(); err != nil {
		e.t.Fatalf("ssh-keygen -Y sign: %v: %s", err, out)
	}
}

// The installer trusts the same release key as `pitlane release fetch`.
func TestInstallerReleaseKeyMatchesBuild(t *testing.T) {
	want := "RELEASE_KEY='" + build.ReleaseSigningKey + "'\n"
	if !strings.Contains(string(scripts.Install), want) {
		t.Fatalf("scripts/install.sh must contain %q (internal/build.ReleaseSigningKey)", want)
	}
	if !strings.Contains(string(scripts.Install), "RELEASE_NS="+build.ReleaseNamespace+"\n") {
		t.Fatal("scripts/install.sh RELEASE_NS differs from build.ReleaseNamespace")
	}
	doc, err := os.ReadFile("../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), build.ReleaseNamespace+" "+build.ReleaseSigningKey+"\n") {
		t.Fatal("docs/operations.md (Trust) must show internal/build.ReleaseSigningKey")
	}
}

func TestInstallMacFreshWithBrew(t *testing.T) {
	for _, sh := range shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			e := newEnv(t, "darwin", "arm64")
			e.gate.Store(true)
			key := "tskey-auth-SECRET123"
			link := "https://login.tailscale.com/admin/invite/abc"
			e.vars["PITLANE_JOIN_CODE"] = "plj_x"
			e.vars["TS_AUTHKEY"] = key
			code, out := e.install(sh, "--server", e.url, "--yes", "--share-link", link)
			if code != 0 {
				t.Fatalf("exit %d:\n%s\ncalls:\n%s", code, out, e.calls())
			}
			calls := e.calls()
			mustContain(t, "calls", calls,
				"brew install --cask tailscale-app\n", "brew install --cask orbstack\n", "open -a Tailscale\n",
				"open "+link+"\n", "open -a OrbStack\n", "pitlane machine join --server "+e.url+" --skip-if-joined\njoin-code=plj_x\n")
			if strings.Contains(calls, "inherited") {
				t.Fatalf("a tool the installer ran inherited a secret:\n%s", calls)
			}
			if strings.Count(calls, "tailscale up --auth-key=file:") != 1 || strings.Contains(calls, "sudo") {
				t.Fatalf("tailscale up:\n%s", calls)
			}
			if strings.Contains(strings.ReplaceAll(calls, "tailscale status --json --peers=false", ""), "tailscale status") {
				t.Fatalf("tailscale status without --json --peers=false:\n%s", calls)
			}
			if strings.Contains(out, key) || strings.Contains(calls, key) {
				t.Fatal("the auth key was shown")
			}
			if b, _ := os.ReadFile(filepath.Join(e.state, "authkey")); strings.TrimSpace(string(b)) != key {
				t.Fatalf("tailscale got key %q", b)
			}
			mustContain(t, "output", out, "LaunchAgent dev.pitlane.agent")
			if strings.Contains(out, "ephemeral node") {
				t.Fatal("ephemeral warning without an ephemeral node")
			}
		})
	}
}

func TestInstallMacNoBrew(t *testing.T) {
	e := newEnv(t, "darwin", "amd64")
	e.gate.Store(true)
	os.Remove(filepath.Join(e.vars["PATH"], "brew"))
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--yes")
	if code != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "Homebrew is not installed, and this script does not install it", "https://brew.sh",
		"https://tailscale.com/download/mac", "https://orbstack.dev/download")
	if c := strings.ReplaceAll(e.calls(), "docker info\n", ""); c != "" {
		t.Fatalf("ran %s", c)
	}
}

func TestInstallAsksWithoutYes(t *testing.T) {
	e := newEnv(t, "darwin", "arm64")
	e.gate.Store(true)
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c")
	if code != 1 || !strings.Contains(out, "no terminal to ask on; re-run with --yes") || strings.Contains(e.calls(), "brew install") {
		t.Fatalf("exit %d:\n%s\n%s", code, out, e.calls())
	}
}

func TestInstallLinuxMissingPrintsOfficialInstallers(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.gate.Store(true)
	os.Remove(filepath.Join(e.vars["PATH"], "docker"))
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c")
	if code != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "curl -fsSL https://tailscale.com/install.sh | sh", "curl -fsSL https://get.docker.com | sh", "re-run with --yes")
	if c := e.calls(); c != "" {
		t.Fatalf("ran %s", c)
	}
	// --yes --dry-run shows the official installers without running them.
	code, out = e.install(shells(t)[0], "--server", e.url, "--code", "c", "--yes", "--dry-run")
	if code != 0 {
		t.Fatalf("dry run exit %d:\n%s", code, out)
	}
	mustContain(t, "dry run", out, "[dry-run] sh -c curl -fsSL https://tailscale.com/install.sh | sh", "Dry run done")
}

func TestInstallServerUnreachableAfterTailscale(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.gate.Store(true)
	e.tailscaleOnPath()
	e.touch("docker-up")
	e.vars["STUB_NO_SERVER"] = "1"
	e.vars["STUB_EPHEMERAL"] = "1"
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c")
	if code != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "Tailscale: signed in", "ephemeral node",
		"ask the server's admin for", "a Tailscale share link to the server machine, open it, accept, then re-run", "does not answer")
	if _, err := os.Stat(filepath.Join(e.bin, "pitlane")); err == nil {
		t.Fatal("installed without a server")
	}
}

// A refused auth key fails at once, after one try, with Tailscale's answer.
// With a join link's public address, the installer asks the server for a one-time Tailscale key
// right before signing in, and never shows it.
func TestInstallTailnetKeyFromServer(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.gate.Store(true)
	e.tailscaleOnPath()
	e.touch("docker-up")
	e.vars["PITLANE_JOIN_CODE"] = "plj_abc"
	e.vars["PITLANE_JOIN_URL"] = e.url
	code, out := e.install(shells(t)[0], "--server", e.url, "--yes")
	if code != 0 {
		t.Fatalf("exit %d:\n%s\ncalls:\n%s", code, out, e.calls())
	}
	if b, _ := os.ReadFile(filepath.Join(e.state, "tskey-request")); string(b) != `{"code":"plj_abc"}` {
		t.Fatalf("key request %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(e.state, "authkey")); strings.TrimSpace(string(b)) != "tskey-auth-FROMSERVER" {
		t.Fatalf("tailscale got key %q", b)
	}
	if strings.Contains(out+e.calls(), "FROMSERVER") || strings.Contains(e.calls(), "inherited") {
		t.Fatalf("the key or a secret leaked:\n%s\n%s", out, e.calls())
	}
	mustContain(t, "output", out, "Getting a Tailscale auth key")
}

func TestInstallAuthKeyRefused(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.gate.Store(true)
	e.tailscaleOnPath()
	e.touch("docker-up")
	e.vars["STUB_TS_UP_FAIL"] = "1"
	e.vars["PITLANE_INSTALL_TIMEOUT"] = "30"
	start := time.Now()
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--ts-authkey", "tskey-auth-x")
	if code != 1 || time.Since(start) > 20*time.Second {
		t.Fatalf("exit %d after %v:\n%s", code, time.Since(start), out)
	}
	mustContain(t, "output", out, "invalid key", "tailscale up with the auth key failed")
	// Count invocations of tailscale itself; as a non-root user the installer runs it via sudo,
	// and the sudo stub logs its own line before running it.
	if n := len(regexp.MustCompile(`(?m)^tailscale up `).FindAllString(e.calls(), -1)); n != 1 {
		t.Fatalf("tailscale up ran %d times:\n%s", n, e.calls())
	}
}

// The socket the installer verified is the agent's --docker-host: the first of the sockets
// that answers, or $DOCKER_HOST.
func TestInstallPassesVerifiedSocket(t *testing.T) {
	for name, tc := range map[string]struct{ sockets, dockerHost func(dir, sock string) string }{
		"first":       {sockets: func(dir, sock string) string { return sock + ":" + filepath.Join(dir, "missing.sock") }},
		"second":      {sockets: func(dir, sock string) string { return filepath.Join(dir, "missing.sock") + ":" + sock }},
		"docker_host": {dockerHost: func(dir, sock string) string { return "unix://" + sock }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "linux", "amd64")
			sock := filepath.Join(e.dir, "d.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Skip(err)
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "OK") })}
			go srv.Serve(ln)
			t.Cleanup(func() { srv.Close() })
			if tc.sockets != nil {
				e.vars["PITLANE_INSTALL_SOCKETS"] = tc.sockets(e.dir, sock)
			}
			if tc.dockerHost != nil {
				e.vars["DOCKER_HOST"] = tc.dockerHost(e.dir, sock)
			}
			code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "Container runtime: Docker API at "+sock)
			mustContain(t, "calls", e.calls(), "--docker-host unix://"+sock+" --no-service\n")
			if strings.Contains(e.calls(), "docker info") {
				t.Fatalf("docker info although a socket answered:\n%s", e.calls())
			}
		})
	}
}

// --code - reads the code from stdin when the script is a file; piped to sh, stdin is the
// script, so it points to PITLANE_JOIN_CODE instead.
func TestInstallCodeFromStdin(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.touch("docker-up")
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "-")
	if code == 0 || !strings.Contains(out, "PITLANE_JOIN_CODE=<code> before sh") {
		t.Fatalf("piped: exit %d:\n%s", code, out)
	}
	installer := filepath.Join(e.dir, "install.sh")
	if code, out := e.runCmd(exec.Command("curl", "-fsS", "-o", installer, e.url+"/install.sh")); code != 0 {
		t.Fatal(out)
	}
	cmd := exec.Command(shells(t)[0], installer, "--server", e.url, "--code", "-", "--no-service")
	cmd.Stdin = strings.NewReader("plj_stdin\n")
	if code, out = e.runCmd(cmd); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "calls", e.calls(), "join-code=plj_stdin\n")
}

// Without a code the installer joins in request mode: join shows the verification code and waits
// for an admin; an already joined machine makes no request; a rejection stops the installer.
func TestInstallJoinRequest(t *testing.T) {
	for _, sh := range shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			e := newEnv(t, "linux", "amd64")
			e.touch("docker-up")
			code, out := e.install(sh, "--server", e.url, "--no-service", "--wait", "5m")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "Joining with approval (no join code): pitlane machine join --server "+e.url+" --skip-if-joined --no-service --wait 5m",
				"pitlane machine approve CODE", "verification code KITE-4821", "Joined as", "Pitlane machine ready.")
			mustContain(t, "calls", e.calls(), "pitlane machine join --server "+e.url+" --skip-if-joined --no-service --wait 5m\njoin-code=\n", "pitlane doctor\n")

			// Again: --skip-if-joined keeps the join, no new request.
			code, out = e.install(sh, "--server", e.url, "--no-service")
			if code != 0 || strings.Contains(out, "KITE-4821") {
				t.Fatalf("rerun exit %d:\n%s", code, out)
			}
			mustContain(t, "rerun", out, "Already joined")

			// Rejected: the installer stops before doctor.
			r := newEnv(t, "linux", "amd64")
			r.touch("docker-up")
			r.touch("reject")
			code, out = r.install(sh, "--server", r.url, "--no-service")
			if code == 0 || strings.Contains(r.calls(), "pitlane doctor") {
				t.Fatalf("rejected: exit %d:\n%s\n%s", code, out, r.calls())
			}
			mustContain(t, "rejected", out, "join_rejected", "pitlane machine join failed")
		})
	}
}

func TestInstallDryRun(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	e.touch("docker-up")
	code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustContain(t, "output", out, "dry run: nothing is installed", "release signature verified", "checksum verified", "[dry-run] install pitlane-linux-amd64 as "+e.bin+"/pitlane",
		"Joining: PITLANE_JOIN_CODE=<code> pitlane machine join --server "+e.url+" --skip-if-joined", "Dry run done")
	if _, err := os.Stat(e.bin); err == nil {
		t.Fatal("a dry run created the bin dir")
	}
	if strings.Contains(e.calls(), "pitlane ") {
		t.Fatalf("a dry run ran pitlane:\n%s", e.calls())
	}
}

func TestUninstall(t *testing.T) {
	e := newEnv(t, "linux", "amd64")
	os.MkdirAll(e.bin, 0o755)
	os.WriteFile(filepath.Join(e.bin, "pitlane"), []byte(fakePitlane), 0o755)
	script, _ := filepath.Abs("uninstall.sh")
	code, out := e.runCmd(exec.Command(shells(t)[0], script, "--yes"))
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(e.bin, "pitlane")); err == nil || !strings.Contains(e.calls(), "pitlane machine leave") {
		t.Fatalf("not removed: %s", e.calls())
	}
	mustContain(t, "output", out, "pitlane machine remove <name>", "sudo tailscale logout")
}

// uninstall runs uninstall.sh (a file, as the release ships it) on a machine "box" joined to
// the test server.
func (e *env) uninstall(args ...string) (int, string) {
	e.t.Helper()
	os.MkdirAll(e.bin, 0o755)
	os.WriteFile(filepath.Join(e.bin, "pitlane"), []byte(fakePitlane), 0o755)
	cfg := filepath.Join(e.vars["HOME"], ".config", "pitlane")
	os.MkdirAll(cfg, 0o755)
	os.WriteFile(filepath.Join(cfg, "agent.yaml"), []byte("server: "+e.url+"\ntoken: plm_x\nname: box\n"), 0o600)
	script, _ := filepath.Abs("uninstall.sh")
	return e.runCmd(exec.Command(shells(e.t)[0], append([]string{script}, args...)...))
}

// The server keeps the machine after an uninstall: the uninstaller says so, and removes it there
// when an admin token for the machine's own server is at hand. A token is never sent to another
// server than its own.
func TestUninstallRemoveOnServer(t *testing.T) {
	const other = "http://other.example.invalid:7420"
	login := func(e *env, server, token string) {
		os.MkdirAll(filepath.Join(e.vars["HOME"], ".config", "pitlane"), 0o755)
		os.WriteFile(filepath.Join(e.vars["HOME"], ".config", "pitlane", "config.yaml"), []byte("server: "+server+"\ntoken: "+token+"\n"), 0o600)
	}
	localServer := func(e *env, publicURL, token string) {
		data := filepath.Join(e.dir, "srvdata")
		os.MkdirAll(data, 0o700)
		os.WriteFile(filepath.Join(data, "admin.token"), []byte(token+"\n"), 0o600)
		port := e.url[strings.LastIndex(e.url, ":")+1:]
		os.WriteFile(e.vars["PITLANE_SERVE_YAML"], []byte("data_dir: "+data+"  # comment\npublic_url: "+publicURL+"\nport: "+port+"\n"), 0o644)
	}
	removed := func(t *testing.T, e *env, out, server, token string) {
		t.Helper()
		calls := e.calls()
		// leave, then remove on the machine's own server, then the binary goes.
		mustContain(t, "calls", calls, "pitlane machine leave\n", "pitlane machine remove box\nremove server="+server+" token="+token+"\n")
		if strings.Index(calls, "machine leave") > strings.Index(calls, "machine remove") {
			t.Fatalf("order:\n%s", calls)
		}
		mustContain(t, "output", out, "box was removed from "+e.url)
		if _, err := os.Stat(filepath.Join(e.bin, "pitlane")); err == nil {
			t.Fatal("binary not removed")
		}
	}
	notRemoved := func(t *testing.T, e *env, out string, secret string) {
		t.Helper()
		mustContain(t, "output", out, "The server "+e.url+" still lists this machine as box", "pitlane machine remove box",
			"No admin token for that server here", "the machine stays listed until an admin runs: pitlane machine remove box")
		calls := e.calls()
		if strings.Contains(calls, "pitlane machine remove") || (secret != "" && strings.Contains(calls, secret)) {
			t.Fatalf("removed, or sent a token to a server it is not for:\n%s", calls)
		}
	}

	t.Run("no admin token", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "")
	})
	t.Run("PITLANE_TOKEN", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.vars["PITLANE_SERVER"], e.vars["PITLANE_TOKEN"], e.vars["STUB_ADMIN"] = e.url+"/", "adm-env", "adm-env"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		removed(t, e, out, e.url, "adm-env")
	})
	t.Run("PITLANE_TOKEN for another server", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.vars["PITLANE_SERVER"], e.vars["PITLANE_TOKEN"], e.vars["STUB_ADMIN"] = other, "adm-other", "adm-other"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "adm-other")
	})
	t.Run("PITLANE_TOKEN without PITLANE_SERVER", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.vars["PITLANE_TOKEN"], e.vars["STUB_ADMIN"] = "adm-env", "adm-env"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "adm-env")
	})
	t.Run("login config", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		login(e, e.url, "adm-login")
		e.vars["STUB_ADMIN"] = "adm-login"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		removed(t, e, out, e.url, "adm-login")
	})
	t.Run("login config for another server", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		login(e, other, "adm-login")
		e.vars["STUB_ADMIN"] = "adm-login"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "adm-login")
	})
	t.Run("local admin.token", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		localServer(e, e.url, "adm-local")
		e.vars["STUB_ADMIN"] = "adm-local"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		// Over the local server's loopback address, which is the test server here.
		removed(t, e, out, "http://127.0.0.1:"+e.url[strings.LastIndex(e.url, ":")+1:], "adm-local")
		if strings.Contains(out, "adm-local") {
			t.Fatal("the admin token was shown")
		}
	})
	t.Run("local admin.token of another server", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		localServer(e, other, "adm-local")
		e.vars["STUB_ADMIN"] = "adm-local"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "adm-local")
	})
	t.Run("server does not answer", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.gate.Store(true) // healthz fails
		e.vars["PITLANE_SERVER"], e.vars["PITLANE_TOKEN"], e.vars["STUB_ADMIN"] = e.url, "adm-env", "adm-env"
		code, out := e.uninstall("--yes")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		notRemoved(t, e, out, "")
		if strings.Contains(e.calls(), "tokens") {
			t.Fatalf("asked a server that does not answer:\n%s", e.calls())
		}
	})
	t.Run("dry run", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.vars["PITLANE_SERVER"], e.vars["PITLANE_TOKEN"], e.vars["STUB_ADMIN"] = e.url, "adm-env", "adm-env"
		code, out := e.uninstall("--dry-run")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		mustContain(t, "output", out, "[dry-run] pitlane machine remove box (server "+e.url+")")
		if strings.Contains(e.calls(), "pitlane machine") {
			t.Fatalf("a dry run changed something:\n%s", e.calls())
		}
	})
}

// fakeApp is the stand-in content of pitlane-macos-app.zip; the ditto stub makes it the app's
// executable, which logs how it is run.
const fakeApp = `#!/bin/sh
echo "Pitlane.app $*" >>"$STUB_LOG"
`

// asUser makes id report a regular user, also when the test runs as root (the installer puts
// the app into the home of the user it runs as, never root's).
func (e *env) asUser() {
	e.t.Helper()
	idPath, err := exec.LookPath("id")
	if err != nil {
		e.t.Skip("no id")
	}
	stub := filepath.Join(e.vars["PATH"], "id")
	os.Remove(stub)
	os.WriteFile(stub, []byte("#!/bin/sh\ncase $1 in -u) echo 501 ;; -un) echo tester ;; *) exec "+idPath+" \"$@\" ;; esac\n"), 0o755)
}

// serveApp puts a signed pitlane-macos-app.zip on the server.
func (e *env) serveApp(content string) string {
	e.t.Helper()
	file := filepath.Join(server.DefaultDownloadsDir(filepath.Join(e.dir, "data")), api.MacAppFile)
	os.WriteFile(file, []byte(content), 0o644)
	e.addSigned(api.MacAppFile, file)
	return file
}

// The menu bar app is opt-in (--app, for a person's Mac): the installer then installs it into
// ~/Applications, verified against the signed SHA256SUMS like the binary, and opens it once; a
// rerun keeps an app that is current; a release without the app is installed without it. By
// default (a build machine), and with the old --no-app, there is no app.
func TestInstallMacApp(t *testing.T) {
	for _, sh := range shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			e := newEnv(t, "darwin", "arm64")
			e.asUser()
			e.touch("docker-up")
			code, out := e.install(sh, "--server", e.url, "--code", "c", "--no-service", "--app")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "Menu bar app: not in the server's release (it predates the app); skipping")
			app := filepath.Join(e.vars["HOME"], "Applications", "Pitlane.app")
			if _, err := os.Stat(app); err == nil || strings.Contains(e.calls(), "open ") {
				t.Fatalf("an app without one on the server:\n%s", e.calls())
			}

			e.serveApp(fakeApp)
			code, out = e.install(sh, "--server", e.url, "--code", "c", "--no-service", "--app")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "Downloading the menu bar app ("+api.MacAppFile+")", "Installing Pitlane.app to "+filepath.Dir(app),
				"Opening Pitlane.app", "app:     "+app)
			if got, err := os.ReadFile(filepath.Join(app, "Contents", "MacOS", "Pitlane")); err != nil || string(got) != fakeApp {
				t.Fatalf("app: %v %q", err, got)
			}
			calls := e.calls()
			// Opened once, after the join and doctor; a running copy is quit only once the new
			// one is in place, just before it opens.
			if strings.Count(calls, "open "+app+"\n") != 1 || strings.Index(calls, "open "+app) < strings.Index(calls, "pitlane doctor") {
				t.Fatalf("calls:\n%s", calls)
			}
			if i := strings.Index(calls, "pkill -x Pitlane"); i < strings.Index(calls, "ditto ") || i < strings.Index(calls, "pitlane doctor") || i > strings.Index(calls, "open "+app) {
				t.Fatalf("quit the running app out of order:\n%s", calls)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(app), ".*")); len(leftovers) != 0 {
				t.Fatalf("left behind: %v", leftovers)
			}

			// Again: the app matches SHA256SUMS, so it is neither downloaded nor opened again.
			os.WriteFile(e.log, nil, 0o644)
			code, out = e.install(sh, "--server", e.url, "--code", "c", "--no-service", "--app")
			if code != 0 {
				t.Fatalf("rerun exit %d:\n%s", code, out)
			}
			mustContain(t, "rerun", out, "Menu bar app is up to date: "+app)
			if strings.Contains(e.calls(), "open ") || strings.Contains(e.calls(), "ditto") {
				t.Fatalf("rerun:\n%s", e.calls())
			}
		})
	}
	// Without --app (a build machine), or with the old --no-app, there is no app.
	for _, args := range [][]string{nil, {"--no-app"}} {
		t.Run("default "+strings.Join(args, " "), func(t *testing.T) {
			e := newEnv(t, "darwin", "amd64")
			e.asUser()
			e.touch("docker-up")
			e.serveApp(fakeApp)
			code, out := e.install(shells(t)[0], append([]string{"--server", e.url, "--code", "c", "--no-service"}, args...)...)
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			if strings.Contains(out, "menu bar app") || strings.Contains(e.calls(), "ditto") || strings.Contains(e.calls(), "open ") {
				t.Fatalf("installed the app without --app:\n%s\n%s", out, e.calls())
			}
			if !strings.Contains(e.calls(), "machine join") {
				t.Fatalf("no join:\n%s", e.calls())
			}
		})
	}
	t.Run("linux", func(t *testing.T) {
		e := newEnv(t, "linux", "amd64")
		e.touch("docker-up")
		e.serveApp(fakeApp)
		if code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--app"); code != 0 || strings.Contains(out, "menu bar app") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
	})
	// --app on a Mac where the user has no desktop session (a build machine over SSH): no app,
	// and the machine is still set up.
	t.Run("no desktop session", func(t *testing.T) {
		e := newEnv(t, "darwin", "arm64")
		e.asUser()
		e.touch("docker-up")
		e.touch("no-gui")
		e.serveApp(fakeApp)
		code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--app")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		mustContain(t, "output", out, "not installing the menu bar app: tester has no desktop session")
		if strings.Contains(e.calls(), "ditto") || strings.Contains(e.calls(), "open ") || !strings.Contains(e.calls(), "machine join") {
			t.Fatalf("calls:\n%s", e.calls())
		}
	})
	// The app is optional: SHA256SUMS lists it but the server cannot hand it out (404), so the
	// installer warns and still joins.
	t.Run("download fails", func(t *testing.T) {
		e := newEnv(t, "darwin", "arm64")
		e.asUser()
		e.touch("docker-up")
		os.Remove(e.serveApp(fakeApp))
		code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--app")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		mustContain(t, "output", out, "warning: could not download "+api.MacAppFile+" although the server's SHA256SUMS lists it; continuing without the menu bar app")
		if strings.Contains(out, "app:     ") || strings.Contains(e.calls(), "open ") || !strings.Contains(e.calls(), "machine join") {
			t.Fatalf("output:\n%s\ncalls:\n%s", out, e.calls())
		}
		if _, err := os.Stat(filepath.Join(e.vars["HOME"], "Applications", "Pitlane.app")); err == nil {
			t.Fatal("an app after a failed download")
		}
	})
	// A zip that matches SHA256SUMS but does not unpack: the same.
	t.Run("unpack fails", func(t *testing.T) {
		e := newEnv(t, "darwin", "arm64")
		e.asUser()
		e.touch("docker-up")
		e.touch("bad-zip")
		e.serveApp(fakeApp)
		code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--app")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		mustContain(t, "output", out, "warning: could not unpack Pitlane.app from "+api.MacAppFile+"; continuing without the menu bar app")
		if strings.Contains(e.calls(), "open ") || !strings.Contains(e.calls(), "machine join") {
			t.Fatalf("calls:\n%s", e.calls())
		}
	})
	// A zip that does not match the signed SHA256SUMS stops the installer before the join.
	t.Run("tampered", func(t *testing.T) {
		e := newEnv(t, "darwin", "arm64")
		e.asUser()
		e.touch("docker-up")
		file := e.serveApp(fakeApp)
		os.WriteFile(file, []byte(fakeApp+"# evil\n"), 0o644)
		code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--no-service", "--app")
		if code == 0 || !strings.Contains(out, "checksum mismatch for "+api.MacAppFile) {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(e.vars["HOME"], "Applications", "Pitlane.app")); err == nil || strings.Contains(e.calls(), "machine join") {
			t.Fatalf("installed a tampered app or joined:\n%s", e.calls())
		}
	})
	t.Run("dry run", func(t *testing.T) {
		e := newEnv(t, "darwin", "arm64")
		e.asUser()
		e.touch("docker-up")
		e.serveApp(fakeApp)
		code, out := e.install(shells(t)[0], "--server", e.url, "--code", "c", "--dry-run", "--app")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		mustContain(t, "dry run", out, "[dry-run] unpack "+api.MacAppFile+" as ")
		if _, err := os.Stat(filepath.Join(e.vars["HOME"], "Applications")); err == nil || strings.Contains(e.calls(), "open ") {
			t.Fatal("a dry run installed the app")
		}
	})
}

// On macOS the uninstaller removes the menu bar app, its login item (through the app), its
// token in the Keychain and its settings.
func TestUninstallMacApp(t *testing.T) {
	e := newEnv(t, "darwin", "arm64")
	app := filepath.Join(e.vars["HOME"], "Applications", "Pitlane.app")
	os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755)
	os.WriteFile(filepath.Join(app, "Contents", "MacOS", "Pitlane"), []byte(fakeApp), 0o755)
	code, out := e.uninstall("--yes")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(app); err == nil {
		t.Fatal("the app is still there")
	}
	mustContain(t, "output", out, "Removing the menu bar app "+app)
	mustContain(t, "calls", e.calls(), "Pitlane.app --unregister-login-item\n", "pkill -x Pitlane\n",
		"security delete-generic-password -s dev.pitlane.menubar\n", "defaults delete dev.pitlane.menubar\n")
	if strings.Index(e.calls(), "--unregister-login-item") > strings.Index(e.calls(), "pkill") {
		t.Fatalf("the login item must go before the app quits:\n%s", e.calls())
	}
}

// A server with a self-signed certificate: the installer trusts it only with the invite's pin,
// which it passes to curl and to join; without it, or with another, it says why and stops.
// Tailscale never comes into it.
func TestInstallPinnedTLS(t *testing.T) {
	for _, sh := range shells(t) {
		t.Run(filepath.Base(sh), func(t *testing.T) {
			e := newEnvWith(t, "linux", "amd64", true)
			e.touch("docker-up")
			pinned := func(pin string, args ...string) (int, string) {
				cmd := exec.Command(sh, append([]string{"-c", `p=$1; shift; curl -fsSLk --pinnedpubkey "$p" "$0/install.sh" | ` + sh + ` -s -- "$@"`, e.url, pin}, args...)...)
				return e.runCmd(cmd)
			}
			code, out := pinned(e.pin, "--server", e.url, "--pin", e.pin, "--code", "plj_x", "--no-service")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			mustContain(t, "output", out, "checksum verified", "Pitlane machine ready.")
			mustContain(t, "calls", e.calls(), "pitlane machine join --server "+e.url+" --skip-if-joined --pin "+e.pin+" --no-service\njoin-code=plj_x\n")
			if strings.Contains(e.calls(), "tailscale") {
				t.Fatalf("touched Tailscale:\n%s", e.calls())
			}

			// The pin from the environment works the same (the Windows installer passes it so).
			e.vars["PITLANE_SERVER_PIN"] = e.pin
			if code, out := pinned(e.pin, "--server", e.url, "--code", "plj_y", "--no-service"); code != 0 {
				t.Fatalf("PITLANE_SERVER_PIN: exit %d:\n%s", code, out)
			}
			delete(e.vars, "PITLANE_SERVER_PIN")

			// Another key's pin: the server is not trusted, and the installer says so.
			wrong := "sha256//" + strings.Repeat("A", 43) + "="
			code, out = pinned(e.pin, "--server", e.url, "--pin", wrong, "--code", "plj_z", "--no-service")
			if code == 0 {
				t.Fatalf("installed with a wrong pin:\n%s", out)
			}
			mustContain(t, "wrong pin", out, "is not the one in the invite")
			// No pin: the certificate is not publicly trusted.
			code, out = pinned(e.pin, "--server", e.url, "--code", "plj_z", "--no-service")
			if code == 0 {
				t.Fatalf("installed without a pin:\n%s", out)
			}
			mustContain(t, "no pin", out, "not publicly trusted")
			if strings.Contains(e.calls(), "tailscale") || strings.Contains(out, "Tailscale") {
				t.Fatalf("Tailscale came up for an https server:\n%s\n%s", e.calls(), out)
			}
			// A malformed pin, or a pin for plain http, stops at once.
			for _, bad := range [][]string{{"--server", e.url, "--pin", "md5//x"}, {"--server", strings.Replace(e.url, "https:", "http:", 1), "--pin", e.pin}} {
				if code, out := pinned(e.pin, bad...); code == 0 || !strings.Contains(out, "--pin") {
					t.Fatalf("%v: %d\n%s", bad, code, out)
				}
			}
		})
	}
}

package entrypoint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDaemonPIDAfterKubernetesExpansion(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required to emulate the toolbox shell")
	}
	// Execute only the pidfile initialization. The surrounding entrypoint
	// changes container files and starts a long-lived daemon.
	_, daemon, ok := strings.Cut(Script, `if [ "${DEBUX_DAEMON:-}" = "1" ]; then`)
	setup, _, hasTrap := strings.Cut(daemon, "trap ")
	if !ok || !hasTrap {
		t.Fatal("could not isolate daemon startup")
	}
	// Kubelet collapses $$ in container commands before the image's bash
	// runs as sh. Older versions then wrote a literal dollar sign.
	setup = strings.NewReplacer("$$", "$", "/tmp/.debux-daemon.pid", "pidfile").Replace(setup)
	cmd := exec.CommandContext(t.Context(), "bash", "--posix", "-c", "[ -n \"$BASHPID\" ] || exit 77\n"+setup)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 77 {
			t.Skip("requires bash with BASHPID support")
		}
		t.Fatalf("daemon initialization: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(cmd.Dir, "pidfile"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strconv.Itoa(cmd.Process.Pid); strings.TrimSpace(string(got)) != want {
		t.Fatalf("pidfile = %q, want daemon shell PID %s", got, want)
	}
}

func TestRestrictedShellBootstrap(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is required for behavioral shell tests (installed in CI)")
	}
	dir := t.TempDir()
	// A file in place of HOME is unusable even when the tests run as root.
	// Simulate a reused container whose old startup files must be replaced.
	for name, body := range map[string]string{
		"unusable":      "",
		"tmp/.zshenv":   "exit 71\n",
		"tmp/.zshrc":    "exit 72\n",
		"bin/sha256sum": "#!/bin/sh\ncat >/dev/null\necho digest\n",
		"bin/dctl":      "#!/bin/sh\necho \"dctl $*\"\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Feed the reattach bootstrap over stdin, as bootstrapPodShell does.
	// Keep all container paths relative to the fixture, including the paths
	// inside the generated startup files. Let zsh load those files itself.
	bootstrap := strings.NewReplacer(
		"/tmp", "./tmp", "/nix/var", "./nix/var", "/etc/debux", "./etc/debux",
		"/usr/local/bin", "./bin", "/usr/share", "./share",
	).Replace(ShellBootstrapScript())
	cmd := exec.CommandContext(t.Context(), "sh")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=./unusable", "ZSH_BIN=" + zsh, "TERM=dumb",
		"DEBUX_TARGET_ROOT=/dev/null", "DEBUX_TARGET_ENVIRON=/dev/null", "DEBUX_TARGET_CWD_LINK=/dev/null",
		"DEBUX_SECURITY_PROFILE=restricted", "DEBUX_BANNER_SHOWN=1", "DEBUX_TOOLS=gdb",
	}
	cmd.Stdin = strings.NewReader(bootstrap + `
"$ZSH_BIN" -d -c '(( ! $+functions[dctl] ))' || { echo "unexpected noninteractive startup" >&2; exit 1; }
exec "$ZSH_BIN" -dic '
  [[ $HOME == "$ZDOTDIR/debux-home-$EUID" && -d $HOME/.config ]] || { print -u2 "bad HOME: $HOME"; exit 1; }
  (( $+functions[dctl] )) || { print -u2 "missing dctl function"; exit 1; }
  print -r -- command-output
'
`)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bootstrapped zsh: %v\n%s", err, stderr.String())
	}
	if string(out) != "command-output\n" || strings.Count(stderr.String(), "dctl install gdb") != 1 {
		t.Fatalf("expected one install on stderr and only command output on stdout, got stdout=%q stderr=%q", out, stderr.String())
	}
}

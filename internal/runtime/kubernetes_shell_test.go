package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestKillDebuxDaemonSelectsShellNotSleepChild(t *testing.T) {
	// A Kubernetes-expanded "$$" used to leave a literal "$" in the pidfile.
	// The sleep child inherits DEBUX_DAEMON and sorts before its parent here.
	// Use synthetic PIDs outside the host PID range so neither can match $$.
	// Run both the liveness probe and the final signal against fixtures only.
	const fixture = `
set -e
mkdir -p proc/1 proc/20000000 proc/30000000 proc/40
printf '%s\n' "$1" > pidfile
printf 'DEBUX_TARGET_ROOT\0' > proc/1/cmdline
printf 'sleep\0002147483647\0' > proc/20000000/cmdline
printf 'DEBUX_DAEMON=1\0' > proc/20000000/environ
printf 'DEBUX_DAEMON=1\0' > proc/30000000/environ
printf 'sh\0-c\0export DEBUX_TARGET_ROOT=/target\0' > proc/30000000/cmdline
kill() {
  if [ "$1" = -0 ]; then
    test -d "proc/$2"
  else
    printf '%s\n' "$*"
  fi
}
set +e
`
	script := strings.NewReplacer("/proc/", "proc/", "/tmp/.debux-daemon.pid", "pidfile").Replace(killDebuxDaemonScript)
	for _, tc := range []struct{ pidfile, want string }{
		{"$", "30000000"}, {"1", "30000000"}, {"99", "30000000"},
		{"40", "40"}, // A live pidfile takes priority over a scan.
	} {
		t.Run("pidfile="+tc.pidfile, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "sh", "-c", fixture+script, "test", tc.pidfile)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
			if got, err := cmd.CombinedOutput(); err != nil || string(got) != tc.want+"\n" {
				t.Fatalf("expected to signal only daemon %s, got %q (%v)", tc.want, got, err)
			}
		})
	}
}

func TestCopyPodShellResolvesTargetProcess(t *testing.T) {
	const id = "0123456789abcdef"
	for _, tc := range []struct {
		name, containerID, cgroup string
		match                     bool
	}{
		{"full ID", id, id, true},
		{"short ID", id, id[:12], true},
		{"no matching process", id, "aaaaaaaaaaaaaaaa", false},
		{"no container ID", "", id, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "proc/42/root"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "proc/42/cgroup"), []byte("0::/kubepods/"+tc.cgroup+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Capture what zsh would see, without sourcing any host startup files.
			probe := `#!/bin/sh
printf '%s\n' "$DEBUX_TARGET_ROOT" "$DEBUX_TARGET_ENVIRON" "$DEBUX_TARGET_CWD_LINK"
`
			if err := os.WriteFile(filepath.Join(dir, "zsh"), []byte(probe), 0o700); err != nil {
				t.Fatal(err)
			}
			args := copyPodShellCommand(tc.containerID, nil)
			args[2] = strings.ReplaceAll(args[2], "/proc/", "proc/")
			cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=.:/usr/bin:/bin", "HOME=" + dir,
				"DEBUX_TARGET_ROOT=/proc/1/root", "DEBUX_TARGET_ENVIRON=/proc/1/environ", "DEBUX_TARGET_CWD_LINK=/proc/1/cwd",
			}
			want := "/dev/null\n/dev/null\n/dev/null\n"
			if tc.match {
				want = "proc/42/root\nproc/42/environ\nproc/42/cwd\n"
			}
			if got, err := cmd.CombinedOutput(); err != nil || string(got) != want {
				t.Fatalf("copy shell target paths = %q (%v), want %q", got, err, want)
			}
		})
	}
}

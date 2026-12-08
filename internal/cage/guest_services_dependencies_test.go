package cage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #1509: an account's standalone browser unlocks its keyring with
// gnome-keyring-daemon and gdbus, in a guest that never installed Claude
// Desktop. The base services step must install them when either is missing.
func TestGuestServicesInstallAccountBrowserKeyringTools(t *testing.T) {
	skipGuestScriptOnWindows(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	start := strings.Index(guestServices, "if ! command -v ip >/dev/null")
	if start < 0 {
		t.Fatal("dependency step not found in guest-services.sh")
	}
	end := strings.Index(guestServices[start:], "\nfi\n")
	if end < 0 {
		t.Fatal("dependency step not found in guest-services.sh")
	}
	for _, tc := range []struct {
		name, missing string
		install       bool
	}{
		{"keyring daemon missing", "gnome-keyring-daemon", true},
		{"gdbus missing", "gdbus", true},
		{"all present", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			tools := map[string]string{
				// Drops `env NAME=value…` and runs the command.
				"sudo":    `shift; while case "$1" in *=*) true ;; *) false ;; esac; do shift; done; exec "$@"`,
				"apt-get": `printf '%s\n' "$*" > "$FIXTURE/apt"`,
			}
			for _, name := range []string{"ip", "iptables", "Xtigervnc", "openbox", "xrandr", "xdotool", "ibus-daemon", "python3", "gnome-keyring-daemon", "gdbus"} {
				if name != tc.missing {
					tools[name] = "exit 0"
				}
			}
			for name, body := range tools {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			step := guestServices[start : start+end+4]
			step = strings.ReplaceAll(step, "/usr/sbin/iptables", filepath.Join(bin, "iptables"))
			step = strings.ReplaceAll(step, "/usr/bin/python3", filepath.Join(bin, "python3"))
			cmd := exec.Command(bash, "-c", "set -euo pipefail\n"+step)
			// Only the stand-ins are on PATH, so the host's own tools do not count.
			cmd.Env = []string{"PATH=" + bin, "FIXTURE=" + bin}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			args, err := os.ReadFile(filepath.Join(bin, "apt"))
			if installed := err == nil; installed != tc.install {
				t.Fatalf("apt-get ran=%t, want %t: %s", installed, tc.install, args)
			}
			for _, pkg := range []string{" gnome-keyring", " libglib2.0-bin"} {
				if tc.install && !strings.Contains(string(args), pkg) {
					t.Fatalf("install lacks%s: %s", pkg, args)
				}
			}
		})
	}
}

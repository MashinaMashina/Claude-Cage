//go:build !windows

package workbench

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

func lockController(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
func unlockController(f *os.File) error      { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
func controllerLockContended(err error) bool { return errors.Is(err, syscall.EWOULDBLOCK) }
func processExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err != syscall.ESRCH
}
func terminateLegacy(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
func detachedProcessAttributes(bool, windowVisibility) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
func breakawayRefused(error) bool { return false }

// sshSearchDirs are the root-managed directories where a Unix host installs
// its OpenSSH client, in order of preference. The established system path
// comes first, so macOS and ordinary Linux and BSD hosts keep running the
// client they always have. NixOS and GNU Guix System have no /usr/bin/ssh:
// their system profiles are symlinks into the read-only, root-owned store.
// The user's PATH, a project and the current directory are never searched:
// the workbench runs in folders the VM can write.
var sshSearchDirs = []string{"/usr/bin", "/run/current-system/sw/bin", "/run/current-system/profile/bin"}

// sshTrustedOwner must own the client and the directory it is in. Tests that
// build a stand-in host name their own account.
var sshTrustedOwner uint32 = 0

// sshExecutable is the first trusted OpenSSH client, as an absolute path with
// its symlinks resolved, or "" when the host has none.
func sshExecutable() string {
	for _, dir := range sshSearchDirs {
		if path, ok := trustedExecutable(filepath.Join(dir, "ssh"), sshTrustedOwner); ok {
			return path
		}
	}
	return ""
}

// trustedExecutable accepts candidate only when it resolves to a regular,
// executable file that, like the directory holding it, belongs to owner and
// no one else can write, so no other account can change what runs. The
// resolved path is returned so that the file checked is the file executed.
func trustedExecutable(candidate string, owner uint32) (string, bool) {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !filepath.IsAbs(resolved) {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || !ownedSafely(info, owner) {
		return "", false
	}
	dir, err := os.Stat(filepath.Dir(resolved))
	if err != nil || !dir.IsDir() || !ownedSafely(dir, owner) {
		return "", false
	}
	return resolved, true
}

func ownedSafely(info os.FileInfo, owner uint32) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == owner && info.Mode().Perm()&0o022 == 0
}

func sshEnvironment() []string {
	return []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "LC_ALL=C", "TERM=xterm-256color"}
}
func defaultKeyboard() string {
	if runtime.GOOS == "darwin" {
		return "mac"
	}
	return "native"
}

package guestos

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

// The real resolution, through a custom QEMU named by QEMU_SYSTEM_X86_64 as
// the runtime entry points support. Nothing is written outside the test's
// temporary directory and no KVM is needed.
func TestLinuxInspectionUsesFirmwareOfCustomQEMU(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	exe := filepath.Join(root, "qemu", "bin", "qemu-system-x86_64")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QEMU_SYSTEM_X86_64", exe)
	firmware := filepath.Join(root, "qemu", "share", "qemu", "edk2-x86_64-code.fd")
	if err := os.MkdirAll(filepath.Dir(firmware), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(firmware, []byte("firmware"), 0o600); err != nil {
		t.Fatal(err)
	}
	pass := func(io.Writer) bool { return true }
	r := linuxInspection("amd64", pass, linuxFirmware)
	if !r.HostCheckPassed || !strings.Contains(r.Detail, firmware) {
		t.Fatalf("custom QEMU with its firmware: %+v", r)
	}

	t.Setenv("QEMU_SYSTEM_X86_64", filepath.Join(root, "missing", "qemu-system-x86_64"))
	if _, err := linuxFirmware(); !errors.Is(err, vm.ErrQEMUNotFound) {
		t.Fatalf("missing custom QEMU: %v", err)
	}
	if r := linuxInspection("amd64", pass, linuxFirmware); r.HostCheckPassed {
		t.Fatalf("passed with a missing custom QEMU: %+v", r)
	}
}

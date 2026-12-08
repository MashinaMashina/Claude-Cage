package guestos

import (
	"context"
	"runtime"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/vm"
	"github.com/lima-vm/lima/v2/pkg/limatype"
)

func Inspect(_ context.Context) Inspection {
	return linuxInspection(runtime.GOARCH, host.LinuxPrereqs, linuxFirmware)
}

func linuxFirmware() (string, error) {
	return vm.UEFIFirmware(limatype.X8664)
}

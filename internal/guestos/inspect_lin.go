package guestos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

// linuxInspection reports the local Debian workbench prerequisites of a Linux
// host. check is the QEMU and KVM preflight, which writes its reasons when it
// fails. The Debian guest boots with UEFI, so firmware resolves the UEFI code
// image exactly as the bundled Lima will when it starts the VM; QEMU and KVM
// without readable firmware cannot run it. It has no build constraint so the
// decision is testable on every platform.
func linuxInspection(goarch string, check func(io.Writer) bool, firmware func() (string, error)) Inspection {
	r := Inspection{Guest: Debian13, WorkbenchSupport: "supported"}
	if goarch != "amd64" {
		r.WorkbenchSupport = "unsupported-host"
		r.Detail = "Linux 桌面发行包面向 x86_64 主机。"
		return r
	}
	var details bytes.Buffer
	r.HostCheckPassed = check(&details)
	path, err := firmware()
	switch {
	case err == nil:
	case errors.Is(err, vm.ErrQEMUNotFound) && !r.HostCheckPassed && os.Getenv("QEMU_SYSTEM_X86_64") == "":
		// QEMU itself is missing, which check has already explained.
	case errors.Is(err, vm.ErrQEMUNotFound):
		// check found qemu-system-x86_64, but Lima runs the one named by
		// QEMU_SYSTEM_X86_64.
		fmt.Fprintf(&details, "Error: Lima 找不到要运行的 QEMU：%v\n  检查 QEMU_SYSTEM_X86_64 指向的程序是否存在且可执行。\n", err)
		r.HostCheckPassed = false
	default:
		fmt.Fprintf(&details, "Error: 没有可读取的 x86_64 UEFI 固件（OVMF），Debian 环境以 UEFI 启动，无法运行。\n"+
			"  Debian/Ubuntu 安装：sudo apt install ovmf\n"+
			"  其他发行版安装对应的 OVMF（edk2）固件包；自定义 QEMU 可将 edk2-x86_64-code.fd 放在其安装前缀的 share/qemu/ 或 ~/.local/share/qemu/ 下。\n"+
			"  详情：%v\n", err)
		r.HostCheckPassed = false
	}
	r.Detail = strings.TrimSpace(details.String())
	if r.HostCheckPassed {
		r.Detail = "已检测到 Debian 工作台所需的 Linux 虚拟化组件与 UEFI 固件（" + path + "）。"
	}
	return r
}

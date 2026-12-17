//go:build !cage_cloud

package workbench

import (
	"regexp"
	"runtime"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

var limaNameTooLong = regexp.MustCompile("\\binstance name [`'\"]?[a-z0-9_.-]+[`'\"]? too long\\b")

var missingQEMU = regexp.MustCompile(`lima needs 'qemu-|qemu-(img|system-(x86_64|aarch64))(\.exe)?\\?": executable file not found`)

func virtualizationFailure(output, lower string) (reason, next string) {
	switch {
	case strings.Contains(output, host.WSL1NoVMs):
		reason, next = "WSL1 无法运行虚拟机", "请将发行版升级为 WSL2，并确认可使用嵌套虚拟化。"
	case strings.Contains(output, host.WSL2NoNested):
		reason, next = "WSL2 未提供 /dev/kvm", "请检查 Windows 硬件虚拟化与 WSL2 嵌套虚拟化设置。"
	case strings.Contains(output, host.KVMDenied):
		reason, next = "当前用户没有 /dev/kvm 读写权限", "请检查设备权限与 kvm 组成员资格。调整用户组后需重新登录。"
	case strings.Contains(output, host.KVMMissing):
		reason, next = "找不到 /dev/kvm", "请检查硬件虚拟化和内核 KVM 支持。若在虚拟机内运行，请确认已启用嵌套虚拟化。"
	}
	if !missingQEMU.MatchString(lower) {
		return reason, next
	}
	const missing = "找不到运行虚拟机所需的 QEMU 组件（如 qemu-img）"
	if reason != "" {
		reason += "，同时缺少 QEMU 组件（如 qemu-img）"
	} else {
		reason = missing
		// Lima's first line is identical on Linux and Windows.
		linux := strings.Contains(lower, "$path") || strings.Contains(lower, "install with: ")
		if strings.Contains(lower, "%path%") || strings.Contains(lower, "install qemu with: winget") ||
			(runtime.GOOS == "windows" && !linux) {
			return reason, windowsQEMUHelp
		}
		if runtime.GOOS != "linux" && !linux {
			return reason, "请确认 QEMU 已安装，且可从 PATH 找到。"
		}
	}
	if command := host.LinuxQEMUInstallCommand(); command != "" {
		return reason, next + "可运行 " + command + " 安装 QEMU，并确认已安装对应架构的 UEFI 固件。"
	}
	return reason, next + "请用发行版的软件包管理器安装 QEMU、qemu-img 和对应架构的 UEFI 固件，并检查 PATH。"
}

const windowsQEMUHelp = "请重新运行 Cage 安装程序以恢复随附的 QEMU；从 WSL 或脚本启动 Cage 时，确认环境变量 PATHEXT 包含 .EXE。"

func startupFailure(action string, err error, output, lower string) error {
	if strings.Contains(lower, "unix_path_max") ||
		strings.Contains(lower, "vm name too long") ||
		strings.Contains(output, cage.LimaSocketPathReason) ||
		limaNameTooLong.MatchString(lower) {
		return russianOperationFailure(action, "Путь к сокету виртуальной машины Lima слишком длинный", "Поместите конфигурацию Cage в локальный каталог с более коротким путём и повторите попытку. Если вы вручную перенесли хранилище среды через ссылку, используйте локальный каталог с более коротким путём.", err)
	}
	if reason, next, ok := imageDownloadFailure(output); ok {
		return russianOperationFailure(action, reason, next, err)
	}
	if failure := desktopInstallFailure(action, err, output, lower); failure != nil {
		return failure
	}
	if strings.Contains(output, "基础共享已脱挂") || (strings.Contains(output, "project share is not mounted") && strings.Contains(output, "still running")) {
		return usererror.Coded("share.unmounted", action, "基础共享已脱挂，虚拟机仍在运行", "请先保存工作，停止环境后重新启动以重新挂载。正在进行的会话会被中断。本次不会自动重启。", err)
	}
	if strings.Contains(output, vm.DirectoryProbeFailure) {
		return russianOperationFailure(action, "После нескольких проверок не удалось подтвердить доступ к каталогам внутри среды", "Повторите попытку позже. Если ошибка повторится, откройте «Сведения об операции» и посмотрите ошибку подключения.", err)
	}
	if strings.Contains(output, vm.ErrStartPending.Error()) {
		return russianOperationFailure(action, "Процесс управления виртуальной машиной ещё не готов. Состояние запуска пока не подтверждено", "Подождите. При повторном запуске Cage проверит существующий процесс. Если он не отвечает, откройте «Сведения об операции».", err)
	}
	if reason, next := virtualizationFailure(output, lower); reason != "" {
		return usererror.New(action, reason, next, err)
	}
	return nil
}

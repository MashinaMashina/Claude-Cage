//go:build windows

package desktopclient

import (
	"context"
	"runtime"
	"unsafe"

	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"golang.org/x/sys/windows"
)

var shellExecuteW = fileShell.NewProc("ShellExecuteW")

// launchHostFile opens a file or folder through the Windows shell directly.
// Unlike explorer.exe/rundll32.exe with HideWindow (SW_HIDE), ShellExecuteW
// preserves SW_SHOWNORMAL, handles #, %, ? and commas in paths, and never
// fails on explorer.exe's non-zero handoff exit status.
func launchHostFile(ctx context.Context, path string, _ bool) error {
	done := make(chan error, 1)
	go func() { done <- shellOpenItem(path) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return usererror.Russian("Локальный файловый менеджер не ответил вовремя. Повторите попытку позже.")
	}
}

func shellOpenItem(path string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != windows.Errno(windows.S_FALSE) {
		return usererror.Russian("Не удалось открыть локальный файл или файловый менеджер. Проверьте приложение по умолчанию и права доступа.")
	}
	defer windows.CoUninitialize()
	const swShowNormal = 1
	// Per Win32 docs, a return value > 32 indicates success.
	ret, _, _ := shellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		swShowNormal,
	)
	if ret <= 32 {
		return usererror.Russian("Не удалось открыть локальный файл или файловый менеджер. Проверьте приложение по умолчанию и права доступа.")
	}
	return nil
}

//go:build !windows

package desktopclient

import (
	"context"
	"runtime"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

func launchHostFile(ctx context.Context, path string, directory bool) error {
	cmd := HostOpenCommand(ctx, runtime.GOOS, path, directory)
	host.HideCommandWindow(cmd)
	if err := cmd.Run(); err != nil {
		return usererror.Russian("Не удалось открыть локальный файл или файловый менеджер. Проверьте приложение по умолчанию и права доступа.")
	}
	return nil
}

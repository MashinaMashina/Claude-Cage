package workbench

import (
	"context"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

// A missing file means private. Only the root-controlled opt-out marker is
// shared between the browser user and the account desktop's private HOME.
func linuxLoginPreferences(reuse bool) string {
	if reuse {
		return "if ! test -f /etc/workbench/login-browser-mode; then sudo install -m 0644 /dev/null /etc/workbench/login-browser-mode || exit 1; fi"
	}
	return "if test -f /etc/workbench/login-browser-mode; then sudo unlink /etc/workbench/login-browser-mode || exit 1; fi"
}

func (s *Server) syncLoginPreferences(ctx context.Context, reuse bool) error {
	script := linuxLoginPreferences(reuse)
	if _, err := s.guest(ctx, script); err != nil {
		return usererror.Russian("Не удалось синхронизировать настройки браузера для входа со средой. Подключитесь снова и повторите попытку.")
	}
	return nil
}

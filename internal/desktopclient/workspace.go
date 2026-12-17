// Package workbench owns the trusted host UI; guest web content never runs in it.
package desktopclient

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/mounts"
	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/internal/storagepath"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

func ValidateWorkspace(path, profile string) (string, error) {
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[2:])
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", usererror.Russian("Недопустимый путь к проекту.")
	}
	abs, err = paths.Resolve(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", usererror.Russian("Каталог проекта отсутствует или недоступен.")
		}
		reason := err
		if pe := (*os.PathError)(nil); errors.As(err, &pe) {
			reason = pe.Err
		}
		return "", errors.New("项目目录无法访问：" + reason.Error())
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", usererror.Russian("Выберите папку проекта.")
	}
	if realHome, err := paths.Resolve(home); err == nil {
		home = realHome
	}
	if executable, e := os.Executable(); e == nil {
		if real, e := paths.Resolve(executable); e == nil && storagepath.Contains(abs, real) {
			return "", usererror.Russian("Нельзя открыть общий доступ к каталогу, из которого запущено рабочее пространство. Установите Cage вне проекта, перезапустите службу управления и выберите проект снова.")
		}
	}
	if mounts.UnderName(filepath.ToSlash(abs), nil) {
		return "", usererror.Russian("Выберите корневой каталог проекта. Служебные каталоги Git и других систем контроля версий использовать нельзя.")
	}
	if paths.Equal(abs, home) || filepath.Dir(abs) == abs {
		return "", usererror.Russian("Выберите конкретный проект. Домашний каталог, каталог конфигурации Cage и его родительские каталоги использовать нельзя.")
	}
	private, err := PrivateProjectDirectories(profile)
	if err != nil {
		return "", err
	}
	for _, dir := range private {
		if storagepath.Overlap(abs, dir) {
			return "", usererror.Russian("Каталоги конфигурации Cage, хранилища среды и резервных копий миграции, а также их родительские каталоги нельзя передать виртуальной машине.")
		}
	}
	if err := validateHostProjectData(abs, profile); err != nil {
		return "", err
	}
	return abs, nil
}

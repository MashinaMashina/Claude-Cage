package workbench

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/internal/storagepath"
)

// Directory browsing lists names without granting a share. The existing
// projects/open operation remains the only authority to add a project.
func (s *Server) projectDirectories(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		path, _ = os.UserHomeDir()
	}
	if !filepath.IsAbs(path) {
		russianHTTPError(w, "Выберите абсолютный путь на сервере.", 400)
		return
	}
	real, err := paths.Resolve(path)
	if err != nil {
		russianHTTPError(w, "Папка на сервере отсутствует или недоступна.", 400)
		return
	}
	reserved, err := desktopclient.PrivateProjectDirectories(s.profile)
	if err == nil {
		var home string
		home, err = os.UserHomeDir()
		if err == nil {
			var other []string
			other, err = desktopclient.PrivateProjectDirectories(filepath.Join(home, ".claude-cage"))
			reserved = append(reserved, other...)
		}
	}
	if err != nil {
		russianHTTPError(w, "Не удалось проверить каталог хранилища среды.", 500)
		return
	}
	private := func(path string) bool {
		for _, dir := range reserved {
			if storagepath.Contains(dir, path) {
				return true
			}
		}
		return false
	}
	if private(real) {
		russianHTTPError(w, "Каталог конфигурации Cage нельзя открывать как проект.", 403)
		return
	}
	directory, err := os.Open(real)
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать каталог сервера.", 403)
		return
	}
	defer directory.Close()
	entries, err := directory.ReadDir(2001)
	if err != nil && err != io.EOF {
		russianHTTPError(w, "Не удалось прочитать каталог сервера.", 403)
		return
	}
	if len(entries) > 2000 {
		russianHTTPError(w, "В этом каталоге слишком много элементов. Введите более точный путь.", 413)
		return
	}
	type child struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	children := []child{}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(real, entry.Name())
		if physical, err := paths.Resolve(path); err == nil && !private(physical) {
			children = append(children, child{Name: entry.Name(), Path: physical})
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
	_, selectableError := desktopclient.ValidateWorkspace(real, s.profile)
	jsonReply(w, map[string]any{"path": real, "parent": filepath.Dir(real), "directories": children, "selectable": selectableError == nil})
}

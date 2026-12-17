package workbench

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/hostbridge"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

func (s *Server) hostIsHeadless() bool {
	if containerenv.Configured(s.profile) {
		return true
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return true
	}
	return false
}

// getHostPluginSync returns the installed plugin inventory and host platform
// capabilities so a connected desktop client can compute an incremental sync.
func (s *Server) getHostPluginSync(w http.ResponseWriter, r *http.Request) {
	if !s.hasPluginControlView(r) {
		russianHTTPError(w, "Синхронизируйте плагины через доверенное десктопное окно Cage.", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	off := hostPluginsOff(s.preferences)
	s.mu.Unlock()
	result := desktopclient.RemotePluginSyncManifest{
		Platform: runtime.GOOS,
		Headless: s.hostIsHeadless(),
		Version:  version.Version,
		Plugins:  []desktopclient.RemotePluginSyncEntry{},
	}
	dir := s.hostPluginDir()
	entries, _ := os.ReadDir(dir)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pluginDir := filepath.Join(dir, entry.Name())
		manifest, err := hostbridge.LoadManifest(pluginDir)
		if err != nil || manifest.Name != entry.Name() {
			continue
		}
		digest, _ := hostbridge.PluginDigest(pluginDir, manifest.Name)
		result.Plugins = append(result.Plugins, desktopclient.RemotePluginSyncEntry{
			Name:    manifest.Name,
			Version: manifest.Version,
			Kind:    manifest.Kind,
			Digest:  digest,
			Enabled: !slices.Contains(off, manifest.Name),
		})
	}
	jsonReply(w, result)
}

// syncHostPlugin receives a validated .tar.gz plugin archive from an
// SSH-authenticated desktop client and installs or upgrades it without
// modifying grants, settings or secrets.
func (s *Server) syncHostPlugin(w http.ResponseWriter, r *http.Request) {
	if !s.hasPluginControlView(r) {
		russianHTTPError(w, "Синхронизируйте плагины через доверенное десктопное окно Cage.", http.StatusForbidden)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if !hostbridge.ValidPluginName(name) {
		russianHTTPError(w, "Недопустимое имя плагина.", http.StatusBadRequest)
		return
	}
	// A bundled plugin uninstalled on this computer stays uninstalled until
	// it is restored here; a connecting client does not put it back.
	if s.bundledPlugins().dismissed(name) {
		russianHTTPError(w, "Плагин удалён с удалённого компьютера. Его можно восстановить на странице плагинов этого компьютера.", http.StatusUnprocessableEntity)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, hostbridge.PluginArchiveLimit+1))
	if err != nil {
		russianRequestError(w, "Не удалось прочитать архив плагина.")
		return
	}
	if len(data) == 0 || int64(len(data)) > hostbridge.PluginArchiveLimit {
		russianHTTPError(w, "Архив плагина пуст или превышает допустимый размер.", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.op.TryLock() {
		russianHTTPError(w, "Среда занята другой операцией. Повторите попытку позже.", http.StatusConflict)
		return
	}
	defer s.op.Unlock()

	s.mu.Lock()
	ready, closing := s.ready, s.closing
	s.mu.Unlock()
	if closing {
		russianHTTPError(w, "Сервис завершает работу", http.StatusServiceUnavailable)
		return
	}

	// Stage and validate the incoming archive completely before stopping tools
	// or moving any existing version aside.
	if err := os.MkdirAll(s.hostPluginDir(), 0o700); err != nil {
		requestError(w, err)
		return
	}
	stageParent, err := os.MkdirTemp(s.hostPluginDir(), ".sync-stage-*")
	if err != nil {
		requestError(w, err)
		return
	}
	defer os.RemoveAll(stageParent)

	manifest, err := hostbridge.InstallArchive(data, name, stageParent, version.Version)
	if err != nil {
		http.Error(w, "插件包校验失败："+err.Error(), http.StatusBadRequest)
		return
	}
	if s.hostIsHeadless() && hostbridge.RequiresGUI(manifest) {
		russianHTTPError(w, "На удалённом компьютере нет графического рабочего стола. Плагины хоста, которым нужен доступ к экрану, клавиатуре или мыши, недоступны.", http.StatusConflict)
		return
	}

	target := filepath.Join(s.hostPluginDir(), name)
	aside := ""
	s.closeHostTools()
	if _, statErr := os.Lstat(target); statErr == nil {
		if aside, err = s.setAsideHostPlugin(name); err != nil {
			requestError(w, err)
			return
		}
	}
	if err := os.Rename(filepath.Join(stageParent, name), target); err != nil {
		if aside != "" {
			_ = os.Rename(aside, target)
		}
		requestError(w, err)
		return
	}
	if ready {
		s.ensureHostTools()
	}
	digest, _ := hostbridge.PluginDigest(target, name)
	jsonReply(w, desktopclient.RemotePluginSyncEntry{
		Name:    manifest.Name,
		Version: manifest.Version,
		Kind:    manifest.Kind,
		Digest:  digest,
		Enabled: true,
	})
}

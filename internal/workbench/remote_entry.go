package workbench

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

const remoteAPIProtocol = 1

type remoteInstance struct {
	ID string `json:"id"`
}

// The instance identity belongs to persistent server data, not its address,
// filesystem spelling, current process or the client's operating system.
func ensureRemoteInstance(profile string) (string, error) {
	path := filepath.Join(profile, "remote-instance.json")
	if err := host.CheckPrivateFile(path); err == nil {
		data, err := os.ReadFile(path)
		var instance remoteInstance
		if err != nil || json.Unmarshal(data, &instance) != nil || !desktopclient.RemoteInstanceID.MatchString(instance.ID) {
			return "", usererror.Russian("Недопустимая запись об идентификаторе удалённого экземпляра. Сохраните данные и проверьте конфигурацию.")
		}
		return instance.ID, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	instance := remoteInstance{ID: randomToken()}
	if err := writePrivate(path, instance); err != nil {
		return "", err
	}
	return instance.ID, nil
}

type RemoteEntry struct {
	APIProtocol  int             `json:"api_protocol"`
	InstanceID   string          `json:"instance_id"`
	Version      string          `json:"version"`
	Platform     string          `json:"platform"`
	Runtime      string          `json:"runtime"`
	Origin       string          `json:"origin"`
	Ticket       string          `json:"ticket,omitempty"`
	RemoteView   string          `json:"remote_view,omitempty"`
	Capabilities map[string]bool `json:"capabilities"`
}

func (s *Server) remoteManifest(w http.ResponseWriter, r *http.Request) {
	kind := "lima"
	if _, err := os.Stat(filepath.Join(s.profile, "container.json")); err == nil {
		kind = "container"
	}
	jsonReply(w, RemoteEntry{APIProtocol: remoteAPIProtocol, InstanceID: s.instanceID,
		Version: version.Version, Platform: runtime.GOOS, Runtime: kind, Origin: s.origin,
		Capabilities: map[string]bool{
			"projects_browse":      true,
			"client_project_share": runtime.GOOS == "linux" && kind == "container",
			"remote_plugins":       true,
			"remote_approvals":     true,
			"client_plugin_bridge": true,
			"terminal":             true,
			"browser":              true,
			"desktop":              true,
			"audio":                true,
			"audio_input":          true,
		}})
}

// ServerEntry is used only over an authenticated SSH command channel. It
// attaches to the existing server without triggering desktop build takeover.
// The returned ticket must travel on that private pipe, never a shared log.
func ServerEntry(configPath string) (RemoteEntry, error) {
	var result RemoteEntry
	c, err := desktopclient.ConnectController(filepath.Dir(configPath))
	if err != nil {
		return result, usererror.Russian("Облачная служба Cage не запущена или её подлинность не подтверждена. Проверьте состояние службы.")
	}
	defer c.Close()
	entry, err := url.Parse(c.Launch.URL)
	if err != nil {
		return result, err
	}
	status, err := c.Call("POST", "/api/session", map[string]string{"token": entry.Fragment}, nil)
	if err != nil || status != http.StatusOK {
		return result, usererror.Russian("Не удалось создать сессию входа в облачную среду.")
	}
	status, err = c.Call("GET", "/api/remote/manifest", nil, &result)
	if err != nil || status != http.StatusOK || !desktopclient.RemoteInstanceID.MatchString(result.InstanceID) {
		return RemoteEntry{}, usererror.Russian("Облачная служба не поддерживает этот протокол удалённого подключения.")
	}
	// The manifest lookup consumed the first ticket; issue another for the
	// connecting client's private transport with remote-desktop scope.
	var launch desktopclient.LaunchResponse
	status, err = c.Call("POST", "/api/launch", map[string]any{"token": c.Record.Token, "remote_desktop": true}, &launch)
	if err != nil || status != http.StatusOK {
		return RemoteEntry{}, usererror.Russian("Не удалось получить одноразовый адрес входа в облачную среду.")
	}
	u, err := url.Parse(launch.URL)
	if err != nil || u.Scheme+"://"+u.Host != c.Origin || u.Fragment == "" {
		return RemoteEntry{}, usererror.Russian("Недопустимый адрес входа в облачную среду.")
	}
	result.Ticket = u.Fragment
	return result, nil
}

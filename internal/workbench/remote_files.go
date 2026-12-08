package workbench

import (
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"net/http"
	"path/filepath"
)

type connectionTransport struct {
	base http.RoundTripper
	id   string
}

func (t connectionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	copy := r.Clone(r.Context())
	copy.Header.Set(connectionHeader, t.id)
	return t.base.RoundTrip(copy)
}

func (t connectionTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// A native picker captures the connection before the user selects a file.
// Matching it here prevents a slow picker from sending that file to a newly
// selected server. Native calls from old local builds may omit it only locally.
func (c *controllerClient) bindConnection(expected string) (ClientContext, error) {
	var current ClientContext
	status, err := c.call("GET", "/api/client/context", nil, &current)
	if err == nil && status == http.StatusNotFound && expected == "" {
		return ClientContext{Mode: "local", ConnectionID: "local"}, nil
	}
	if err != nil || status != http.StatusOK {
		return current, usererror.Russian("Не удалось проверить текущее подключение для передачи файлов.")
	}
	if current.DesktopGateway && (expected == "" || current.Mode == "none") {
		return current, usererror.Russian("Выберите рабочую среду и повторите файловую операцию.")
	}
	if current.Mode == "remote" && (expected == "" || current.State.State != "connected") {
		return current, usererror.Russian("Удалённое подключение недоступно. Подключитесь снова и выберите файлы.")
	}
	if expected != "" && expected != current.ConnectionID {
		return current, usererror.Russian("Подключение изменилось. Выберите файлы на текущем компьютере заново.")
	}
	c.connectionID = current.ConnectionID
	c.client.Transport = connectionTransport{base: c.client.Transport, id: current.ConnectionID}
	return current, nil
}

func clientDownloadProfile(profile string, current ClientContext) (string, error) {
	if current.Mode != "remote" {
		return profile, nil
	}
	if !remoteInstanceID.MatchString(current.InstanceID) {
		return "", usererror.Russian("Недопустимый идентификатор удалённого экземпляра.")
	}
	return filepath.Join(profile, "remote-downloads", current.InstanceID), nil
}

package workbench

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"sync"

	"github.com/Lee-xeo/Claude-Cage/internal/desktop"
	"github.com/Lee-xeo/Claude-Cage/internal/remotehost"
)

const connectionHeader = "X-Cage-Connection"

type remoteGateway struct {
	mu             sync.Mutex
	remote         bool
	clientOnly     bool
	clientShares   map[string]*clientProjectGrant
	pluginServices *remotePluginSessionServices
	approvalAsk    func(context.Context, string, string) (desktop.Scope, bool)
	uiApprovalAsk  func(context.Context, uiApprovalRequest) (desktop.Scope, bool)
	store          *remotehost.Store
	manager        *remotehost.Manager
	desktop        *desktopGateway
}

func newRemoteGateway(profile string) *remoteGateway {
	store := remotehost.NewStore(profile)
	return &remoteGateway{store: store, manager: remotehost.NewManager(store)}
}

func (g *remoteGateway) close() {
	if g.desktop != nil {
		g.desktop.close()
	}
	_ = g.manager.Close()
	g.drainClosedClientShares()
	g.closeRemotePluginServices()
}

func (g *remoteGateway) isRemote() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.remote
}

func (g *remoteGateway) setRemote(remote bool) {
	g.mu.Lock()
	g.remote = remote
	g.mu.Unlock()
}

type ClientContext struct {
	DesktopGateway  bool                       `json:"desktop_gateway,omitempty"`
	WindowOnly      bool                       `json:"window_only,omitempty"`
	Candidate       *desktopCandidate          `json:"candidate,omitempty"`
	ClientOnly      bool                       `json:"client_only"`
	Mode            string                     `json:"mode"`
	ClientPlatform  string                     `json:"client_platform"`
	ConnectionID    string                     `json:"connection_id"`
	State           remotehost.ConnectionState `json:"connection"`
	InstanceID      string                     `json:"instance_id,omitempty"`
	HostID          string                     `json:"host_id,omitempty"`
	HostFingerprint string                     `json:"host_fingerprint,omitempty"`
	ServerPlatform  string                     `json:"server_platform"`
	Name            string                     `json:"name,omitempty"`
}

func (g *remoteGateway) context() ClientContext {
	if g.desktop != nil {
		return g.desktop.context()
	}
	result := ClientContext{Mode: "local", ConnectionID: "local", ClientPlatform: runtime.GOOS, ServerPlatform: runtime.GOOS}
	result.ClientOnly = g.clientOnly
	result.State = g.manager.Snapshot()
	if !g.isRemote() {
		return result
	}
	result.Mode, result.ConnectionID = "remote", result.State.ConnectionID
	result.HostID, result.InstanceID = result.State.HostID, result.State.InstanceID
	result.ServerPlatform = "linux"
	if hosts, err := g.store.List(); err == nil {
		for _, host := range hosts {
			if host.ID == result.HostID {
				result.Name = host.Name
				result.ServerPlatform = host.Platform
				if host.HostKey != nil {
					result.HostFingerprint = host.HostKey.Fingerprint
				}
				break
			}
		}
	}
	if result.State.Manifest != nil {
		result.ServerPlatform = result.State.Manifest.Platform
	}
	return result
}

func (s *Server) clientRequest(w http.ResponseWriter, r *http.Request) {
	g := s.remote
	if g == nil {
		russianHTTPError(w, "Служба удалённых подключений недоступна.", 503)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/client/")
	if path == "ssh-config" {
		s.clientSSHConfig(w, r)
		return
	}
	if path == "browser-extensions" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		s.localBrowserExtensions(w, r)
		return
	}
	if path == "project-shares" || strings.HasPrefix(path, "project-shares/") {
		s.clientProjectShareRequest(w, r, path)
		return
	}
	if path == "plugins/sync" || path == "plugins/bridge" {
		s.clientPluginsRequest(w, r, path)
		return
	}
	if path == "commit" || path == "disconnect" || path == "local" {
		defer g.drainClosedClientShares()
		defer g.drainClosedRemotePluginServices()
	}
	if g.desktop != nil && g.desktop.handle(path, w, r) {
		return
	}
	switch {
	case r.Method == "GET" && path == "context":
		jsonReply(w, g.context())
	case r.Method == "GET" && path == "connection":
		jsonReply(w, g.context().State)
	case r.Method == "GET" && path == "hosts":
		hosts, err := g.store.List()
		if err != nil {
			requestError(w, err)
			return
		}
		jsonReply(w, map[string]any{"hosts": hosts})
	case (r.Method == "POST" && path == "hosts") || (r.Method == "PUT" && strings.HasPrefix(path, "hosts/")):
		var host remotehost.HostProfile
		if !readJSON(w, r, &host) {
			return
		}
		if r.Method == "PUT" {
			host.ID = strings.TrimPrefix(path, "hosts/")
		} else {
			host.ID = ""
		}
		if g.desktop != nil {
			g.desktop.change.Lock()
			defer g.desktop.change.Unlock()
		}
		if host.ID != "" && g.hostInUse(host.ID) {
			russianHTTPError(w, "Отключитесь от этого компьютера перед изменением настроек подключения.", 409)
			return
		}
		saved, err := g.store.Upsert(host)
		if err != nil {
			requestError(w, err)
			return
		}
		jsonReply(w, saved)
	case r.Method == "DELETE" && strings.HasPrefix(path, "hosts/"):
		id := strings.TrimPrefix(path, "hosts/")
		if g.desktop != nil {
			g.desktop.change.Lock()
			defer g.desktop.change.Unlock()
		}
		if g.hostInUse(id) {
			russianHTTPError(w, "Отключитесь от этого компьютера перед удалением настроек подключения.", 409)
			return
		}
		if err := g.store.Delete(id); err != nil {
			requestError(w, err)
			return
		}
		jsonReply(w, map[string]bool{"ok": true})
	case r.Method == "POST" && path == "connect":
		var input struct {
			HostID     string `json:"host_id"`
			Deploy     bool   `json:"deploy,omitempty"`
			Passphrase string `json:"passphrase"`
		}
		if !readJSON(w, r, &input) {
			return
		}
		secret := []byte(input.Passphrase)
		input.Passphrase = ""
		state, err := g.manager.Connect(input.HostID, remotehost.ConnectSecrets{Passphrase: secret, Deploy: input.Deploy})
		clear(secret)
		if err != nil {
			clear(secret)
			requestError(w, err)
			return
		}
		g.setRemote(true)
		w.WriteHeader(http.StatusAccepted)
		jsonReply(w, state)
	case r.Method == "POST" && (path == "disconnect" || path == "local"):
		if path == "local" && g.clientOnly {
			russianHTTPError(w, "Лёгкий клиент подключается только к удалённым средам.", 409)
			return
		}
		var input struct {
			ConnectionID string `json:"connection_id"`
		}
		if !readJSON(w, r, &input) {
			return
		}
		if err := g.manager.Disconnect(input.ConnectionID); err != nil {
			requestError(w, err)
			return
		}
		if path == "local" {
			g.setRemote(false)
		}
		jsonReply(w, g.context())
	default:
		http.NotFound(w, r)
	}
}

func (g *remoteGateway) hostInUse(id string) bool {
	c := g.context()
	inUse := func(state remotehost.ConnectionState) bool {
		return state.HostID == id && (state.State == "connecting" || state.State == "connected")
	}
	return inUse(c.State) || (c.Candidate != nil && inUse(c.Candidate.Connection))
}

func requestConnection(r *http.Request) string {
	if value := r.Header.Get(connectionHeader); value != "" {
		return value
	}
	return r.URL.Query().Get("connection")
}

// routeRemote runs after local Host/Origin/session authentication and before
// the local account gate. Only business API requests cross SSH: neither the
// remote server's scripts nor its bootstrap/update routes enter the client.
func (s *Server) routeRemote(w http.ResponseWriter, r *http.Request) bool {
	if s.remote == nil || !strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/client/") {
		s.clientRequest(w, r)
		return true
	}
	switch r.URL.Path {
	case "/api/session", "/api/launch", "/api/handoff":
		return false
	case "/api/remote/manifest":
		if s.remote.desktop != nil {
			http.NotFound(w, r)
			return true
		}
		return false
	}
	if r.URL.Path == "/api/diagnostics/events" {
		return false
	}
	var session *remotehost.Session
	remote := true
	var err error
	if desktop := s.remote.desktop; desktop != nil {
		session, remote, err = desktop.acquire(requestConnection(r))
	} else if !s.remote.isRemote() {
		if s.clientOnly && r.URL.Path != "/api/diagnostics/events" {
			russianHTTPError(w, "Сначала подключитесь к удалённому компьютеру.", 409)
			return true
		}
		if id := requestConnection(r); id != "" && id != "local" {
			russianHTTPError(w, "Подключение изменилось. Откройте рабочее пространство снова.", 409)
			return true
		}
		return false
	} else {
		session, err = s.remote.manager.Acquire(requestConnection(r))
	}
	// The local transport authenticates to its controller on behalf of the
	// gateway. Check the requesting window before forwarding that credential.
	if !remote && strings.HasPrefix(r.URL.Path, "/api/host-tools/approvals/") && r.URL.Path != "/api/host-tools/approvals/channel" && !s.approvalFromWindow(r) {
		russianHTTPError(w, "Обработайте запрос разрешения в локальном окне Cage.", http.StatusForbidden)
		return true
	}
	if remote && (r.URL.Path == "/api/projects/client-share" || r.URL.Path == "/api/host-tools/approvals/channel" || r.URL.Path == "/api/host-tools/approvals/events" || strings.HasPrefix(r.URL.Path, "/api/host-tools/approvals/") || r.URL.Path == "/api/host-tools/client-bridge") {
		http.NotFound(w, r)
		return true
	}
	if remote && r.Method == http.MethodPost && (r.URL.Path == "/api/host-tools" || r.URL.Path == "/api/host-tools/sync" || r.URL.Path == "/api/host-tools/drafts/install" || r.URL.Path == "/api/host-tools/drafts/discard") && !s.hasTrustedView(r) {
		russianHTTPError(w, "Управляйте удалёнными плагинами в локальном окне Cage.", http.StatusForbidden)
		return true
	}
	if r.URL.Path == "/api/agent-awake" && (remote || r.Method == http.MethodPost && !s.hasTrustedView(r)) {
		russianHTTPError(w, "Переключитесь на локальную среду Mac, чтобы настроить защиту агента от перехода в спящий режим.", http.StatusForbidden)
		return true
	}
	if remote && (r.URL.Path == "/api/environment/storage" || r.URL.Path == "/api/environment/storage/recover") {
		russianHTTPError(w, "Измените хранилище среды на компьютере, где находится виртуальная машина.", http.StatusForbidden)
		return true
	}
	if err != nil {
		russianHTTPError(w, "Подключение недоступно или изменилось. Выберите рабочую среду снова.", 409)
		return true
	}
	if remote && session != nil {
		s.remote.ensureRemotePluginServices(session, s.remote.context().Name, s.hostViewProfile())
	}
	if r.URL.Path == "/api/diagnostics/export" {
		if !s.diagnosticMu.TryLock() {
			russianHTTPError(w, "Уже экспортируется другой пакет диагностики. Подождите.", http.StatusConflict)
			return true
		}
		defer s.diagnosticMu.Unlock()
	}
	if remote && strings.HasPrefix(r.URL.Path, "/api/mobile/") {
		russianHTTPError(w, "Телефон подключается только к среде Cage на этом компьютере.", http.StatusForbidden)
		return true
	}
	if remote && (r.URL.Path == "/api/mobile-pair" || strings.HasPrefix(r.URL.Path, "/api/mobile-pair/")) {
		russianHTTPError(w, "Переключитесь на локальную среду этого компьютера, чтобы управлять сопряжением с телефоном.", http.StatusForbidden)
		return true
	}
	if remote && r.Method == "GET" && r.URL.Path == "/api/browser/files/saved" {
		profile, err := clientDownloadProfile(s.profile, ClientContext{Mode: "remote", InstanceID: session.Ref.InstanceID})
		if err != nil {
			requestError(w, err)
			return true
		}
		serveSavedDownloads(w, profile)
		return true
	}
	target, err := url.Parse(session.Origin)
	if err != nil {
		russianHTTPError(w, "Недопустимая точка удалённого подключения.", 502)
		return true
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(session.Context, cancel)
	defer func() { stop(); cancel() }()
	proxy := &httputil.ReverseProxy{
		Transport:     session.Transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			p.Out.Host = target.Host
			p.Out.Header.Del(connectionHeader)
			query := p.Out.URL.Query()
			query.Del("connection")
			p.Out.URL.RawQuery = query.Encode()
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del("Set-Cookie")
			response.Header.Del("Content-Security-Policy")
			response.Header.Del("Access-Control-Allow-Origin")
			response.Header.Set("X-Content-Type-Options", "nosniff")
			if response.StatusCode == http.StatusOK && response.Request.URL.Path == "/api/diagnostics/export" && strings.HasPrefix(response.Header.Get("Content-Type"), "application/zip") {
				return s.addDesktopDiagnosticResponse(response)
			}
			if response.StatusCode >= 300 && response.StatusCode < 400 {
				return errors.New("remote redirects are refused")
			}
			if downloadID := strings.TrimSuffix(strings.TrimPrefix(response.Request.URL.Path, "/api/browser/files/downloads/"), "/content"); strings.HasSuffix(response.Request.URL.Path, "/content") && browserFileID.MatchString(downloadID) {
				name := "download"
				_, parameters, err := mime.ParseMediaType(response.Header.Get("Content-Disposition"))
				if err == nil && browserDownloadName(parameters["filename"]) {
					name = parameters["filename"]
				}
				response.Header.Set("Content-Type", "application/octet-stream")
				response.Header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
				return nil
			}
			if response.StatusCode != http.StatusSwitchingProtocols && response.StatusCode != http.StatusNoContent {
				contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
				if err != nil {
					return errors.New("remote response has no supported content type")
				}
				switch contentType {
				case "application/json", "text/plain", "text/event-stream", "application/octet-stream", "application/zip", "image/png", "image/jpeg", "image/webp":
				case "image/svg+xml":
					if r.Method != http.MethodGet || r.URL.Path != hostPluginIconPath || response.StatusCode != http.StatusOK {
						return errors.New("remote SVG is only allowed for plugin icons")
					}
					// The gateway strips upstream policies. Apply our own sandbox to the icon.
					response.Header.Set("Content-Security-Policy", hostPluginIconCSP)
				default:
					return errors.New("remote active content is refused")
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			russianHTTPError(w, "Удалённое подключение прервано. После повторного подключения проверьте состояние отправленных операций.", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
	return true
}

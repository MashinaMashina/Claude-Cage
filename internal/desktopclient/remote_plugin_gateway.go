package desktopclient

import (
	"context"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/desktop"
	"github.com/Lee-xeo/Claude-Cage/internal/hostbridge"
	"github.com/Lee-xeo/Claude-Cage/internal/remotehost"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type remotePluginSessionServices struct {
	session        *remotehost.Session
	hostName       string
	approvalCancel context.CancelFunc
	approvalDone   chan struct{}
	syncer         *clientPluginSyncRunner
	bridge         *clientPluginBridgeManager
}

// The lightweight client never reuses or records persistent plugin grants.
// Only the trusted window may answer, and a missing window means deny.
func (g *Gateway) newRemotePluginSessionServices(session *remotehost.Session, hostName, profileDir string) *remotePluginSessionServices {
	ask, uiAsk := g.approvalAsk, g.UIApprovalAsk
	if g.ClientOnly {
		ask = func(context.Context, string, string) (desktop.Scope, bool) { return desktop.Deny, true }
		window := uiAsk
		uiAsk = func(ctx context.Context, req UIApprovalRequest) (desktop.Scope, bool) {
			req.ForceAsk = true
			if window != nil {
				if scope, answered := window(ctx, req); answered && scope == desktop.Once {
					return desktop.Once, true
				}
			}
			return desktop.Deny, true
		}
	}
	bridge := NewClientPluginBridgeManager(session, hostName, profileDir, ask)
	if g.ClientOnly {
		bridge.grants = nil
	}
	bridge.uiAsk = uiAsk
	svc := &remotePluginSessionServices{
		session:  session,
		hostName: hostName,
		syncer:   NewClientPluginSyncRunner(session, filepath.Join(profileDir, "plugins")),
		bridge:   bridge,
	}
	if session.Manifest.Capabilities["remote_approvals"] {
		ctx, cancel := context.WithCancel(session.Context)
		done := make(chan struct{})
		svc.approvalCancel = cancel
		svc.approvalDone = done
		go func() {
			defer close(done)
			RunRemoteApprovalClientWithUI(ctx, session, hostName, ask, uiAsk)
		}()
	}
	return svc
}

func (svc *remotePluginSessionServices) close() {
	if svc == nil {
		return
	}
	if svc.approvalCancel != nil {
		svc.approvalCancel()
	}
	if svc.syncer != nil {
		svc.syncer.Close()
	}
	if svc.bridge != nil {
		svc.bridge.Close()
	}
	if svc.approvalDone != nil {
		<-svc.approvalDone
	}
}

func (g *Gateway) ensureRemotePluginServices(session *remotehost.Session, hostName, profileDir string) *remotePluginSessionServices {
	if session == nil {
		return nil
	}
	g.mu.Lock()
	if g.pluginServices != nil && g.pluginServices.session == session && session.Context.Err() == nil {
		svc := g.pluginServices
		g.mu.Unlock()
		return svc
	}
	old := g.pluginServices
	svc := g.newRemotePluginSessionServices(session, hostName, profileDir)
	g.pluginServices = svc
	g.mu.Unlock()
	if old != nil {
		go old.close()
	}
	return svc
}

func (g *Gateway) closeRemotePluginServices() {
	g.mu.Lock()
	old := g.pluginServices
	g.pluginServices = nil
	g.mu.Unlock()
	if old != nil {
		old.close()
	}
}

func (g *Gateway) drainClosedRemotePluginServices() {
	g.mu.Lock()
	var old *remotePluginSessionServices
	if g.pluginServices != nil && g.pluginServices.session.Context.Err() != nil {
		old = g.pluginServices
		g.pluginServices = nil
	}
	g.mu.Unlock()
	if old != nil {
		old.close()
	}
}

func (s *Endpoint) activeRemotePluginSession(connectionID string) (*remotehost.Session, string, error) {
	g := s.Remote
	if g == nil {
		return nil, "", usererror.Russian("Служба удалённых подключений недоступна.")
	}
	session, err := g.clientShareSession(connectionID)
	if err != nil {
		return nil, "", err
	}
	ctx := g.Context()
	return session, ctx.Name, nil
}

// clientPluginsRequest handles local client endpoints for remote plugin sync
// status/triggers and reverse-bridged local host plugins.
func (s *Endpoint) clientPluginsRequest(w http.ResponseWriter, r *http.Request, path string) {
	session, hostName, err := s.activeRemotePluginSession(RequestConnection(r))
	if err != nil {
		RussianHTTPError(w, "Рабочая среда изменилась. Выберите удалённый компьютер снова.", http.StatusConflict)
		return
	}
	svc := s.Remote.ensureRemotePluginServices(session, hostName, s.HostViewProfile())
	switch {
	case path == "plugins/sync" && r.Method == http.MethodGet:
		JSONReply(w, svc.syncer.Snapshot())
	case path == "plugins/sync" && r.Method == http.MethodPost:
		if !s.HasTrustedView(r) {
			RussianHTTPError(w, "Синхронизируйте плагины в локальном окне Cage.", http.StatusForbidden)
			return
		}
		svc.syncer.requestSync()
		JSONReply(w, svc.syncer.Snapshot())
	case path == "plugins/bridge" && r.Method == http.MethodGet:
		JSONReply(w, svc.bridge.snapshot())
	case path == "plugins/bridge" && r.Method == http.MethodPost:
		if !s.HasTrustedView(r) {
			RussianHTTPError(w, "Откройте общий доступ к локальным плагинам в локальном окне Cage.", http.StatusForbidden)
			return
		}
		var in struct {
			Plugin string `json:"plugin"`
			Shared bool   `json:"shared"`
		}
		if !ReadJSON(w, r, &in, 8<<10) {
			return
		}
		status, err := svc.bridge.SetShared(r.Context(), in.Plugin, in.Shared)
		if err != nil {
			RequestError(w, err)
			return
		}
		JSONReply(w, status)
	default:
		http.NotFound(w, r)
	}
}

// routeRemotePluginView proxies /plugin-views/<plugin>/<key>/<view>/<rest> from
// the currently active remote host and enforces strict client-side CSP and
// iframe sandboxing so remote headers can never weaken the frame boundary.
func (s *Endpoint) RouteRemotePluginView(w http.ResponseWriter, r *http.Request) bool {
	if s.Remote == nil {
		return false
	}
	var session *remotehost.Session
	var remote bool
	if desktop := s.Remote.Desktop; desktop != nil {
		ctx := desktop.Context()
		if ctx.Mode != "remote" {
			return false
		}
		var err error
		session, remote, err = desktop.acquire(ctx.ConnectionID)
		if err != nil || !remote || session == nil {
			http.NotFound(w, r)
			return true
		}
	} else {
		if !s.Remote.IsRemote() {
			return false
		}
		ctx := s.Remote.Context()
		var err error
		session, err = s.Remote.Manager.Acquire(ctx.ConnectionID)
		if err != nil || session == nil {
			http.NotFound(w, r)
			return true
		}
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return true
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, HostViewPrefix), "/", 4)
	if len(parts) != 4 {
		http.NotFound(w, r)
		return true
	}
	plugin, key, viewID, rest := parts[0], parts[1], parts[2], parts[3]
	if !hostbridge.ValidPluginName(plugin) || len(key) != 32 || viewID == "" || strings.ContainsAny(viewID, "/\\") {
		http.NotFound(w, r)
		return true
	}
	if rest != "" && (rest != path.Clean(rest) || rest == ".." || strings.HasPrefix(rest, "../") || path.IsAbs(rest) || strings.Contains(rest, "\\")) {
		http.NotFound(w, r)
		return true
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	stop := context.AfterFunc(session.Context, cancel)
	defer stop()

	upstreamReq, err := http.NewRequestWithContext(reqCtx, r.Method, session.Origin+r.URL.Path, nil)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	res, err := session.Transport.RoundTrip(upstreamReq)
	if err != nil {
		RussianHTTPError(w, "Не удалось прочитать страницу удалённого плагина.", http.StatusBadGateway)
		return true
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		http.NotFound(w, r)
		return true
	}
	var data []byte
	if r.Method == http.MethodGet {
		data, err = io.ReadAll(io.LimitReader(res.Body, HostViewFileLimit+1))
		if err != nil || len(data) > HostViewFileLimit {
			RussianHTTPError(w, "Ресурс страницы удалённого плагина недействителен или слишком велик.", http.StatusBadGateway)
			return true
		}
	}

	kind := "text/html; charset=utf-8"
	if rest != "" {
		kind = HostViewTypes[strings.ToLower(path.Ext(rest))]
		if kind == "" {
			kind = "application/octet-stream"
		}
	}
	own := s.Origin + HostViewPrefix + plugin + "/"
	header := w.Header()
	header.Del("X-Frame-Options")
	header.Set("Content-Security-Policy", "default-src 'none'; script-src "+own+"; style-src "+own+" 'unsafe-inline'; img-src "+own+
		" data:; font-src "+own+"; connect-src 'none'; frame-src 'none'; worker-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors "+s.Origin+
		"; sandbox allow-scripts")
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Content-Type", kind)
	if r.Method == http.MethodGet {
		header.Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}
	return true
}

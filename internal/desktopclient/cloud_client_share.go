package desktopclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/lima-vm/sshocker/pkg/reversesshfs"

	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/internal/remotehost"
	"github.com/Lee-xeo/Claude-Cage/internal/storagepath"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type clientProjectGrant struct {
	ClientProjectShare
	session *remotehost.Session
	cancel  context.CancelFunc
	done    chan struct{}
	ready   bool // protected by remoteGateway.mu
}

func (g *Gateway) clientShareSession(id string) (*remotehost.Session, error) {
	if g.Desktop != nil {
		session, remote, err := g.Desktop.acquire(id)
		if err != nil || !remote {
			return nil, ErrViewChanged
		}
		return session, nil
	}
	if !g.IsRemote() {
		return nil, ErrViewChanged
	}
	return g.Manager.Acquire(id)
}

// A completed disconnect or view switch must not leave SFTP requests from
// the old view running against a descriptor on this machine.
func (g *Gateway) DrainClosedClientShares() {
	var draining []*clientProjectGrant
	g.mu.Lock()
	for _, grant := range g.ClientShares {
		if grant.session.Context.Err() != nil {
			draining = append(draining, grant)
		}
	}
	g.mu.Unlock()
	for _, grant := range draining {
		grant.cancel()
		<-grant.done
	}
}

func (s *Endpoint) clientProjectShareRequest(w http.ResponseWriter, r *http.Request, path string) {
	g := s.Remote
	session, err := g.clientShareSession(r.Header.Get(ConnectionHeader))
	if err != nil {
		RussianHTTPError(w, "Рабочая среда изменилась. Выберите проект снова.", http.StatusConflict)
		return
	}
	if !session.Manifest.Capabilities["client_project_share"] {
		RussianHTTPError(w, "Этот облачный экземпляр Cage пока не поддерживает общий доступ к локальным проектам.", http.StatusConflict)
		return
	}
	switch {
	case path == "project-shares" && r.Method == http.MethodGet:
		shares := []ClientProjectShare{}
		g.mu.Lock()
		for _, entry := range g.ClientShares {
			if entry.session == session && entry.ready {
				shares = append(shares, entry.ClientProjectShare)
			}
		}
		g.mu.Unlock()
		sort.Slice(shares, func(i, j int) bool { return shares[i].Path < shares[j].Path })
		JSONReply(w, map[string]any{"shares": shares})
	case path == "project-shares" && r.Method == http.MethodPost:
		var in ClientShareRequest
		if !ReadJSON(w, r, &in, 16<<10) {
			return
		}
		if !EqualSecret(in.Token, s.Token) {
			RussianHTTPError(w, "Воспользуйтесь окном выбора папки в локальном Cage, чтобы предоставить доступ.", http.StatusForbidden)
			return
		}
		if in.Readonly == nil {
			RussianHTTPError(w, "Выберите права общего доступа.", http.StatusBadRequest)
			return
		}
		item, err := s.createClientProjectShare(r.Context(), session, in.Path, *in.Readonly)
		if err != nil {
			RequestError(w, err)
			return
		}
		JSONReply(w, item)
	case strings.HasPrefix(path, "project-shares/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "project-shares/")
		g.mu.Lock()
		grant := g.ClientShares[id]
		g.mu.Unlock()
		if grant == nil || grant.session != session {
			http.NotFound(w, r)
			return
		}
		grant.cancel()
		<-grant.done
		JSONReply(w, map[string]bool{"ok": true})
	default:
		http.NotFound(w, r)
	}
}

func (s *Endpoint) ClientProjectRoot(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", usererror.Russian("Выберите абсолютный путь к локальному проекту.")
	}
	profile := s.Profile
	if s.DesktopEntry {
		profile = filepath.Dir(profile)
	}
	root, err := ValidateWorkspace(path, profile)
	if err != nil {
		return "", err
	}
	var private []string
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(root, `\\`) {
			return "", usererror.Russian("Выберите каталог проекта на локальном диске.")
		}
		for _, key := range []string{"SystemRoot", "ProgramData", "ProgramFiles", "ProgramFiles(x86)"} {
			if p := os.Getenv(key); p != "" {
				private = append(private, p)
			}
		}
	} else {
		private = []string{"/proc", "/sys", "/dev", "/etc", "/boot", "/run", "/bin", "/sbin", "/usr/bin", "/usr/sbin", "/System", "/Library", "/Applications"}
	}
	for _, p := range private {
		if storagepath.Overlap(root, p) {
			return "", usererror.Russian("Системный каталог нельзя открыть для общего доступа.")
		}
		real, err := paths.Resolve(p)
		if err == nil && storagepath.Overlap(root, real) {
			return "", usererror.Russian("Системный каталог нельзя открыть для общего доступа.")
		}
	}
	return root, nil
}

func (s *Endpoint) createClientProjectShare(request context.Context, session *remotehost.Session, path string, readonly bool) (ClientProjectShare, error) {
	var empty ClientProjectShare
	// On Windows SameFile may lazily resolve an identity returned by os.Stat.
	// Keep a directory handle until the restricted service has pinned it too.
	picked, err := os.OpenRoot(path)
	if err != nil {
		return empty, usererror.Russian("Каталог локального проекта недоступен.")
	}
	defer picked.Close()
	dir, err := picked.Open(".")
	if err != nil {
		return empty, usererror.Russian("Не удалось проверить идентичность локального каталога.")
	}
	defer dir.Close()
	identity, err := dir.Stat()
	if err != nil || !identity.IsDir() {
		return empty, usererror.Russian("Каталог локального проекта недоступен.")
	}
	root, err := s.ClientProjectRoot(path)
	if err != nil {
		return empty, err
	}
	files, err := reversesshfs.OpenCloudShare(root, readonly)
	if err != nil {
		return empty, err
	}
	if !files.MatchesRoot(identity) {
		files.Close()
		return empty, usererror.Russian("Выбранный каталог изменился. Выберите его снова.")
	}
	ctx, cancel := context.WithCancel(session.Context)
	id := RandomToken()[:32]
	view := ClientProjectShare{ID: id, Path: root, GuestPath: ClientMountRoot + "/" + id, Readonly: readonly}
	entry := &clientProjectGrant{ClientProjectShare: view, session: session, cancel: cancel, done: make(chan struct{})}
	g := s.Remote
	g.mu.Lock()
	if ctx.Err() != nil || request.Err() != nil {
		g.mu.Unlock()
		cancel()
		files.Close()
		return empty, ErrViewChanged
	}
	for _, active := range g.ClientShares {
		if (!readonly || !active.Readonly) && storagepath.Overlap(active.Path, root) {
			g.mu.Unlock()
			cancel()
			files.Close()
			return empty, usererror.Russian("Этот каталог пересекается с существующим общим каталогом. Закройте прежний общий доступ перед выдачей прав чтения и записи.")
		}
		if active.session == session && paths.Equal(active.Path, root) {
			g.mu.Unlock()
			cancel()
			files.Close()
			return empty, usererror.Russian("Каталог уже открыт для общего доступа. Закройте доступ перед изменением разрешений.")
		}
	}
	if len(g.ClientShares) >= 16 {
		g.mu.Unlock()
		cancel()
		files.Close()
		return empty, usererror.Russian("Достигнут предел проектов, открытых для общего доступа одновременно.")
	}
	if g.ClientShares == nil {
		g.ClientShares = make(map[string]*clientProjectGrant)
	}
	g.ClientShares[id] = entry
	g.mu.Unlock()
	endpoint := session.Origin + "/api/projects/client-share?id=" + id
	upgraded := make(chan struct{})
	go func() {
		defer func() {
			cancel()
			files.Close()
			g.mu.Lock()
			delete(g.ClientShares, id)
			close(entry.done)
			g.mu.Unlock()
		}()
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
		if err != nil {
			return
		}
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "cage-sftp-v1")
		res, err := session.Transport.RoundTrip(req)
		if err != nil {
			return
		}
		defer res.Body.Close()
		stream, ok := res.Body.(io.ReadWriteCloser)
		if res.StatusCode != http.StatusSwitchingProtocols || !ok || !strings.EqualFold(res.Header.Get("Upgrade"), "cage-sftp-v1") {
			return
		}
		stop := context.AfterFunc(ctx, func() { stream.Close() })
		defer stop()
		close(upgraded)
		_ = files.Serve(stream)
	}()
	// The grant follows the session once creation is acknowledged. Until
	// then the picker closing, disconnect or deadline rolls it back.
	startup, finish := context.WithTimeout(request, 25*time.Second)
	defer finish()
	stop := context.AfterFunc(startup, cancel)
	defer stop()
	failed := func() (ClientProjectShare, error) {
		cancel()
		<-entry.done
		return empty, usererror.Russian("Облачная среда не подтвердила подключение проекта. Убедитесь, что Cage разблокирован и среда запущена.")
	}
	select {
	case <-upgraded:
	case <-ctx.Done():
		return failed()
	case <-startup.Done():
		return failed()
	}
	for {
		if ctx.Err() != nil {
			return failed()
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
		res, err := session.Transport.RoundTrip(req)
		if err != nil {
			return failed()
		}
		ready := false
		if res.StatusCode == http.StatusOK {
			var state struct {
				Workspace string `json:"workspace"`
			}
			ready = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&state) == nil && state.Workspace == view.GuestPath
		}
		res.Body.Close()
		if ready {
			if !stop() || startup.Err() != nil {
				return failed()
			}
			g.mu.Lock()
			if g.ClientShares[id] != entry || ctx.Err() != nil {
				g.mu.Unlock()
				return failed()
			}
			entry.ready = true
			g.mu.Unlock()
			return view, nil
		}
		if res.StatusCode != http.StatusConflict {
			return failed()
		}
		select {
		case <-ctx.Done():
			return failed()
		case <-time.After(180 * time.Millisecond):
		}
	}
}

// This namespace exists only in the Linux guest. Never resolve its paths on
// the server host or persist them as grants across connections.
const ClientMountRoot = "/run/client-projects"

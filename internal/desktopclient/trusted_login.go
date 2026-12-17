package desktopclient

import (
	"net/http"
)

func (s *Endpoint) HasTrustedView(r *http.Request) bool {
	c, err := r.Cookie(s.CookieName() + "-desktop")
	return err == nil && EqualSecret(c.Value, TrustedViewProof(s.Token))
}

func (s *Endpoint) HasRemoteDesktopView(r *http.Request) bool {
	c, err := r.Cookie(s.CookieName() + "-remote-desktop")
	return err == nil && EqualSecret(c.Value, RemoteDesktopProof(s.Token))
}

// hasPluginControlView reports whether r comes from the local desktop window or
// an SSH-authenticated desktop client gateway.
func (s *Endpoint) HasPluginControlView(r *http.Request) bool {
	return s.HasTrustedView(r) || s.HasRemoteDesktopView(r)
}

type TrustedLoginRequest struct {
	Action       string `json:"action"`
	ConnectionID string `json:"connection_id,omitempty"`
	Token        string `json:"token,omitempty"`
	InstanceID   string `json:"instance_id,omitempty"`
	Password     string `json:"password,omitempty"`
}

// Domain errors travel as data through the authenticated launcher client, which
// deliberately discards HTTP error bodies. Neither credential reaches the web UI.
type TrustedLoginReply struct {
	Error string `json:"error,omitempty"`
}

func (d *DesktopGateway) trustedLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		RussianHTTPError(w, "Требуется запрос POST.", 405)
		return
	}
	var in TrustedLoginRequest
	if !ReadJSON(w, r, &in) {
		return
	}
	d.change.Lock()
	defer d.change.Unlock()
	session, remote, err := d.acquire(in.ConnectionID)
	local, ok := d.local.(interface{ OpenLocalController() (*Controller, error) })
	if err != nil || remote || !ok {
		RussianHTTPError(w, "Вернитесь в локальное рабочее пространство.", 409)
		return
	}
	c, err := local.OpenLocalController()
	if err != nil {
		RussianHTTPError(w, "Не удалось подключиться к локальному бэкенду.", 503)
		return
	}
	defer c.Close()
	if c.Origin != session.Origin {
		RussianHTTPError(w, "Локальный бэкенд изменился.", 409)
		return
	}
	in.Token, in.InstanceID = c.Record.Token, session.Manifest.InstanceID
	var reply TrustedLoginReply
	status, err := c.CallContext(r.Context(), "POST", "/api/desktop-local/trusted-login", in, &reply)
	if err != nil || status != http.StatusOK {
		RussianHTTPError(w, "Локальный бэкенд не принял запрос входа. Убедитесь, что Cage обновлён.", 409)
		return
	}
	if reply.Error != "" {
		http.Error(w, reply.Error, 409)
		return
	}
	JSONReply(w, map[string]bool{"ok": true})
}

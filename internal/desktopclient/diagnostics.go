package desktopclient

import (
	"bytes"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

// ClientDiagnosticProfile keeps the standalone controller's logs and
// retention separate, even when an explicit path points at a full profile.
func ClientDiagnosticProfile(profile string) string {
	return filepath.Join(profile, "connection-service")
}

func (s *Endpoint) diagnosticProfile() string {
	if s.ClientOnly {
		return ClientDiagnosticProfile(s.Profile)
	}
	return s.Profile
}

func (s *Endpoint) DiagnosticEvent(w http.ResponseWriter, r *http.Request) {
	if !s.diagnosticReports.Admit(60, time.Minute, time.Now()) {
		RussianHTTPError(w, "Диагностические отчёты отправляются слишком часто.", http.StatusTooManyRequests)
		return
	}

	var event struct {
		Source  string `json:"source"`
		Level   string `json:"level"`
		Message string `json:"message"`
	}
	if !ReadJSON(w, r, &event, 32<<10) {
		return
	}
	if event.Source != "frontend" && event.Source != "react" {
		RussianHTTPError(w, "Недопустимый источник журнала.", 400)
		return
	}
	if err := diagnostics.New(s.diagnosticProfile()).Record(event.Level, event.Source, event.Message); err != nil {
		RussianHTTPError(w, "Не удалось записать диагностический журнал.", 503)
		return
	}
	JSONReply(w, map[string]bool{"ok": true})
}

func (s *Endpoint) AddDesktopDiagnosticResponse(response *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxDiagnosticBundle+1))
	response.Body.Close()
	if err != nil {
		return err
	}
	if int64(len(data)) > MaxDiagnosticBundle {
		return usererror.Russian("Пакет диагностики превышает допустимый размер.")
	}
	data, err = DiagnosticBundleWithDesktop(data, s.diagnosticProfile())
	if err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	response.ContentLength = int64(len(data))
	response.Header.Set("Content-Length", strconv.Itoa(len(data)))
	return nil
}

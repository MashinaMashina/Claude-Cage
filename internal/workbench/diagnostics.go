package workbench

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

func (s *Server) diagnosticStatus(w http.ResponseWriter, r *http.Request) {
	info, err := diagnostics.New(s.profile).Info()
	if err != nil {
		russianRequestError(w, "Не удалось прочитать диагностический журнал. Проверьте права доступа и свободное место на диске.")
		return
	}
	jsonReply(w, info)
}
func (s *Server) diagnosticEvent(w http.ResponseWriter, r *http.Request) {
	if !s.diagnosticReports.admit(60, time.Minute, time.Now()) {
		russianHTTPError(w, "Диагностические отчёты отправляются слишком часто.", http.StatusTooManyRequests)
		return
	}

	var event struct {
		Source  string `json:"source"`
		Level   string `json:"level"`
		Message string `json:"message"`
	}
	if !readJSON(w, r, &event, 32<<10) {
		return
	}
	if event.Source != "frontend" && event.Source != "react" {
		russianHTTPError(w, "Недопустимый источник журнала.", 400)
		return
	}
	if err := diagnostics.New(s.profile).Record(event.Level, event.Source, event.Message); err != nil {
		russianHTTPError(w, "Не удалось записать диагностический журнал.", 503)
		return
	}
	jsonReply(w, map[string]bool{"ok": true})
}
func (s *Server) diagnosticExport(w http.ResponseWriter, r *http.Request) {
	if !s.diagnosticMu.TryLock() {
		russianHTTPError(w, "Уже экспортируется другой пакет диагностики. Подождите.", 409)
		return
	}
	defer s.diagnosticMu.Unlock()
	guestState := "environment unavailable"
	var guest []byte
	if s.storageRecoveryStatus().Required {
		guestState = "environment storage recovery pending"
	} else if s.vmRunning() {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		var err error
		guest, err = s.guest(ctx, `sudo python3 - <<'CAGE_DIAGNOSTIC_JOURNAL'
import subprocess, sys
# Services log to their own namespace; earlier versions used a former name
# whose entries remain readable until they expire.
data = b''
for namespace in ('cage', 'services'):
    result = subprocess.run(['journalctl','--namespace='+namespace,'--no-pager','-o','short-iso','-n','150','--since','14 days ago'], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=5)
    if result.returncode == 0:
        data += result.stdout
if len(data) > 49152:
    data = data[-49152:]
    data = data.partition(b'\n')[2]
sys.stdout.buffer.write(data)
CAGE_DIAGNOSTIC_JOURNAL`)
		if err != nil {
			guest = nil
			guestState = "guest collection failed"
		} else {
			guestState = "collected recent service lines (max 48 KiB)"
		}
	}
	var bundle bytes.Buffer
	if err := diagnostics.New(s.profile).Export(&bundle, version.Version, guest, guestState); err != nil {
		russianRequestError(w, "Не удалось создать пакет диагностики. Проверьте права доступа и свободное место на диске.")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="cage-diagnostics.zip"`)
	_, _ = w.Write(bundle.Bytes())
}

// ExportDiagnostics works without a running controller. A reachable
// controller authenticates through the native launch ticket; offline recovery
// exports host logs only. No raw configuration is exported.
func ExportDiagnostics(configPath, destination string) error {
	return ExportDiagnosticsForConnection(configPath, "", destination)
}

func ExportDiagnosticsForConnection(configPath, connectionID, destination string) error {
	return exportDiagnostics(configPath, connectionID, destination, false)
}

// ExportAgentDiagnostics pins the owning local workload and uses its native
// launcher proof. The output is exclusive even if another writer races it.
func ExportAgentDiagnostics(configPath, destination string) error {
	return exportDiagnostics(configPath, "local", destination, true)
}

func exportDiagnostics(configPath, connectionID, destination string, agentLocal bool) error {
	if !filepath.IsAbs(destination) {
		return usererror.Russian("Выберите абсолютный путь для сохранения на этом компьютере.")
	}
	profile := filepath.Dir(configPath)
	store := diagnostics.New(profile)
	dir := filepath.Dir(destination)
	f, err := os.CreateTemp(dir, ".cage-diagnostics-*.zip")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if err = host.ProtectFile(temp); err != nil {
		f.Close()
		return err
	}
	export := func() error {
		var c *controllerClient
		var e error
		if agentLocal {
			c, e = agentConnect(context.Background(), configPath)
		} else {
			c, e = connectController(profile)
		}
		if e != nil {
			if connectionID != "" && connectionID != "local" {
				return usererror.Russian("Удалённое подключение недоступно. Экспорт облачного пакета диагностики невозможен.")
			}
			if e := store.ImportLegacy(profile); e != nil {
				return e
			}
			return store.Export(f, version.Version, nil, "controller unavailable or invalid; host logs only")
		}
		defer c.close()
		if !agentLocal {
			parsed, e := url.Parse(c.launch.URL)
			if e != nil {
				return e
			}
			ticket := parsed.Fragment
			code, e := c.call("POST", "/api/session", map[string]string{"token": ticket}, nil)
			if e != nil || code != 200 {
				return usererror.Russian("Не удалось создать сессию экспорта диагностики. Откройте Cage снова.")
			}
			if _, err := c.bindConnection(connectionID); err != nil {
				return err
			}
		}
		c.client.Timeout = 30 * time.Second
		req, _ := http.NewRequest("GET", c.origin+"/api/diagnostics/export", nil)
		if agentLocal {
			req.Header.Set(connectionHeader, "local")
		}
		response, e := c.client.Do(req)
		if e != nil {
			return e
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return usererror.Russian("Экспорт пакета диагностики не завершился. Откройте Cage снова и повторите попытку.")
		}
		if response.Header.Get("Content-Type") != "application/zip" {
			return usererror.Russian("Этот бэкенд ещё не поддерживает экспорт диагностики. Перезапустите приложение.")
		}
		n, e := io.Copy(f, io.LimitReader(response.Body, (MaxDiagnosticBundle+1)))
		if n > MaxDiagnosticBundle {
			return usererror.Russian("Пакет диагностики превышает допустимый размер.")
		}
		return e
	}
	err = export()
	if err == nil {
		err = addDesktopDiagnosticFile(f, profile)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	archive, err := zip.OpenReader(temp)
	if err != nil {
		return usererror.Russian("Пакет диагностики сформирован не полностью. Экспортируйте его снова.")
	}
	_ = archive.Close()
	if agentLocal {
		return os.Link(temp, destination)
	}
	// Never follow a destination symlink or replace a directory.
	if st, e := os.Lstat(destination); e == nil && !st.Mode().IsRegular() {
		return usererror.Russian("Выберите обычный файл для сохранения.")
	}
	return os.Rename(temp, destination)
}

// Two independently bounded 40 MiB stores plus guest logs and ZIP metadata.
const MaxDiagnosticBundle int64 = 96 << 20

// Preserve streaming and WebSocket behavior while observing error statuses.
type diagnosticResponse struct {
	http.ResponseWriter
	status int
}

func (w *diagnosticResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *diagnosticResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *diagnosticResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(b)
}
func (w *diagnosticResponse) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func (w *diagnosticResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

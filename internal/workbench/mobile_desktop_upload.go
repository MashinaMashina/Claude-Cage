package workbench

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
)

const (
	maxMobileDesktopUploads      = 4
	mobileDesktopUploadChunkSize = 44 << 10
	mobileDesktopUploadMaxChunk  = 48 << 10
)

type mobileDesktopUpload struct {
	id           string
	transfer     string
	tempPath     string
	file         *os.File
	expectedSize int64
	written      int64
	created      time.Time
}

type mobileDesktopUploadRequest struct {
	Op       string `json:"op"`
	UploadID string `json:"upload_id,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Offset   int64  `json:"offset,omitempty"`
	Data     string `json:"data,omitempty"`
}

func (s *Server) desktopUploadGuestFiles(ctx context.Context, method, path string, body io.Reader, name string) (map[string]any, error) {
	if s.mobileDesktopGuestFiles != nil {
		return s.mobileDesktopGuestFiles(ctx, method, path, body, name)
	}
	return s.guestFiles(ctx, "desktop", method, path, body, name)
}

func (s *Server) cancelDesktopUploadTransfer(transfer string) {
	if !desktopclient.BrowserFileID.MatchString(transfer) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"id": transfer})
	_, _ = s.desktopUploadGuestFiles(ctx, http.MethodPost, "/cancel", bytes.NewReader(body), "")
}

func (u *mobileDesktopUpload) closeAndRemove() {
	if u.file != nil {
		_ = u.file.Close()
		u.file = nil
	}
	if u.tempPath != "" {
		_ = os.Remove(u.tempPath)
		u.tempPath = ""
	}
}

func (s *Server) cleanupMobileDesktopUploads(b *phoneSurfaceSession) {
	if b == nil || len(b.uploads) == 0 {
		return
	}
	for id, up := range b.uploads {
		delete(b.uploads, id)
		up.closeAndRemove()
		s.cancelDesktopUploadTransfer(up.transfer)
	}
}

func (s *Server) serveMobileDesktopUpload(w http.ResponseWriter, r *http.Request) {
	p := &s.phones
	p.mu.Lock()
	slot := p.matchPhoneLocked(r)
	var state *phoneSurfaceState
	var room context.Context
	if slot != nil {
		state = p.surfaceForSlot(phoneDesktop, slot)
		room = slot.roomCtx
	}
	p.mu.Unlock()
	if slot == nil {
		russianHTTPError(w, "Сначала подключитесь к компьютеру по QR-коду или коду сопряжения в Cage, затем добавьте изображение.", http.StatusForbidden)
		return
	}
	epoch, _ := r.Context().Value(accountEpochKey{}).(context.Context)
	if epoch == nil || epoch.Err() != nil {
		http.Error(w, "请先解锁 Cage", http.StatusLocked)
		return
	}
	sessionID := r.PathValue("id")
	if !mobileID(sessionID) {
		russianHTTPError(w, "Некорректный номер мобильного сеанса", http.StatusBadRequest)
		return
	}
	var req mobileDesktopUploadRequest
	if !readJSON(w, r, &req, 72<<10) {
		return
	}
	if req.Op != "start" && req.Op != "chunk" && req.Op != "finish" && req.Op != "cancel" {
		russianHTTPError(w, "Недопустимое действие при загрузке изображения", http.StatusBadRequest)
		return
	}

	state.op.Lock()
	defer state.op.Unlock()
	if r.Context().Err() != nil || room.Err() != nil || epoch.Err() != nil {
		russianHTTPError(w, "Срок действия разрешения для Claude Desktop истёк", http.StatusForbidden)
		return
	}
	b := state.session
	if b == nil || b.ctx.Err() != nil || b.id != sessionID {
		russianHTTPError(w, "Сеанс Claude Desktop завершён. Откройте его снова", http.StatusGone)
		return
	}
	if !s.phoneSurfaceNetwork(r.Context()) {
		s.retirePhoneSurfaceState(state, phoneDesktop, b)
		russianHTTPError(w, "Запустите Cage на компьютере и убедитесь, что проверка сети разрешила доступ в интернет.", http.StatusConflict)
		return
	}
	if b.uploads == nil {
		b.uploads = make(map[string]*mobileDesktopUpload)
	}

	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(b.ctx, cancel)
	defer func() { stop(); cancel() }()

	switch req.Op {
	case "start":
		if req.Size <= 0 || req.Size > maxImageBytes {
			russianHTTPError(w, "Недопустимый размер изображения. Лимит на файл составляет 20 МБ", http.StatusBadRequest)
			return
		}
		if len(b.uploads) >= maxMobileDesktopUploads {
			russianHTTPError(w, "Слишком много одновременных загрузок. Дождитесь завершения текущих", http.StatusTooManyRequests)
			return
		}
		startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
		defer startCancel()
		body, _ := json.Marshal(map[string]any{"kind": "image"})
		result, err := s.desktopUploadGuestFiles(startCtx, http.MethodPost, "/start", bytes.NewReader(body), "")
		transfer, _ := result["id"].(string)
		if err != nil || !desktopclient.BrowserFileID.MatchString(transfer) {
			russianHTTPError(w, "Нажмите на поле ввода сообщения, затем добавьте изображение", http.StatusConflict)
			return
		}
		tmp, err := os.CreateTemp("", "cage-mobile-img-*")
		if err != nil {
			s.cancelDesktopUploadTransfer(transfer)
			russianHTTPError(w, "Не удалось подготовить временное хранилище для изображения. Попробуйте позже", http.StatusInternalServerError)
			return
		}
		_ = tmp.Chmod(0o600)
		uploadID := uuid.NewString()
		b.uploads[uploadID] = &mobileDesktopUpload{
			id:           uploadID,
			transfer:     transfer,
			tempPath:     tmp.Name(),
			file:         tmp,
			expectedSize: req.Size,
			created:      time.Now(),
		}
		jsonReply(w, map[string]any{
			"upload_id":  uploadID,
			"chunk_size": mobileDesktopUploadChunkSize,
		})

	case "chunk":
		up := b.uploads[req.UploadID]
		if up == nil {
			russianHTTPError(w, "Загрузка изображения завершилась или больше недоступна. Попробуйте ещё раз", http.StatusGone)
			return
		}
		if req.Offset != up.written {
			russianHTTPError(w, "Части изображения пришли в неверном порядке. Попробуйте ещё раз", http.StatusConflict)
			return
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(req.Data)
		if err != nil || len(raw) == 0 || len(raw) > mobileDesktopUploadMaxChunk || up.written+int64(len(raw)) > up.expectedSize {
			russianHTTPError(w, "Часть изображения повреждена или превышает заявленный размер", http.StatusBadRequest)
			return
		}
		if _, err := up.file.Write(raw); err != nil {
			delete(b.uploads, up.id)
			up.closeAndRemove()
			s.cancelDesktopUploadTransfer(up.transfer)
			russianHTTPError(w, "Не удалось временно сохранить изображение. Попробуйте ещё раз", http.StatusInternalServerError)
			return
		}
		up.written += int64(len(raw))
		jsonReply(w, map[string]any{
			"upload_id": up.id,
			"received":  up.written,
		})

	case "cancel":
		up := b.uploads[req.UploadID]
		if up != nil {
			delete(b.uploads, up.id)
			up.closeAndRemove()
			s.cancelDesktopUploadTransfer(up.transfer)
		}
		jsonReply(w, map[string]bool{"ok": true})

	case "finish":
		up := b.uploads[req.UploadID]
		if up == nil {
			russianHTTPError(w, "Загрузка изображения завершилась или больше недоступна. Попробуйте ещё раз", http.StatusGone)
			return
		}
		delete(b.uploads, up.id)
		transfer := up.transfer
		expected := up.expectedSize
		written := up.written
		tempPath := up.tempPath
		if up.file != nil {
			_ = up.file.Close()
			up.file = nil
		}
		up.tempPath = ""
		defer func() {
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
		}()
		if written != expected {
			s.cancelDesktopUploadTransfer(transfer)
			russianHTTPError(w, "Изображение получено не полностью. Попробуйте ещё раз", http.StatusBadRequest)
			return
		}
		raw, err := os.ReadFile(tempPath)
		if err != nil {
			s.cancelDesktopUploadTransfer(transfer)
			russianHTTPError(w, "Не удалось прочитать временно сохранённое изображение. Попробуйте ещё раз", http.StatusInternalServerError)
			return
		}
		clean, err := validateInputImage(raw)
		if err != nil {
			s.cancelDesktopUploadTransfer(transfer)
			requestError(w, err)
			return
		}
		deliverCtx, deliverCancel := context.WithTimeout(ctx, 25*time.Second)
		defer deliverCancel()
		if _, err := s.desktopUploadGuestFiles(deliverCtx, http.MethodPost, "/upload?id="+transfer, bytes.NewReader(clean), "image.png"); err != nil {
			s.cancelDesktopUploadTransfer(transfer)
			russianHTTPError(w, "Не удалось передать изображение на удалённый рабочий стол. Попробуйте ещё раз", http.StatusBadGateway)
			return
		}
		body, _ := json.Marshal(map[string]string{"id": transfer})
		if _, err := s.desktopUploadGuestFiles(deliverCtx, http.MethodPost, "/finish-image", bytes.NewReader(body), ""); err != nil {
			s.cancelDesktopUploadTransfer(transfer)
			russianHTTPError(w, "Не удалось добавить изображение. Нажмите на поле ввода сообщения и попробуйте ещё раз", http.StatusConflict)
			return
		}
		jsonReply(w, map[string]bool{"ok": true})
	}
}

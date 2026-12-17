package workbench

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/transfermeta"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

const maxImageBytes = 20 << 20

type imageInputRequest struct {
	PNG      string  `json:"png"`
	Text     *string `json:"text,omitempty"`
	Surface  string  `json:"surface,omitempty"`
	Target   string  `json:"target"`
	ID       string  `json:"id"`
	Transfer string  `json:"transfer,omitempty"`
	Context  string  `json:"context,omitempty"`
	Window   uint32  `json:"window,omitempty"`
	PID      int32   `json:"pid,omitempty"`
}

func (s *Server) pasteInputStart(w http.ResponseWriter, r *http.Request) {
	var input imageInputRequest
	if !readJSON(w, r, &input) {
		return
	}
	if input.Target == "browser" && (input.ID == "" || len(input.ID) > 256) {
		russianHTTPError(w, "Выберите веб-страницу для вставки.", http.StatusBadRequest)
		return
	}
	if !s.fileTargetReady(input.Target, input.ID) {
		russianHTTPError(w, "Место вставки закрыто. Нажмите на поле ввода ещё раз.", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if input.Target == "terminal" {
		jsonReply(w, map[string]any{"available": true, "context": input.ID})
		return
	}
	if input.Target == "desktop" {
		body, _ := json.Marshal(map[string]any{"kind": "image", "window": input.Window, "pid": input.PID, "surface": input.Surface})
		result, err := s.guestFiles(ctx, "desktop", "POST", "/start", bytes.NewReader(body), "")
		id, _ := result["id"].(string)
		if err != nil || !desktopclient.BrowserFileID.MatchString(id) {
			russianHTTPError(w, "Не удалось привязать место вставки. Нажмите на поле ввода снова. В старой гостевой среде сначала синхронизируйте компоненты.", http.StatusConflict)
			return
		}
		jsonReply(w, map[string]any{"available": true, "transfer": id})
		return
	}
	data, err := s.browserAction(ctx, "ime", &browserInput{Target: "browser", ID: input.ID, Mode: "status"})
	var state struct {
		Available bool   `json:"available"`
		Context   string `json:"context"`
	}
	if err != nil || json.Unmarshal(data, &state) != nil || !state.Available || !validInputToken(state.Context) {
		russianHTTPError(w, "Поле для вставки изображения не в фокусе. Нажмите на него и повторите попытку.", http.StatusConflict)
		return
	}
	jsonReply(w, map[string]any{"available": true, "context": state.Context})
}

func (s *Server) pasteInputCancel(w http.ResponseWriter, r *http.Request) {
	var input imageInputRequest
	if !readJSON(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if input.Target == "desktop" && desktopclient.BrowserFileID.MatchString(input.Transfer) {
		body, _ := json.Marshal(map[string]string{"id": input.Transfer})
		_, _ = s.guestFiles(ctx, "desktop", "POST", "/cancel", bytes.NewReader(body), "")
	}
	jsonReply(w, map[string]bool{"ok": true})
}

func (s *Server) textInput(w http.ResponseWriter, r *http.Request) {
	var input imageInputRequest
	if !readJSON(w, r, &input, 6*(2<<20)+4096) {
		return
	}
	if input.Target != "browser" || input.ID == "" || len(input.ID) > 256 || input.Text == nil || len(*input.Text) > 2<<20 {
		russianHTTPError(w, "Недопустимый текст или место вставки. Максимальный размер текста — 2 МиБ.", http.StatusBadRequest)
		return
	}
	if !s.fileTargetReady("browser", input.ID) {
		russianHTTPError(w, "Страница закрыта или среда ещё не готова.", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if *input.Text == "" {
		jsonReply(w, map[string]bool{"ok": true})
		return
	}
	var err error
	if !validInputToken(input.Context) {
		russianHTTPError(w, "Место вставки ещё не привязано. Нажмите на поле ввода снова.", http.StatusConflict)
		return
	}
	body, _ := json.Marshal(map[string]string{"id": input.ID, "text": *input.Text, "context": input.Context})
	s.mu.Lock()
	token := s.credentials.Token
	s.mu.Unlock()
	_, err = s.guestAPI(ctx, token, "POST", "/paste-text", body)
	if err != nil {
		russianHTTPError(w, "Не удалось передать текст в исходное поле. Проверьте страницу и компоненты гостевой системы, затем повторите попытку.", http.StatusConflict)
		return
	}
	jsonReply(w, map[string]bool{"ok": true})
}

func decodeInputImage(encoded string) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(maxImageBytes) {
		return nil, usererror.Russian("Размер изображения не должен превышать 20 МБ.")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 || len(data) > maxImageBytes {
		return nil, usererror.Russian("Недопустимые данные изображения.")
	}
	return validateInputImage(data)
}

func validateInputImage(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > maxImageBytes {
		return nil, usererror.Russian("Недопустимые данные изображения.")
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 40_000_000 {
		return nil, usererror.Russian("Требуется действительное изображение PNG размером не более 40 миллионов пикселей.")
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return nil, usererror.Russian("Изображение повреждено. Скопируйте или выберите его заново.")
	}
	return transfermeta.SanitizeBytes("image.png", data)
}

func (s *Server) imageInput(w http.ResponseWriter, r *http.Request) {
	var input imageInputRequest
	if !readJSON(w, r, &input, int64(base64.StdEncoding.EncodedLen(maxImageBytes)+4096)) {
		return
	}
	if (input.Target != "browser" && input.Target != "desktop" && input.Target != "terminal") || (input.Target != "desktop" && input.ID == "") || len(input.ID) > 256 {
		russianHTTPError(w, "Недопустимое место вставки изображения.", 400)
		return
	}
	s.mu.Lock()
	ready, token, terminal := s.ready, s.credentials.Token, s.terminals.get(input.ID)
	s.mu.Unlock()
	if !ready {
		http.Error(w, "环境尚未就绪", 409)
		return
	}
	if input.Target == "terminal" {
		if terminal == nil {
			russianHTTPError(w, "Терминал закрыт.", 409)
			return
		}
		terminal.mu.Lock()
		closed := terminal.closed
		terminal.mu.Unlock()
		if closed {
			russianHTTPError(w, "Терминал закрыт.", 409)
			return
		}
	}
	data, err := decodeInputImage(input.PNG)
	if err != nil {
		requestError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if input.Target == "browser" {
		if input.Context != "" {
			state, checkErr := s.browserAction(ctx, "ime", &browserInput{Target: "browser", ID: input.ID, Mode: "status"})
			var current struct {
				Available bool   `json:"available"`
				Context   string `json:"context"`
			}
			if checkErr != nil || json.Unmarshal(state, &current) != nil || !current.Available || current.Context != input.Context {
				russianHTTPError(w, "Место вставки изображения изменилось. Вставьте изображение снова.", http.StatusConflict)
				return
			}
		}
		body, _ := json.Marshal(map[string]string{"id": input.ID, "png": base64.StdEncoding.EncodeToString(data), "transfer": input.Transfer})
		if _, err = s.guestAPI(ctx, token, "POST", "/paste-image", body); err != nil {
			russianHTTPError(w, "Не удалось вставить изображение. Нажмите на поле, поддерживающее изображения, и повторите попытку. Если компоненты устарели, сначала обновите среду.", 502)
			return
		}
		jsonReply(w, map[string]bool{"ok": true})
		return
	}
	if input.Target == "desktop" {
		if !desktopclient.BrowserFileID.MatchString(input.Transfer) {
			russianHTTPError(w, "Место вставки изображения ещё не привязано. Снова нажмите на поле ввода и вставьте изображение.", http.StatusConflict)
			return
		}
		if _, err = s.guestFiles(ctx, "desktop", "POST", "/upload?id="+input.Transfer, bytes.NewReader(data), "image.png"); err == nil {
			body, _ := json.Marshal(map[string]string{"id": input.Transfer})
			var result map[string]any
			result, err = s.guestFiles(ctx, "desktop", "POST", "/finish-image", bytes.NewReader(body), "")
			if err == nil {
				jsonReply(w, result)
				return
			}
		}
		russianHTTPError(w, "Не удалось передать изображение в исходное поле. Проверьте окно и компоненты гостевой системы, затем вставьте изображение снова.", http.StatusConflict)
		return
	}
	result, err := s.guestImage(ctx, input.Target, data)
	if err != nil {
		writeAppError(w, err, 502)
		return
	}
	jsonReply(w, result)
}

func (s *Server) guestImage(ctx context.Context, target string, data []byte) (map[string]any, error) {
	script := "sudo -H -u cage /usr/local/libexec/image-input save"
	if target == "desktop" {
		script = "systemctl is-active --quiet desktop-session.service && sudo -H -u cage env DISPLAY=:78 XAUTHORITY=/run/desktop-session/Xauthority /usr/local/libexec/image-input paste"
	}
	script, err := s.linuxTemplate(script)
	if err != nil {
		return nil, err
	}
	cmd := s.sshCommand(ctx, "-T", s.sshTarget(), "--", script)
	cmd.Stdin = bytes.NewReader(data)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, usererror.Russian("Не удалось подключиться к среде Cage.")
	}
	output, readErr := io.ReadAll(io.LimitReader(pipe, 4097))
	if readErr != nil || len(output) > 4096 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, usererror.Russian("Недопустимый ответ на запрос передачи изображения.")
	}
	if err = cmd.Wait(); err != nil {
		return nil, usererror.Russian("Не удалось передать изображение в Cage. Убедитесь, что получатель открыт и поддерживает изображения. Если компоненты устарели, сначала обновите среду.")
	}
	var result map[string]any
	if json.Unmarshal(output, &result) != nil {
		return nil, usererror.Russian("Недопустимый ответ на запрос передачи изображения.")
	}
	if target == "terminal" {
		path, ok := result["path"].(string)
		// A helper started before the environment was updated still answers with
		// the former data directory.
		inAttachments := s.linuxPathHasPrefix(path, "/home/cage/.local/share/workbench/attachments/image-") || s.linuxPathHasPrefix(path, "/home/cage/.local/share/cage/attachments/image-")
		if !ok || !inAttachments || strings.ContainsAny(path, "'\r\n\x00") {
			return nil, usererror.Russian("Недопустимый путь сохранения изображения.")
		}
	}
	return result, nil
}

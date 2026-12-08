package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type desktopFileOpen struct {
	ID      string `json:"id,omitempty"`
	Path    string `json:"path,omitempty"`
	Action  string `json:"action,omitempty"`
	Handled bool   `json:"handled,omitempty"`
}

// Resolve a guest path against one host root, never against the host filesystem root.
// Both lexical traversal and a host-side symlink/junction out of the root are denied.
func resolveFileWithinRoot(guest, rootHost, outsideErr, typeErr string) (string, bool, error) {
	if !pathpkg.IsAbs(guest) || pathpkg.Clean(guest) != guest || strings.ContainsAny(guest, "\x00\\") {
		return "", false, usererror.Russian("Недопустимое расположение файла.")
	}
	root := strings.TrimRight(guestPath(rootHost), "/")
	if guest != root && !strings.HasPrefix(guest, root+"/") {
		return "", false, nil
	}
	hostRoot, err := paths.Resolve(rootHost)
	if err != nil {
		return "", false, nil
	}
	target, err := paths.Resolve(filepath.Join(hostRoot, filepath.FromSlash(strings.TrimPrefix(guest, root))))
	if err != nil {
		return "", true, usererror.Russian("Файл перемещён, удалён или недоступен.")
	}
	relative, err := filepath.Rel(hostRoot, target)
	_, inside := paths.In(paths.Host(target), paths.Host(hostRoot))
	if err != nil || !inside || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", true, errors.New(outsideErr)
	}
	info, err := os.Stat(target)
	if err != nil || (!info.Mode().IsRegular() && !info.IsDir()) {
		return "", true, errors.New(typeErr)
	}
	return target, true, nil
}

// Resolve a guest path against directory grants, never against the host root.
// Both lexical traversal and a host-side symlink out of the project are denied.
func resolveProjectFilePath(guest string, projects []string) (string, error) {
	if !pathpkg.IsAbs(guest) || pathpkg.Clean(guest) != guest || strings.ContainsAny(guest, "\x00\\") {
		return "", usererror.Russian("Недопустимое расположение файла.")
	}
	for _, project := range projects {
		if isClientMountPath(project) {
			continue
		}
		target, matched, err := resolveFileWithinRoot(
			guest,
			project,
			"文件指向 Cage 项目目录之外，无法打开",
			"请选择 Cage 项目中的普通文件或文件夹",
		)
		if matched {
			return target, err
		}
	}
	return "", usererror.Russian("Открывать можно только файлы и папки из каталога проекта Cage.")
}

func resolveDownloadDirFilePath(guest, envDir string) (string, bool, error) {
	if envDir == "" || !pathpkg.IsAbs(guest) || pathpkg.Clean(guest) != guest || strings.ContainsAny(guest, "\x00\\") {
		return "", false, nil
	}
	physical, err := paths.Resolve(envDir)
	if err != nil {
		return "", false, nil
	}
	root := filepath.Join(physical, "Downloads")
	for _, spelling := range []string{filepath.Join(envDir, "Downloads"), root} {
		guestRoot := guestPath(spelling)
		if guest != guestRoot && !strings.HasPrefix(guest, guestRoot+"/") {
			continue
		}
		target, err := paths.Resolve(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(guest, guestRoot))))
		if err != nil {
			return "", true, usererror.Russian("Файл перемещён, удалён или недоступен.")
		}
		// Anchor the grant to the environment. Downloads itself is guest-writable
		// and can have been replaced since the file was published.
		relative, err := filepath.Rel(root, target)
		if err != nil || (relative != "." && !filepath.IsLocal(relative)) {
			return "", true, usererror.Russian("Файл находится вне каталога загрузок. Открыть его нельзя.")
		}
		return target, true, nil
	}
	return "", false, nil
}

func safeDownloadOpenTarget(target string) (string, string, error) {
	info, err := os.Stat(target)
	if err != nil || (!info.Mode().IsRegular() && !info.IsDir()) {
		return "", "", usererror.Russian("Файл перемещён, удалён или недоступен.")
	}
	if info.IsDir() {
		return target, "open", nil
	}
	// Never let a guest-initiated open execute a downloaded file on the host;
	// reveal it in the host file manager instead.
	return target, "reveal", nil
}

func (s *Server) resolveDesktopDownloadOpen(downloadID, guest string, directory bool) (string, string, error) {
	if !browserFileID.MatchString(downloadID) {
		return "", "", usererror.Russian("Недопустимый идентификатор загрузки.")
	}
	if saved, err := readSavedDownload(s.profile, downloadID); err == nil {
		if file, openErr := openDownloadedFile(saved.Path); openErr == nil {
			file.Close()
			return saved.Path, "reveal", nil
		}
		if directory {
			parent := filepath.Dir(saved.Path)
			if resolved, err := paths.Resolve(parent); err == nil && paths.Equal(paths.Host(resolved), paths.Host(parent)) {
				if info, err := os.Stat(resolved); err == nil && info.IsDir() {
					return resolved, "open", nil
				}
			}
		}
	}
	// The publishing Desktop already supplied its staged path in the claim.
	// This also works before the first downloads poll creates a local receipt.
	target, matched, err := resolveDownloadDirFilePath(guest, s.environmentDir())
	if err != nil {
		return "", "", err
	}
	if !matched {
		return "", "", usererror.Russian("Файл перемещён, удалён или недоступен.")
	}
	return safeDownloadOpenTarget(target)
}

func (s *Server) desktopFileOpenAction(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID    string `json:"id"`
		Stage string `json:"stage"`
		Error string `json:"error"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !browserFileID.MatchString(input.ID) || (input.Stage != "claim" && input.Stage != "complete") {
		russianHTTPError(w, "Недопустимый запрос на открытие файла.", 400)
		return
	}
	if !s.fileTargetReady("desktop", "") {
		http.Error(w, "环境尚未就绪", 409)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	desktopID := s.desktopFileOwner(input.ID)
	body, _ := json.Marshal(input)
	result, err := s.guestFilesForDesktop(ctx, desktopID, "desktop", "POST", "/open-"+input.Stage, bytes.NewReader(body), "")
	if err != nil {
		requestError(w, err)
		return
	}
	if input.Stage == "complete" || result["handled"] == true {
		jsonReply(w, result)
		return
	}
	guest, _ := result["path"].(string)
	action, _ := result["action"].(string)
	downloadID, _ := result["download_id"].(string)
	directory, _ := result["directory"].(bool)
	var target string
	if message, _ := result["error"].(string); message != "" {
		err = errors.New(message)
	} else if action != "open" && action != "reveal" {
		err = usererror.Russian("Недопустимое действие при открытии файла.")
	} else if downloadID != "" {
		target, action, err = s.resolveDesktopDownloadOpen(downloadID, guest, directory)
	} else if resolved, matched, resolveErr := resolveDownloadDirFilePath(guest, s.environmentDir()); matched {
		target, err = resolved, resolveErr
		if err == nil {
			target, action, err = safeDownloadOpenTarget(target)
		}
	} else {
		var projects []string
		projects, err = s.projectPaths()
		if err == nil {
			target, err = resolveProjectFilePath(guest, projects)
		}
	}
	if err != nil {
		body, _ = json.Marshal(map[string]string{"id": input.ID, "error": err.Error()})
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelCleanup()
		_, _ = s.guestFilesForDesktop(cleanup, desktopID, "desktop", "POST", "/open-complete", bytes.NewReader(body), "")
		requestError(w, err)
		return
	}
	jsonReply(w, desktopFileOpen{ID: input.ID, Path: target, Action: action})
}

// DesktopFileForConnection consumes one pending app request. The web bridge
// supplies only an opaque ID; the authenticated local controller owns its path.
func DesktopFileForConnection(configPath, connectionID, id string) (map[string]any, error) {
	if !browserFileID.MatchString(id) {
		return nil, usererror.Russian("Недопустимый идентификатор открытия файла.")
	}
	client, err := connectController(filepath.Dir(configPath))
	if err != nil {
		return nil, err
	}
	defer client.close()
	entry, _ := url.Parse(client.launch.URL)
	status, err := client.call("POST", "/api/session", map[string]string{"token": entry.Fragment}, nil)
	if err != nil || status != 200 {
		return nil, usererror.Russian("Не удалось подключиться к сессии работы с файлами.")
	}
	connection, err := client.bindConnection(connectionID)
	if err != nil {
		return nil, err
	}
	var request desktopFileOpen
	err = desktopOpenCall(client, map[string]string{"id": id, "stage": "claim"}, &request)
	if err != nil {
		return nil, err
	}
	if request.Handled {
		return map[string]any{"handled": true}, nil
	}
	if connection.Mode == "remote" {
		err = usererror.Russian("Этот файл находится в удалённой среде. Сначала сохраните его на компьютере из списка загрузок.")
	} else if request.ID != id || !filepath.IsAbs(request.Path) || (request.Action != "open" && request.Action != "reveal") {
		err = usererror.Russian("Недопустимый ответ при открытии файла.")
	} else {
		err = openHostFile(request.Path, request.Action)
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	completeErr := desktopOpenCall(client, map[string]string{"id": id, "stage": "complete", "error": message}, nil)
	if err != nil {
		return nil, err
	}
	if completeErr != nil {
		return nil, completeErr
	}
	return map[string]any{"ok": true}, nil
}

func desktopOpenCall(client *controllerClient, input map[string]string, output any) error {
	body, _ := json.Marshal(input)
	request, _ := http.NewRequest("POST", client.origin+"/api/input/files/desktop/open", bytes.NewReader(body))
	request.Header.Set("Origin", client.origin)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.client.Do(request)
	if err != nil {
		return usererror.Russian("Подключение для работы с файлом прервано. Откройте файл снова.")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil || len(data) > 65536 {
		return usererror.Russian("Недопустимый ответ на файловую операцию.")
	}
	if response.StatusCode != http.StatusOK {
		message := strings.TrimSpace(string(data))
		if message == "" {
			message = "文件打开请求已失效，请重新操作"
		}
		return errors.New(message)
	}
	if output != nil && json.Unmarshal(data, output) != nil {
		return usererror.Russian("Недопустимый ответ на файловую операцию.")
	}
	return nil
}

func hostOpenCommand(ctx context.Context, platform, path string, directory bool) *exec.Cmd {
	switch platform {
	case "darwin":
		return exec.CommandContext(ctx, "/usr/bin/open", "--", path)
	case "windows":
		if directory {
			return exec.CommandContext(ctx, "explorer.exe", path)
		}
		return exec.CommandContext(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", path)
	default:
		return exec.CommandContext(ctx, "gio", "open", path)
	}
}

func openHostFile(path, action string) error {
	info, err := os.Stat(path)
	if err != nil || (!info.Mode().IsRegular() && !info.IsDir()) {
		return usererror.Russian("Файл перемещён, удалён или недоступен.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if action == "reveal" {
		return revealHostFile(ctx, path)
	}
	return launchHostFile(ctx, path, info.IsDir())
}

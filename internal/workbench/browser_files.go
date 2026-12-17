package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/transfermeta"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

func (s *Server) browserUpload(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.URL.Query().Get("name")
	if !desktopclient.BrowserFileID.MatchString(id) || !desktopclient.BrowserFileName(name) {
		russianHTTPError(w, "Недопустимое имя файла или окно загрузки.", 400)
		return
	}
	if r.ContentLength > desktopclient.BrowserFileLimit {
		http.Error(w, "每个文件不能超过 2 GB", 413)
		return
	}
	s.mu.Lock()
	ready, token := s.ready, s.credentials.Token
	s.mu.Unlock()
	if !ready {
		http.Error(w, "环境尚未就绪", 409)
		return
	}
	// Never accept a file without a live chooser owned by the remote browser.
	snapshot, err := s.guestAPI(r.Context(), token, "GET", "/tabs", nil)
	var state struct {
		Uploads []struct {
			ID string `json:"id"`
		} `json:"uploads"`
	}
	if err != nil {
		writeAppError(w, err, http.StatusBadGateway)
		return
	}
	if json.Unmarshal(snapshot, &state) != nil {
		russianHTTPError(w, "Не удалось подключиться к окну загрузки.", 502)
		return
	}
	found := false
	for _, upload := range state.Uploads {
		if upload.ID == id {
			found = true
		}
	}
	if !found {
		http.Error(w, "上传窗口已关闭，请重新点击网页上传按钮", 409)
		return
	}
	query := url.Values{"id": {id}, "name": {name}}
	r.Body = http.MaxBytesReader(w, r.Body, desktopclient.BrowserFileLimit)
	prepared, err := transfermeta.Prepare(name, r.Body, r.ContentLength, s.transferOptions())
	if err != nil {
		transferMetadataError(w, err)
		return
	}
	defer prepared.Close()
	if prepared.Unclean {
		w.Header().Set("X-Cage-Metadata-Warning", "metadata-may-remain")
	}
	s.proxyBrowserFile(w, r, token, "POST", "/upload-file?"+query.Encode(), prepared.Body, prepared.Size)
}

func (s *Server) proxyBrowserFile(w http.ResponseWriter, r *http.Request, token, method, path string, body io.Reader, length int64) {
	response, err := s.browserClient().file(r.Context(), token, method, path, body, length)
	if err != nil {
		http.Error(w, browserTransportError("传递浏览器文件", err, "请恢复环境连接后核对文件是否已收到，再重新选择文件。").Error(), 502)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		http.Error(w, serviceHTTPFailure("传递浏览器文件", response.StatusCode).Error(), 502)
		return
	}
	if method == "POST" {
		// The file may already have arrived. Only acknowledge a complete reply.
		const maxReceipt = 4096
		receipt, err := io.ReadAll(io.LimitReader(response.Body, maxReceipt+1))
		if err != nil {
			http.Error(w, browserTransportError("传递浏览器文件", err, "请恢复环境连接后核对文件是否已收到，再重新选择文件。").Error(), http.StatusBadGateway)
			return
		}
		if len(receipt) > maxReceipt {
			russianHTTPError(w, "Ответ браузера при загрузке слишком велик. Проверьте, был ли получен файл.", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(receipt)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if length := response.Header.Get("Content-Length"); length != "" {
		w.Header().Set("Content-Length", length)
	}
	_, _ = io.Copy(w, response.Body)
}

func (s *Server) downloadInfo(ctx context.Context, id string) (desktopclient.BrowserDownloadInfo, error) {
	if !desktopclient.BrowserFileID.MatchString(id) {
		return desktopclient.BrowserDownloadInfo{}, usererror.Russian("Недопустимый идентификатор загрузки.")
	}
	if saved, err := desktopclient.ReadSavedDownload(s.profile, id); err == nil {
		return desktopclient.BrowserDownloadInfo{ID: id, Name: saved.Name, Path: saved.Path, State: "saved"}, nil
	}
	s.mu.Lock()
	ready, token := s.ready, s.credentials.Token
	s.mu.Unlock()
	if !ready {
		return desktopclient.BrowserDownloadInfo{}, usererror.Russian("Запустите среду или откройте файл из сохранённого расположения.")
	}
	item, err := s.guestDownloadInfo(ctx, token, id)
	if err != nil {
		return desktopclient.BrowserDownloadInfo{}, err
	}
	if item.State == "saved" {
		root := s.environmentDir()
		expected := strings.TrimRight(guestPath(root), "/") + "/Downloads/" + item.Name
		if item.Path != expected {
			return desktopclient.BrowserDownloadInfo{}, usererror.Russian("Недопустимое место сохранения загрузки.")
		}
		item.Path = filepath.Join(root, "Downloads", item.Name)
		if err = desktopclient.RememberDownload(s.profile, desktopclient.SavedDownload{ID: id, Name: item.Name, Path: item.Path}, true); err != nil {
			return desktopclient.BrowserDownloadInfo{}, err
		}
	} else {
		item.Path = ""
	}
	return item, nil
}

// The native bridge carries only a download ID. Resolve it from the producing
// service even after a controller restart or before the first UI poll.
func (s *Server) guestDownloadInfo(ctx context.Context, token, id string) (desktopclient.BrowserDownloadInfo, error) {
	var failures []error
	for _, target := range []string{"browser", "desktop"} {
		var data []byte
		var err error
		if target == "browser" {
			data, err = s.guestAPI(ctx, token, "GET", "/tabs", nil)
		} else {
			var result map[string]any
			result, err = s.pollAllDesktopFiles(ctx)
			if err == nil {
				data, err = json.Marshal(result)
			}
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var state struct {
			Downloads []desktopclient.BrowserDownloadInfo `json:"downloads"`
		}
		if json.Unmarshal(data, &state) != nil {
			failures = append(failures, usererror.Russian("Недопустимый список загрузок."))
			continue
		}
		for _, item := range state.Downloads {
			if item.ID == id {
				if !desktopclient.BrowserDownloadName(item.Name) {
					return desktopclient.BrowserDownloadInfo{}, usererror.Russian("Недопустимая запись загруженного файла.")
				}
				item.Target = target
				return item, nil
			}
		}
	}
	if len(failures) != 0 {
		return desktopclient.BrowserDownloadInfo{}, errors.Join(failures...)
	}
	return desktopclient.BrowserDownloadInfo{}, usererror.Russian("Запись о загрузке больше не существует. Повторите загрузку из исходного приложения.")
}

func (s *Server) browserDownload(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "" && action != "content" {
		http.NotFound(w, r)
		return
	}
	item, err := s.downloadInfo(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAppError(w, err, 409)
		return
	}
	if r.PathValue("action") != "content" {
		jsonReply(w, item)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": item.Name}))
	if item.Path != "" {
		file, err := desktopclient.OpenDownloadedFile(item.Path)
		if err != nil {
			http.Error(w, "文件已移动、删除或暂时无法读取", 404)
			return
		}
		defer file.Close()
		info, _ := file.Stat()
		http.ServeContent(w, r, item.Name, info.ModTime(), cancelableDownload{ReadSeeker: file, ctx: r.Context()})
		return
	}
	if item.State != "failed" || !item.Retryable {
		http.Error(w, "文件尚未下载完成或已不可用", 409)
		return
	}
	s.mu.Lock()
	token := s.credentials.Token
	s.mu.Unlock()
	s.proxyBrowserFile(w, r, token, "GET", "/download-file?id="+url.QueryEscape(item.ID), nil, -1)
}

type cancelableDownload struct {
	io.ReadSeeker
	ctx context.Context
}

func (reader cancelableDownload) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.ReadSeeker.Read(buffer)
}

package desktopclient

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/transfermeta"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type selectedHostFile struct {
	file *os.File
	name string
	size int64
}

func openSelectedHostFiles(paths []string) ([]selectedHostFile, error) {
	if len(paths) == 0 || len(paths) > 100 {
		return nil, usererror.Russian("Выберите от 1 до 100 файлов.")
	}
	files := make([]selectedHostFile, 0, len(paths))
	closeFiles := func() {
		for _, file := range files {
			file.file.Close()
		}
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) || !BrowserFileName(filepath.Base(path)) {
			closeFiles()
			return nil, usererror.Russian("Недопустимый путь или имя выбранного файла.")
		}
		before, err := os.Lstat(path)
		if err != nil || !before.Mode().IsRegular() {
			closeFiles()
			return nil, usererror.Russian("Выберите обычный локальный файл. Папки, ссылки и удалённые файлы загрузить нельзя.")
		}
		file, err := os.Open(path)
		if err != nil {
			closeFiles()
			return nil, usererror.Russian("Не удалось прочитать выбранный файл. Проверьте права доступа.")
		}
		after, err := file.Stat()
		if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) || after.Size() > BrowserFileLimit {
			file.Close()
			closeFiles()
			return nil, usererror.Russian("Выбранный файл изменился или превышает 2 ГБ. Выберите файл снова.")
		}
		files = append(files, selectedHostFile{file: file, name: filepath.Base(path), size: after.Size()})
	}
	return files, nil
}

func streamSelectedHostFiles(client *http.Client, origin, target, id string, files []selectedHostFile) ([]string, error) {
	paths := []string{}
	for _, file := range files {
		path := origin + "/api/input/files/" + target + "/" + id + "?" + url.Values{"name": {file.name}}.Encode()
		request, err := http.NewRequest("POST", path, io.NewSectionReader(file.file, 0, file.size))
		if err != nil {
			return nil, usererror.Russian("Недопустимый запрос на передачу файла.")
		}
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/octet-stream")
		request.ContentLength = file.size
		if file.size == 0 {
			request.Body = http.NoBody
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, usererror.Russian("Передача файла прервана. Выберите файл снова и повторите попытку.")
		}
		data, readErr := io.ReadAll(io.LimitReader(response.Body, 4097))
		response.Body.Close()
		if response.StatusCode == http.StatusUnprocessableEntity {
			return nil, transfermeta.ErrUnsupported
		}
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("文件传递失败（%d），请重新发起上传", response.StatusCode)
		}
		var result struct {
			OK   bool   `json:"ok"`
			Path string `json:"path"`
		}
		if readErr != nil || len(data) > 4096 || json.Unmarshal(data, &result) != nil || !result.OK {
			return nil, usererror.Russian("Получен недопустимый результат передачи. Повторите попытку.")
		}
		if result.Path != "" {
			paths = append(paths, result.Path)
		}
	}
	return paths, nil
}

// UploadHostFiles is a native-only entry point. Paths come from an OS picker or
// a user-initiated clipboard snapshot, never an HTTP request or a guest page.
func UploadHostFiles(configPath, target, id string, paths []string) (map[string]any, error) {
	return (NativeFiles{ConfigPath: configPath}).UploadHostFiles(target, id, paths)
}

func (ft NativeFiles) UploadHostFiles(target, id string, paths []string) (map[string]any, error) {
	if (target != "browser" && target != "desktop" && target != "terminal") || !ValidFileTargetID(target, id) {
		return nil, usererror.Russian("Недопустимое место загрузки файла.")
	}
	files, err := openSelectedHostFiles(paths)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, file := range files {
			file.file.Close()
		}
	}()
	client, _, err := ft.open()
	if err != nil {
		return nil, err
	}
	defer client.Close()
	client.HTTP.Timeout = 30 * time.Minute
	pathsResult, err := streamSelectedHostFiles(client.HTTP, client.Origin, target, id, files)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "count": len(files), "paths": pathsResult}, nil
}

package desktopclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type SavedDownload struct {
	InstanceID string    `json:"instance_id,omitempty"`
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	SavedAt    time.Time `json:"saved_at"`
}

// openSavedDownload handles the download panel's own "open file" button. The
// user selected this specific saved file, so the guest-path policy that forces
// reveal for shared project files does not apply. It still revalidates the
// target with Lstat at the point of use before launching it.
func SavedDownloadOpenTarget(path, action string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return usererror.Russian("Файл перемещён, удалён или недоступен.")
	}
	if action != "open" && action != "reveal" {
		return errors.New("文件打开操作无效")
	}
	return nil
}

func openSavedDownload(path, action string) error {
	if err := SavedDownloadOpenTarget(path, action); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if action == "reveal" {
		return revealHostFile(ctx, path)
	}
	return launchHostFile(ctx, path, false)
}

func SavedDownloadPath(profile, id string) string {
	return filepath.Join(profile, "browser-downloads", id+".json")
}

func ReadSavedDownload(profile, id string) (SavedDownload, error) {
	var saved SavedDownload
	if !BrowserFileID.MatchString(id) {
		return saved, usererror.Russian("Недопустимый идентификатор загрузки.")
	}
	path := SavedDownloadPath(profile, id)
	if err := host.CheckPrivateFile(path); err != nil {
		return saved, err
	}
	f, err := os.Open(path)
	if err != nil {
		return saved, err
	}
	defer f.Close()
	if err = json.NewDecoder(io.LimitReader(f, 16384)).Decode(&saved); err != nil {
		return saved, err
	}
	if saved.ID != id || !filepath.IsAbs(saved.Path) || !BrowserDownloadName(saved.Name) {
		return saved, usererror.Russian("Недопустимая запись о месте загрузки.")
	}
	return saved, nil
}

func RememberDownload(profile string, saved SavedDownload, firstOnly bool) error {
	if !BrowserFileID.MatchString(saved.ID) {
		return usererror.Russian("Недопустимый идентификатор загрузки.")
	}
	directory := filepath.Join(profile, "browser-downloads")
	if err := host.EnsurePrivateDir(directory); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(directory, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for attempts := 0; ; attempts++ {
		if err = LockController(lock); err == nil {
			break
		}
		if attempts >= 40 {
			return usererror.Russian("Место загрузки обновляется. Повторите попытку.")
		}
		time.Sleep(25 * time.Millisecond)
	}
	defer UnlockController(lock)
	if firstOnly {
		if _, err = ReadSavedDownload(profile, saved.ID); err == nil {
			return nil
		}
	}
	saved.SavedAt = time.Now().UTC()
	return WritePrivate(SavedDownloadPath(profile, saved.ID), saved)
}

// BrowserFile is called by native dialogs, which supply the chosen path. HTTP
// clients can stream known downloads but cannot supply an arbitrary host path.
func BrowserFile(configPath, action, id, destination string) (SavedDownload, error) {
	return (NativeFiles{ConfigPath: configPath}).BrowserFile(action, id, destination)
}

func (ft NativeFiles) BrowserFile(action, id, destination string) (SavedDownload, error) {
	var result SavedDownload
	if !BrowserFileID.MatchString(id) || (action != "save" && action != "open" && action != "reveal") {
		return result, usererror.Russian("Недопустимая операция с загрузкой.")
	}
	client, connection, err := ft.open()
	if err != nil {
		return result, err
	}
	defer client.Close()
	client.HTTP.Timeout = 30 * time.Minute
	profile := filepath.Dir(ft.ConfigPath)
	if connection.DesktopGateway && connection.Mode == "local" {
		profile = filepath.Dir(profile)
	}
	saveProfile, err := ClientDownloadProfile(profile, connection)
	if err != nil {
		return result, err
	}
	var item BrowserDownloadInfo
	if connection.Mode == "remote" && action != "save" {
		saved, readErr := ReadSavedDownload(saveProfile, id)
		if readErr != nil || saved.InstanceID != connection.InstanceID {
			return result, usererror.Russian("Сначала сохраните файл на этом компьютере, затем его можно будет открыть или показать в папке.")
		}
		result = saved
	} else {
		status, err := client.Call("GET", "/api/browser/files/downloads/"+id, nil, &item)
		if err != nil || status != 200 {
			return result, usererror.Russian("Загруженный файл недоступен. Убедитесь, что Cage разблокирован и загрузка завершена.")
		}
		result = SavedDownload{ID: id, Name: item.Name, Path: item.Path}
		if connection.Mode == "remote" {
			result.Path = ""
			result.InstanceID = connection.InstanceID
		}
	}
	if action == "save" {
		if !filepath.IsAbs(destination) || filepath.Base(destination) == "." {
			return result, usererror.Russian("Недопустимое место сохранения.")
		}
		parent, resolveErr := filepath.EvalSymlinks(filepath.Dir(destination))
		if resolveErr != nil {
			return result, usererror.Russian("Выбранная папка больше недоступна.")
		}
		destination = filepath.Join(parent, filepath.Base(destination))
		request, _ := http.NewRequest("GET", client.Origin+"/api/browser/files/downloads/"+id+"/content", nil)
		request.Header.Set("Origin", client.Origin)
		client.HTTP.Timeout = 30 * time.Minute
		response, err := client.HTTP.Do(request)
		if err != nil {
			return result, usererror.Russian("Не удалось прочитать загруженный файл. Повторите попытку.")
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return result, usererror.Russian("Исходный файл загрузки больше недоступен. Загрузите его снова с исходной страницы.")
		}
		if err = SaveDownloadedStream(destination, response.Body, response.ContentLength); err != nil {
			return result, err
		}
		result.Path = destination
		result.Name = filepath.Base(destination)
		if err = RememberDownload(saveProfile, result, false); err != nil {
			return result, err
		}
	} else {
		file, err := OpenDownloadedFile(result.Path)
		if err != nil {
			return result, usererror.Russian("Файл перемещён, удалён или недоступен.")
		}
		file.Close()
		if err = openSavedDownload(result.Path, action); err != nil {
			return result, err
		}
	}
	return result, nil
}

func SaveDownloadedStream(destination string, source io.Reader, size int64) error {
	if existing, err := os.Lstat(destination); err == nil && !existing.Mode().IsRegular() {
		return usererror.Russian("Выберите место сохранения обычного файла.")
	}
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".cage-download-*.part")
	if err != nil {
		return usererror.Russian("Не удалось записать файл в выбранную папку.")
	}
	defer os.Remove(temporary.Name())
	count, err := io.Copy(temporary, source)
	if err == nil && size >= 0 && count != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = temporary.Sync()
	}
	closeErr := temporary.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return usererror.Russian("Сохранение не завершилось. Исходный файл не перезаписан. Проверьте свободное место или подключение и повторите попытку.")
	}
	if err = os.Rename(temporary.Name(), destination); err != nil {
		return usererror.Russian("Не удалось сохранить файл в выбранном месте. Исходный файл не перезаписан.")
	}
	return nil
}

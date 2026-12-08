package workbench

import (
	"encoding/json"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type Favorite struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	FolderID string `json:"folder_id"`
}
type FavoriteFolder struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}
type Favorites struct {
	Items   []Favorite       `json:"items"`
	Folders []FavoriteFolder `json:"folders"`
}

// favoriteStore is the profile's bookmarks: one file, read and changed under
// one lock by the desktop and by a paired phone alike. It needs nothing else
// of the workbench.
type favoriteStore struct {
	once sync.Once
	mu   sync.Mutex
	file string
}

// favorites returns the Server's bookmarks. Servers are also made as plain
// values, so the store is set up on first use.
func (s *Server) favorites() *favoriteStore {
	s.favoriteStore.once.Do(func() { s.favoriteStore.file = filepath.Join(s.profile, "favorites.json") })
	return &s.favoriteStore
}

func (c *favoriteStore) read() (Favorites, error) {
	f := Favorites{Items: []Favorite{}, Folders: []FavoriteFolder{}}
	b, err := os.ReadFile(c.file)
	if os.IsNotExist(err) {
		return f, nil
	}
	if err != nil {
		return f, usererror.Russian("Не удалось прочитать закладки. Проверьте права доступа к каталогу конфигурации.")
	}
	if json.Unmarshal(b, &f) != nil {
		return f, usererror.Russian("Не удалось прочитать файл закладок. Сохраните файл, исправьте проблему и повторите попытку.")
	}
	if f.Items == nil {
		f.Items = []Favorite{}
	}
	if f.Folders == nil {
		f.Folders = []FavoriteFolder{}
	}
	return f, nil
}

type favoriteChange struct {
	Action   string `json:"action"`
	ID       string `json:"id"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	FolderID string `json:"folder_id"`
}

func (s *Server) serveFavorites(w http.ResponseWriter, r *http.Request) {
	var change *favoriteChange
	if r.Method == http.MethodPost {
		change = &favoriteChange{}
		if !readJSON(w, r, change) {
			return
		}
	}
	var f Favorites
	var err error
	if r.URL.Path == "/api/mobile/browser/favorites" {
		s.account.mu.Lock()
		s.phones.mu.Lock()
		if !s.mobileAuthorized(r.Context()) || !s.phones.pairedRequestLocked(r) {
			s.phones.mu.Unlock()
			s.account.mu.Unlock()
			russianHTTPError(w, "Перед открытием закладок подключитесь с помощью кода сопряжения или QR-кода на компьютере.", http.StatusForbidden)
			return
		}
		f, err = s.favorites().change(change)
		s.phones.mu.Unlock()
		s.account.mu.Unlock()
	} else {
		f, err = s.favorites().change(change)
	}
	if err != nil {
		requestError(w, err)
		return
	}
	jsonReply(w, f)
}

// change reads the latest collection and, given a change, applies and saves
// it, all under the store's lock.
func (c *favoriteStore) change(input *favoriteChange) (Favorites, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, err := c.read()
	if err != nil || input == nil {
		return f, err
	}
	input.Title = strings.TrimSpace(input.Title)
	input.URL = strings.TrimSpace(input.URL)
	itemIndex := slices.IndexFunc(f.Items, func(item Favorite) bool { return item.ID == input.ID })
	folderIndex := slices.IndexFunc(f.Folders, func(folder FavoriteFolder) bool { return folder.ID == input.ID })
	switch input.Action {
	case "save", "save_folder":
		if input.Title == "" || len(input.Title) > 1000 {
			return f, usererror.Russian("Введите имя. Если оно превышает допустимую длину, сократите его.")
		}
		if input.Action == "save_folder" {
			if input.ID == "" {
				f.Folders = append(f.Folders, FavoriteFolder{ID: randomToken()[:24], Title: input.Title})
			} else if folderIndex >= 0 {
				f.Folders[folderIndex].Title = input.Title
			} else {
				return f, usererror.Russian("Папка закладок больше не существует. Откройте закладки снова.")
			}
			break
		}
		u, parseErr := url.Parse(input.URL)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || len(input.URL) > 16384 {
			return f, usererror.Russian("Адрес закладки должен быть URL HTTP или HTTPS без имени пользователя и пароля.")
		}
		if input.FolderID != "" && !slices.ContainsFunc(f.Folders, func(folder FavoriteFolder) bool { return folder.ID == input.FolderID }) {
			return f, usererror.Russian("Выбранная папка закладок больше не существует. Выберите папку снова.")
		}
		if input.ID == "" {
			// Repeated clicks on a page's star update its existing favorite.
			itemIndex = slices.IndexFunc(f.Items, func(item Favorite) bool { return item.URL == input.URL })
			if itemIndex >= 0 {
				input.ID = f.Items[itemIndex].ID
			} else {
				input.ID = randomToken()[:24]
			}
		} else if itemIndex < 0 {
			return f, usererror.Russian("Закладка больше не существует. Откройте закладки снова.")
		}
		item := Favorite{ID: input.ID, Title: input.Title, URL: input.URL, FolderID: input.FolderID}
		if itemIndex < 0 {
			f.Items = append(f.Items, item)
		} else {
			f.Items[itemIndex] = item
		}
	case "delete":
		if itemIndex >= 0 {
			f.Items = slices.Delete(f.Items, itemIndex, itemIndex+1)
		}
	case "delete_folder":
		if folderIndex >= 0 {
			f.Folders = slices.Delete(f.Folders, folderIndex, folderIndex+1)
			for i := range f.Items {
				if f.Items[i].FolderID == input.ID {
					f.Items[i].FolderID = ""
				}
			}
		}
	default:
		return f, usererror.Russian("Неизвестная операция с закладками.")
	}
	if err := writePrivate(c.file, f); err != nil {
		return f, usererror.Russian("Не удалось сохранить закладки. Проверьте свободное место и права доступа, затем повторите попытку.")
	}
	return f, nil
}

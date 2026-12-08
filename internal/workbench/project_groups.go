package workbench

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Workspace is the stable default directory and preserves transcript identity.
// Paths remain the individual host grants; groups only associate those grants.
type projectGroup struct {
	Workspace string   `json:"workspace"`
	Name      string   `json:"name"`
	Folders   []string `json:"folders"`
}

func (s *Server) readSharedProjects() (sharedProjects, error) {
	var saved sharedProjects
	data, err := os.ReadFile(filepath.Join(s.profile, "projects.json"))
	if os.IsNotExist(err) {
		return saved, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	return saved, err
}

func (s *Server) projectGroups() ([]projectGroup, error) {
	saved, err := s.readSharedProjects()
	if err != nil {
		return nil, err
	}
	paths, err := s.projectPaths()
	if err != nil {
		return nil, err
	}
	groups := []projectGroup{}
	covered := map[string]bool{}
	for _, group := range saved.Groups {
		if !slices.Contains(paths, group.Workspace) {
			continue
		}
		folders := []string{group.Workspace}
		for _, folder := range group.Folders {
			if slices.Contains(paths, folder) && !slices.Contains(folders, folder) {
				folders = append(folders, folder)
			}
		}
		group.Folders = folders
		groups = append(groups, group)
		for _, folder := range folders {
			covered[folder] = true
		}
	}
	for _, path := range paths {
		if !covered[path] {
			groups = append(groups, projectGroup{Workspace: path, Name: filepath.Base(path), Folders: []string{path}})
		}
	}
	return groups, nil
}

func (s *Server) projectFolders(workspace string) ([]string, error) {
	groups, err := s.projectGroups()
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if slices.Contains(group.Folders, workspace) {
			return group.Folders, nil
		}
	}
	return []string{workspace}, nil
}

func (s *Server) projectAdditionalDirectories(workspace string) ([]string, error) {
	folders, err := s.projectFolders(workspace)
	if err != nil {
		return nil, err
	}
	var directories []string
	for _, folder := range folders {
		if folder == workspace {
			continue
		}
		if _, err := s.projectWorkspace(folder); err != nil {
			return nil, err
		}
		directory := guestPath(folder)
		directories = append(directories, directory)
	}
	return directories, nil
}

func (s *Server) projectConnectionError(w http.ResponseWriter, err error) {
	var failure *projectShareError
	if errors.As(err, &failure) && failure.Recovery != "" {
		w.Header().Set("X-Cage-Recovery", failure.Recovery)
	}
	requestError(w, err)
}

func (s *Server) saveProject(w http.ResponseWriter, r *http.Request) {
	var input projectGroup
	if !readJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || utf8.RuneCountInString(input.Name) > 100 || strings.ContainsAny(input.Name, "\x00\r\n") || len(input.Folders) == 0 || len(input.Folders) > 32 {
		russianHTTPError(w, "Укажите название проекта и добавьте от 1 до 32 папок.", http.StatusBadRequest)
		return
	}
	if !s.lockProjectOperation(r.Context()) {
		http.Error(w, "另一个操作仍在进行，请稍候", http.StatusConflict)
		return
	}
	defer s.op.Unlock()
	s.mu.Lock()
	ready, closing := s.ready, s.closing
	s.mu.Unlock()
	if closing || s.busy() {
		russianHTTPError(w, "Среда ещё не готова или занята другой операцией. Повторите попытку позже.", http.StatusConflict)
		return
	}
	saved, err := s.readSharedProjects()
	if err != nil {
		requestError(w, err)
		return
	}
	groups, err := s.projectGroups()
	if err != nil {
		requestError(w, err)
		return
	}
	var previous *projectGroup
	if input.Workspace != "" {
		for _, group := range groups {
			if group.Workspace == input.Workspace {
				value := group
				previous = &value
				break
			}
		}
	}
	renameOnly := false
	if previous != nil {
		unique := []string{}
		for _, folder := range input.Folders {
			if !slices.Contains(unique, folder) {
				unique = append(unique, folder)
			}
		}
		if len(unique) == len(previous.Folders) {
			renameOnly = true
			for _, folder := range unique {
				if !slices.Contains(previous.Folders, folder) {
					renameOnly = false
					break
				}
			}
		}
	}
	// A rename is stored with the saved projects. A temporary client share
	// lives only while its client is connected and must not be persisted.
	if renameOnly && slices.ContainsFunc(previous.Folders, isClientMountPath) {
		russianHTTPError(w, "Управляйте временным общим доступом клиента отдельно.", http.StatusBadRequest)
		return
	}
	if !renameOnly && !ready {
		russianHTTPError(w, "Среда ещё не готова или занята другой операцией. Повторите попытку позже.", http.StatusConflict)
		return
	}
	// Validate every directory before opening any transport, including aliases.
	folders := []string{}
	if renameOnly {
		folders = slices.Clone(previous.Folders)
	} else {
		for _, folder := range input.Folders {
			if isClientMountPath(folder) {
				russianHTTPError(w, "Управляйте временным общим доступом клиента отдельно.", http.StatusBadRequest)
				return
			}
			path, err := validateWorkspace(folder, s.profile)
			if err != nil {
				requestError(w, err)
				return
			}
			if !slices.Contains(folders, path) {
				folders = append(folders, path)
			}
		}
	}
	if input.Workspace != "" {
		if previous == nil || !slices.Contains(folders, input.Workspace) {
			russianHTTPError(w, "Сохраните папку проекта по умолчанию, чтобы пользоваться существующей историей сессий.", http.StatusBadRequest)
			return
		}
	} else {
		input.Workspace = folders[0]
		if slices.ContainsFunc(saved.Groups, func(g projectGroup) bool { return g.Workspace == input.Workspace }) {
			russianHTTPError(w, "Папка по умолчанию уже входит в другой проект. Откройте этот проект для редактирования.", http.StatusBadRequest)
			return
		}
	}
	for _, group := range groups {
		if group.Workspace == input.Workspace {
			continue
		}
		for _, folder := range folders {
			// An existing single-folder project can join this group. Named or
			// multi-folder groups must be edited explicitly to avoid stealing them.
			if slices.Contains(group.Folders, folder) && slices.ContainsFunc(saved.Groups, func(g projectGroup) bool { return g.Workspace == group.Workspace }) {
				http.Error(w, "文件夹已绑定到项目“"+group.Name+"”，请先从该项目解绑", http.StatusBadRequest)
				return
			}
		}
	}
	removed := []string{}
	if previous != nil {
		for _, folder := range previous.Folders {
			if !slices.Contains(folders, folder) {
				removed = append(removed, folder)
			}
		}
	}
	var affected []string
	if len(removed) > 0 {
		affected = previous.Folders
	}
	if err := s.checkProjectFoldersIdle(r.Context(), affected, true); err != nil {
		writeAppError(w, err, http.StatusConflict)
		return
	}
	if !renameOnly {
		// Failed creation must not leave new, invisible directory transports alive.
		s.mu.Lock()
		initialShares := make(map[string]*projectShare, len(folders))
		for _, folder := range folders {
			initialShares[folder] = s.projectShares[folder]
		}
		s.mu.Unlock()
		committed := false
		defer func() {
			if committed {
				return
			}
			var created []string
			s.mu.Lock()
			for _, folder := range folders {
				if initialShares[folder] == nil && s.projectShares[folder] != nil {
					created = append(created, folder)
				}
			}
			s.mu.Unlock()
			s.detachProjectFolders(created)
		}()
		for _, folder := range folders {
			if err := s.ensureProjectShare(folder); err != nil {
				s.projectConnectionError(w, err)
				return
			}
		}
		defer func() {
			if committed {
				s.detachProjectFolders(removed)
			}
		}()
		input.Folders = append([]string{input.Workspace}, slices.DeleteFunc(slices.Clone(folders), func(p string) bool { return p == input.Workspace })...)
		// Preserve the legacy current grant even when it was never in paths.
		paths, err := s.projectPaths()
		if err != nil {
			requestError(w, err)
			return
		}
		saved.Paths = slices.DeleteFunc(paths, func(p string) bool { return isClientMountPath(p) || slices.Contains(removed, p) })
		for _, folder := range folders {
			if !slices.Contains(saved.Paths, folder) {
				saved.Paths = append(saved.Paths, folder)
			}
		}
		index := slices.IndexFunc(saved.Groups, func(g projectGroup) bool { return g.Workspace == input.Workspace })
		if index >= 0 {
			saved.Groups[index] = input
		} else {
			saved.Groups = append(saved.Groups, input)
		}
		// A removed member may be the legacy current selection. Change it before
		// dropping its grant so projectPaths cannot resurrect it.
		if err := s.replaceRemovedWorkspace(removed, input.Workspace); err != nil {
			requestError(w, err)
			return
		}
		if err := writePrivate(filepath.Join(s.profile, "projects.json"), saved); err != nil {
			requestError(w, err)
			return
		}
		committed = true
		jsonReply(w, input)
		return
	}
	input.Folders = append([]string{input.Workspace}, slices.DeleteFunc(slices.Clone(folders), func(p string) bool { return p == input.Workspace })...)
	paths, err := s.projectPaths()
	if err != nil {
		requestError(w, err)
		return
	}
	saved.Paths = slices.DeleteFunc(paths, isClientMountPath)
	for _, folder := range folders {
		if !slices.Contains(saved.Paths, folder) {
			saved.Paths = append(saved.Paths, folder)
		}
	}
	index := slices.IndexFunc(saved.Groups, func(g projectGroup) bool { return g.Workspace == input.Workspace })
	if index >= 0 {
		saved.Groups[index] = input
	} else {
		saved.Groups = append(saved.Groups, input)
	}
	if err := writePrivate(filepath.Join(s.profile, "projects.json"), saved); err != nil {
		requestError(w, err)
		return
	}
	jsonReply(w, input)
}

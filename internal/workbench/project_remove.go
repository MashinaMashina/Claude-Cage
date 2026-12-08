package workbench

import (
	"context"
	"encoding/json"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"net/http"
	"os"
	"path/filepath"
	"slices"
)

func (s *Server) removeProject(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Workspace string `json:"workspace"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !s.op.TryLock() {
		http.Error(w, "另一个操作仍在进行，请稍候", http.StatusConflict)
		return
	}
	defer s.op.Unlock()
	s.mu.Lock()
	closing, ready, preferences := s.closing, s.ready, s.preferences
	s.mu.Unlock()
	if closing || s.busy() {
		russianHTTPError(w, "Среда занята другой операцией. Повторите попытку позже.", http.StatusConflict)
		return
	}
	path := input.Workspace
	if path == "" || isClientMountPath(path) {
		russianHTTPError(w, "Выберите добавленный проект. Чтобы отключить общий доступ клиента, воспользуйтесь командой «Прекратить общий доступ».", http.StatusBadRequest)
		return
	}
	projects, err := s.projectPaths()
	if err != nil {
		requestError(w, err)
		return
	}
	if !slices.Contains(projects, path) {
		jsonReply(w, map[string]string{"workspace": s.workspace()})
		return
	}
	if !ready {
		running, err := controllerVMState(s.profile)
		if err != nil || running {
			russianHTTPError(w, "Среда ещё работает или её состояние не удалось определить. Восстановите соединение либо сохраните работу и остановите среду перед удалением проекта.", http.StatusConflict)
			return
		}
	}
	folders, err := s.projectFolders(path)
	if err != nil {
		requestError(w, err)
		return
	}
	if err := s.checkProjectFoldersIdle(r.Context(), folders, ready); err != nil {
		writeAppError(w, err, http.StatusConflict)
		return
	}
	var saved sharedProjects
	filename := filepath.Join(s.profile, "projects.json")
	data, err := os.ReadFile(filename)
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil && !os.IsNotExist(err) {
		requestError(w, err)
		return
	}
	if slices.Contains(folders, preferences.Workspace) {
		// Preserve a legacy current grant before changing the selection. If a
		// later write fails, a retry can still find and remove this project.
		if !slices.Contains(saved.Paths, preferences.Workspace) {
			saved.Paths = append(saved.Paths, preferences.Workspace)
			if err = writePrivate(filename, saved); err != nil {
				requestError(w, err)
				return
			}
		}
		preferences.Workspace = ""
		for _, project := range projects {
			if !slices.Contains(folders, project) && !isClientMountPath(project) {
				preferences.Workspace = project
				break
			}
		}
		if err = writePrivate(filepath.Join(s.profile, "workbench.json"), preferences); err != nil {
			requestError(w, err)
			return
		}
		s.mu.Lock()
		s.preferences.Workspace = preferences.Workspace
		s.mu.Unlock()
	}
	deleteProject := func(value string) bool { return slices.Contains(folders, value) }
	saved.Paths = slices.DeleteFunc(saved.Paths, deleteProject)
	saved.Groups = slices.DeleteFunc(saved.Groups, func(g projectGroup) bool { return slices.Contains(folders, g.Workspace) })
	if err = writePrivate(filename, saved); err != nil {
		requestError(w, err)
		return
	}
	s.detachProjectFolders(folders)
	jsonReply(w, map[string]string{"workspace": s.workspace()})
}

func (s *Server) checkProjectFoldersIdle(ctx context.Context, folders []string, ready bool) error {
	if len(folders) == 0 {
		return nil
	}
	s.mu.Lock()
	preferences := s.preferences
	for use := range s.hostCLIUses {
		for _, folder := range folders {
			if slices.Contains(use.folders, folder) || slices.Contains(use.extra, folder) {
				s.mu.Unlock()
				return usererror.Russian("Завершите команды Cage, использующие этот каталог, перед удалением проекта.")
			}
		}
	}
	s.mu.Unlock()
	projects, err := s.projectPaths()
	if err != nil {
		return err
	}
	for _, terminal := range s.terminals.snapshot() {
		if slices.Contains(folders, terminal["workspace"].(string)) && terminal["closed"] != true {
			return usererror.Russian("Закройте терминалы проекта перед его удалением. История сессий сохранится.")
		}
	}
	if ready && sharedCLILauncher(claudeTerminalCommand(preferences)) {
		granted := make(map[string]bool, len(projects))
		for _, project := range projects {
			granted[project] = true
		}
		_, err = s.mobileCLI.summaries(s.profile, granted, false)
		if err == nil {
			err = s.discoverTerminalConversations(ctx, projects)
		}
		if err != nil {
			return usererror.Russian("Не удалось проверить работающие сессии. Восстановите подключение либо сохраните работу и остановите среду перед удалением проекта.")
		}
	}
	s.mobileCLI.mu.Lock()
	active := false
	for _, run := range s.mobileCLI.active {
		active = active || slices.Contains(folders, run.record.Workspace)
	}
	for id, running := range s.mobileCLI.running {
		active = active || ready && running && slices.Contains(folders, s.mobileCLI.catalog[id].Workspace)
	}
	s.mobileCLI.mu.Unlock()
	if active {
		return usererror.Russian("Завершите работающие сессии проекта перед его удалением. История сессий сохранится.")
	}
	if ready {
		body, err := s.browserAction(ctx, "tabs", nil)
		var browser struct {
			Tabs []struct {
				Kind      string `json:"kind"`
				Workspace string `json:"workspace"`
			} `json:"tabs"`
		}
		if err != nil || json.Unmarshal(body, &browser) != nil || browser.Tabs == nil {
			return usererror.Russian("Не удалось проверить состояние редактора файлов. Восстановите подключение к браузеру либо сохраните работу и остановите среду перед удалением проекта.")
		}
		for _, tab := range browser.Tabs {
			if tab.Kind == "editor" && slices.Contains(folders, tab.Workspace) {
				return usererror.Russian("Сохраните файлы и закройте редактор проекта перед его удалением.")
			}
		}
	}
	return nil
}

func (s *Server) detachProjectFolders(folders []string) {
	for _, folder := range folders {
		s.mu.Lock()
		share := s.projectShares[folder]
		delete(s.projectShares, folder)
		s.mu.Unlock()
		if share != nil {
			share.close()
		}
		s.setProjectError(folder, nil)
	}
}

func (s *Server) replaceRemovedWorkspace(removed []string, replacement string) error {
	s.mu.Lock()
	preferences := s.preferences
	s.mu.Unlock()
	if !slices.Contains(removed, preferences.Workspace) {
		return nil
	}
	preferences.Workspace = replacement
	if err := writePrivate(filepath.Join(s.profile, "workbench.json"), preferences); err != nil {
		return err
	}
	s.mu.Lock()
	s.preferences.Workspace = replacement
	s.mu.Unlock()
	return nil
}

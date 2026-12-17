package workbench

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Lee-xeo/Claude-Cage/internal/controlapi"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
)

func (s *Server) mobileCLIRoutes(mux desktopclient.RouteRegistrar) {
	// Desktop history follows the selected local or SSH host. Mobile routes
	// remain pinned to the paired computer by the remote gateway.
	mux.HandleFunc("GET /api/cli/sessions", s.mobileSessions)
	mux.HandleFunc("GET /api/cli/sessions/{id}", s.mobileSessionView)
	mux.HandleFunc("POST /api/cli/sessions/{id}/open", s.mobileOpenTerminal)
	mux.HandleFunc("POST /api/cli/sessions/{id}/continue", s.mobileContinueTerminal)
	mux.HandleFunc("POST /api/cli/sessions/{id}/metadata", s.mobileSessionMetadata)
	mux.HandleFunc("POST /api/cli/sessions/{id}/account", s.mobileSessionAccount)
	mux.HandleFunc("POST /api/cli/sessions/{id}/archive", s.mobileArchiveSession)
	mux.HandleFunc("POST /api/cli/sessions/{id}/restore", s.mobileRestoreSession)
	mux.HandleFunc("POST /api/cli/sessions/{id}/purge", s.mobilePurgeSession)
	mux.HandleFunc("GET /api/mobile/cli/projects", s.mobileProjects)
	mux.HandleFunc("GET /api/mobile/cli/sessions", s.mobileSessions)
	mux.HandleFunc("POST /api/mobile/cli/sessions", s.mobileNewSession)
	mux.HandleFunc("GET /api/mobile/cli/sessions/{id}", s.mobileSessionView)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/media", s.mobileSessionMedia)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/messages", s.mobileMessage)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/stop", s.mobileStop)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/approval", s.mobileApprovalResponse)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/open", s.mobileOpenTerminal)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/continue", s.mobileContinueTerminal)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/metadata", s.mobileSessionMetadata)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/account", s.mobileSessionAccount)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/delete", s.mobileArchiveSession)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/archive", s.mobileArchiveSession)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/restore", s.mobileRestoreSession)
	mux.HandleFunc("POST /api/mobile/cli/sessions/{id}/purge", s.mobilePurgeSession)
}

func (s *Server) mobileOpenTerminal(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Automatic bool `json:"automatic"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	s.connectTerminal(w, r, input.Automatic, false)
}

func (s *Server) mobileContinueTerminal(w http.ResponseWriter, r *http.Request) {
	var input struct{}
	if !readJSON(w, r, &input) {
		return
	}
	s.connectTerminal(w, r, true, true)
}

func (s *Server) connectTerminal(w http.ResponseWriter, r *http.Request, automatic, explicitContinue bool) {
	s.mobileConnectMu.Lock()
	defer s.mobileConnectMu.Unlock()
	view, ok := s.authorizedMobileSession(w, r)
	if !ok {
		return
	}
	if view.Paused {
		if explicitContinue {
			s.continuePausedTerminal(w, r, view.ID)
		} else {
			jsonReply(w, view)
		}
		return
	}
	if !s.isTerminalConversation(view.ID) {
		if err := s.promoteMobileConversation(r.Context(), view.ID); err != nil {
			writeAppError(w, err, 409)
			return
		}
	}
	s.mobileCLI.mu.Lock()
	record, err := s.mobileCLI.record(s.profile, view.ID)
	s.mobileCLI.mu.Unlock()
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать сеанс", 500)
		return
	}
	existing := s.recordTerminal(record)
	needsTerminal := existing == nil || !existing.ownsConversation()
	// A concurrent phone/desktop click may arrive after the job has already
	// taken the foreground. Do not hand off or relaunch this managed session.
	if explicitContinue && view.Running && record.Connection != "" && !needsTerminal {
		jsonReply(w, view)
		return
	}
	if needsTerminal {
		s.mu.Lock()
		launcher := claudeTerminalCommand(s.preferences)
		s.mu.Unlock()
		if !sharedCLILauncher(launcher) || record.Launcher != "" && launcher != record.Launcher {
			russianHTTPError(w, "Команда запуска на компьютере отличается от команды исходного сеанса. Восстановите исходную конфигурацию и повторите попытку", 422)
			return
		}
	}
	if (record.Resume || record.Connection != "") && needsTerminal {
		var state struct {
			Running      bool   `json:"running"`
			Paused       bool   `json:"paused"`
			ChannelReady bool   `json:"channel_ready"`
			Error        string `json:"error"`
		}
		mode := "active"
		if automatic {
			if err := s.terminals.canStart(); err != nil {
				writeAppError(w, err, 409)
				return
			}
			mode = "handoff"
		}
		query := map[string]any{"cli_id": record.CLIID, "config": record.GuestConfig, "workspace": record.GuestWorkspace}
		if automatic {
			record.bindTerminalWorktree(query)
		}
		if err := s.runCLIChannel(r.Context(), mode, query, &state); err != nil {
			writeAppError(w, err, 503)
			return
		}
		if state.Error != "" {
			http.Error(w, state.Error, 409)
			return
		}
		if state.Paused {
			if explicitContinue {
				s.continuePausedTerminal(w, r, view.ID)
			} else {
				view.Paused, view.Running, view.Active, view.CanSend = true, true, false, new(bool)
				jsonReply(w, view)
			}
			return
		}
		if state.Running {
			if automatic {
				if state.ChannelReady {
					var result struct {
						OK bool `json:"ok"`
					}
					resume := resumeChannelRequest(record)
					if err := s.runCLIChannel(r.Context(), "rpc", resume, &result); err != nil || !result.OK {
						russianHTTPError(w, "Восстановление сеанса ещё не завершилось. Повторите попытку", 503)
						return
					}
				} else {
					view.ConnectionNotice = "其他窗口占用中，退出原会话后可接续"
				}
				view.ConnectionWaiting = true
				jsonReply(w, view)
				return
			}
			russianHTTPError(w, "Исходный сеанс ещё открыт в терминале компьютера. Завершите в нём Claude Code, затем продолжите этот сеанс", 409)
			return
		}
	}
	terminal, err := s.createTerminal(terminalRequest{TerminalRequest: controlapi.TerminalRequest{Workspace: view.Workspace, Kind: "claude"}, sharedID: view.ID, requestContext: r.Context()})
	if err != nil {
		writeAppError(w, err, 409)
		return
	}
	view.DesktopTerminalID = terminal.id
	if automatic {
		view, err = s.terminalConversationView(r.Context(), view.ID)
		if err != nil {
			writeAppError(w, err, 503)
			return
		}
	}
	jsonReply(w, view)
}

// Only a deliberate continue request may transfer the guest's foreground
// process group. Serialize with close/archive and bind to the host record
// again after admission; a phone never supplies a PID or terminal identity.
func (s *Server) continuePausedTerminal(w http.ResponseWriter, r *http.Request, id string) {
	s.op.Lock()
	defer s.op.Unlock()
	s.account.mu.Lock()
	authorized := s.mobileAuthorized(r.Context())
	s.account.mu.Unlock()
	if !authorized {
		http.Error(w, errMobileLocked.Error(), http.StatusLocked)
		return
	}
	s.mobileCLI.mu.Lock()
	record, err := s.mobileCLI.record(s.profile, id)
	s.mobileCLI.mu.Unlock()
	if err != nil || record.Deleted || record.Archived || !record.Terminal || record.Connection == "" {
		http.Error(w, "terminal_unavailable", http.StatusConflict)
		return
	}
	query := map[string]string{"cli_id": record.CLIID, "config": record.GuestConfig,
		"workspace": record.GuestWorkspace, "connection": record.Connection}
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := s.runCLIChannel(r.Context(), "continue", query, &result); err != nil {
		writeAppError(w, err, http.StatusServiceUnavailable)
		return
	}
	if !result.OK {
		if result.Error != "terminal_conflict" {
			result.Error = "terminal_unavailable"
		}
		http.Error(w, result.Error, http.StatusConflict)
		return
	}
	s.invalidateConversationDiscovery()
	view, err := s.terminalConversationView(r.Context(), id)
	if err != nil {
		writeAppError(w, err, http.StatusServiceUnavailable)
		return
	}
	jsonReply(w, view)
}

func (s *Server) mobileApprovalResponse(w http.ResponseWriter, r *http.Request) {
	view, ok := s.authorizedMobileSession(w, r)
	if !ok {
		return
	}
	var input struct {
		TurnID     string `json:"request_id"`
		ApprovalID string `json:"approval_id"`
		Allow      *bool  `json:"allow"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !mobileID(input.TurnID) || !mobileID(input.ApprovalID) || input.Allow == nil {
		russianHTTPError(w, "Требуется полное подтверждение действия", 400)
		return
	}
	if s.isTerminalConversation(view.ID) {
		if len(view.Turns) == 0 || view.Turns[len(view.Turns)-1].ID != input.TurnID {
			russianHTTPError(w, "Запрос подтверждения изменился. Обновите сеанс", 409)
			return
		}
		result, err := s.terminalConversationAction(r.Context(), view.ID, map[string]any{"action": "approve", "approval_id": input.ApprovalID, "allow": *input.Allow})
		if err != nil {
			writeAppError(w, err, 409)
			return
		}
		jsonReply(w, result)
		return
	}
	// Serialize the actual decision with explicit account locking. Do not
	// retain either mutex while writing the HTTP response.
	s.account.mu.Lock()
	if !s.mobileAuthorized(r.Context()) {
		s.account.mu.Unlock()
		http.Error(w, "请先解锁 Cage", 423)
		return
	}
	m := &s.mobileCLI
	m.mu.Lock()
	run := m.active[view.ID]
	if run != nil && run.pending != nil && run.pending.ctx.Err() == nil {
		turn := &run.record.Turns[len(run.record.Turns)-1]
		if turn.ID == input.TurnID && turn.Status == "running" && turn.Approval != nil && turn.Approval.ID == input.ApprovalID {
			run.pending.reply <- *input.Allow
			run.pending = nil
			turn.Approval = nil
			run.record.changed()
			view = run.record.snapshot()
			m.mu.Unlock()
			s.account.mu.Unlock()
			jsonReply(w, view)
			return
		}
	}
	m.mu.Unlock()
	s.account.mu.Unlock()
	russianHTTPError(w, "Запрос завершился или обработан с другого устройства. Обновите сеанс", 409)
}
func (s *Server) mobileProjects(w http.ResponseWriter, r *http.Request) {
	groups, err := s.projectGroups()
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать доступные проекты", 500)
		return
	}
	projects := []map[string]any{}
	for _, group := range groups {
		projects = append(projects, map[string]any{"path": group.Workspace, "name": group.Name, "folders": group.Folders})
	}
	s.mu.Lock()
	ready := s.ready && !s.closing
	shared := sharedCLILauncher(claudeTerminalCommand(s.preferences))
	s.mu.Unlock()
	name, _ := os.Hostname()
	jsonReply(w, map[string]any{"projects": projects, "ready": ready, "host": name, "shared_sessions": shared})
}
func (s *Server) mobileSessions(w http.ResponseWriter, r *http.Request) {
	paths, err := s.projectPaths()
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать доступные проекты", 500)
		return
	}
	granted := map[string]bool{}
	for _, path := range paths {
		granted[path] = true
	}
	archived := r.URL.Query().Get("archived") == "true"
	sessions, err := s.mobileCLI.summaries(s.profile, granted, archived)
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать историю сеанса CLI на компьютере", 500)
		return
	}
	var notice string
	if err := s.discoverTerminalConversationsCached(r.Context(), paths); err != nil {
		notice = err.Error()
	} else {
		sessions, err = s.mobileCLI.summaries(s.profile, granted, archived)
		if err != nil {
			russianHTTPError(w, "Не удалось прочитать историю сеанса CLI на компьютере", 500)
			return
		}
	}
	s.mu.Lock()
	ready := s.ready && !s.closing
	s.mu.Unlock()
	if !ready || notice != "" {
		for i := range sessions {
			sessions[i].Active = false
			sessions[i].Paused = false
		}
	}
	jsonReply(w, map[string]any{"sessions": sessions, "notice": notice})
}
func (s *Server) mobileNewSession(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID        string `json:"id"`
		Workspace string `json:"workspace"`
		Shared    bool   `json:"shared"` // Accepted for old clients; the host always creates a common session.
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !mobileID(input.ID) || input.Workspace == "" {
		russianHTTPError(w, "Укажите проект и действительный идентификатор создания сеанса", 400)
		return
	}
	workspace, err := s.projectWorkspace(input.Workspace)
	if err != nil {
		russianHTTPError(w, "Доступ к проекту отсутствует или проект недоступен", 403)
		return
	}
	s.mu.Lock()
	shared := sharedCLILauncher(claudeTerminalCommand(s.preferences))
	s.mu.Unlock()
	if !shared {
		russianHTTPError(w, "Текущая команда запуска не поддерживает связь с телефоном. Используйте claude или имя профиля ccs на компьютере", 409)
		return
	}
	s.account.mu.Lock()
	if !s.mobileAuthorized(r.Context()) {
		s.account.mu.Unlock()
		http.Error(w, errMobileLocked.Error(), 423)
		return
	}
	view, err := s.mobileCLI.create(s.profile, workspace, input.ID)
	s.account.mu.Unlock()
	if err != nil {
		russianHTTPError(w, "Не удалось создать сеанс. Проверьте идентификатор, диск и права доступа к каталогу", 409)
		return
	}
	// Older phones do not send shared. The host chooses the common session
	// implementation, so updating only the computer still fixes new sessions.
	if len(view.Turns) == 0 {
		if _, err := s.createTerminal(terminalRequest{TerminalRequest: controlapi.TerminalRequest{Workspace: workspace, Kind: "claude"}, sharedID: view.ID, requestContext: r.Context()}); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		s.mobileCLI.mu.Lock()
		record, err := s.mobileCLI.record(s.profile, view.ID)
		if err == nil {
			view = record.snapshot()
		}
		s.mobileCLI.mu.Unlock()
	}
	jsonReply(w, view)
}
func (s *Server) authorizedMobileSession(w http.ResponseWriter, r *http.Request) (mobileSession, bool) {
	view, terminal, ok := s.authorizedMobileSessionRecord(w, r)
	if !ok {
		return view, false
	}
	if view.Archived {
		russianHTTPError(w, "Сеанс в архиве. Восстановите его в разделе «Архив сеансов»", http.StatusGone)
		return view, false
	}
	if terminal {
		var err error
		view, err = s.terminalConversationView(r.Context(), view.ID)
		if err != nil {
			writeAppError(w, err, 503)
			return view, false
		}
	}
	return view, true
}

// List operations need only the host record; an ended guest terminal need not
// be reachable to rename, pin, or remove it.
func (s *Server) authorizedMobileSessionRecord(w http.ResponseWriter, r *http.Request) (mobileSession, bool, bool) {
	id := r.PathValue("id")
	m := &s.mobileCLI
	m.mu.Lock()
	record, err := m.record(s.profile, id)
	var view mobileSession
	if err == nil {
		if record.Deleted {
			err = os.ErrNotExist
		}
		view = record.snapshot()
	}
	m.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return view, false, false
	}
	if err != nil {
		russianHTTPError(w, "Не удалось прочитать историю сеанса CLI на компьютере", 500)
		return view, false, false
	}
	if _, err := s.projectWorkspace(view.Workspace); err != nil {
		russianHTTPError(w, "Доступ к проекту отсутствует или проект недоступен", 403)
		return view, false, false
	}
	return view, record.Terminal, true
}
func (s *Server) mobileSessionView(w http.ResponseWriter, r *http.Request) {
	view, ok := s.authorizedMobileSession(w, r)
	if !ok {
		return
	}
	if value := r.URL.Query().Get("after"); value != "" {
		revision, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			russianHTTPError(w, "Недействительная версия сеанса", 400)
			return
		}
		epoch := r.URL.Query().Get("epoch")
		if epoch != "" && !mobileID(epoch) {
			russianHTTPError(w, "Недействительный идентификатор сервиса", 400)
			return
		}
		if revision == view.Revision && (epoch == "" || epoch == view.Generation) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	jsonReply(w, view)
}
func (s *Server) mobileMessage(w http.ResponseWriter, r *http.Request) {
	view, ok := s.authorizedMobileSession(w, r)
	if !ok {
		return
	}
	var input struct {
		ID   string `json:"request_id"`
		Text string `json:"text"`
	}
	if !readJSON(w, r, &input, 72<<10) {
		return
	}
	if !mobileID(input.ID) || strings.TrimSpace(input.Text) == "" || len(input.Text) > mobilePromptLimit || !utf8.ValidString(input.Text) {
		russianHTTPError(w, "Нужны действительный идентификатор отправки и сообщение размером до 32 КиБ", 400)
		return
	}
	if s.isTerminalConversation(view.ID) {
		result, err := s.terminalConversationAction(r.Context(), view.ID, map[string]any{"action": "send", "request_id": input.ID, "text": input.Text})
		if err != nil {
			writeAppError(w, err, 409)
			return
		}
		jsonReply(w, result)
		return
	}
	result, err := s.submitMobileTurn(r.Context(), view.ID, input.ID, input.Text)
	if err != nil {
		if errors.Is(err, errTerminalBusy) {
			russianHTTPError(w, "Компьютер обрабатывает другой запрос. При повторной отправке используйте тот же идентификатор", http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, errMobileLocked) {
			writeAppError(w, err, http.StatusLocked)
			return
		}
		writeAppError(w, err, 409)
		return
	}
	jsonReply(w, result)
}
func (s *Server) mobileStop(w http.ResponseWriter, r *http.Request) {
	view, ok := s.authorizedMobileSession(w, r)
	if !ok {
		return
	}
	var input struct {
		ID string `json:"request_id"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !mobileID(input.ID) {
		russianHTTPError(w, "Некорректный идентификатор выполнения", 400)
		return
	}
	if s.isTerminalConversation(view.ID) {
		result, err := s.stopTerminalConversation(r.Context(), view, input.ID)
		if err != nil {
			writeAppError(w, err, 409)
			return
		}
		jsonReply(w, result)
		return
	}
	s.account.mu.Lock()
	if !s.mobileAuthorized(r.Context()) {
		s.account.mu.Unlock()
		http.Error(w, errMobileLocked.Error(), http.StatusLocked)
		return
	}
	result, err := s.stopMobileTurn(view.ID, input.ID)
	s.account.mu.Unlock()
	if err != nil {
		russianHTTPError(w, "Запуск не найден", 404)
		return
	}
	jsonReply(w, result)
}

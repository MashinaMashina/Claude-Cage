package workbench

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"al.essio.dev/pkg/shellescape"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/klauspost/compress/gzip"
)

//go:embed token_usage.py
var tokenUsageHelper string

type tokenUsageDay struct {
	Date     string `json:"date"`
	Model    string `json:"model"`
	Source   string `json:"source"`
	Client   string `json:"client,omitempty"`
	Input    int64  `json:"input_tokens"`
	Output   int64  `json:"output_tokens"`
	Read     int64  `json:"cache_read_input_tokens"`
	Write    int64  `json:"cache_creation_input_tokens"`
	Requests int64  `json:"requests"`
}

type tokenUsageSnapshot struct {
	Version   int             `json:"version"`
	UpdatedAt int64           `json:"updated_at"`
	Timezone  string          `json:"timezone"`
	Today     string          `json:"today"`
	Cutoff    float64         `json:"cutoff"`
	Pending   bool            `json:"pending"`
	Invalid   int64           `json:"invalid_records"`
	Days      []tokenUsageDay `json:"days"`
}

type tokenUsageState struct {
	Enabled  bool               `json:"enabled"`
	Cutoff   float64            `json:"cutoff"`
	Snapshot tokenUsageSnapshot `json:"snapshot"`
}

// tokenUsageService is the local usage statistics: the file they are kept
// in, their collection from the environment and their two requests. It has a
// lock of its own, takes the environment as a Guest, and asks the rest of the
// workbench two questions.
type tokenUsageService struct {
	once sync.Once
	mu   sync.Mutex
	// The file the statistics are kept in.
	file string
	// Where usage is read from.
	guest Guest
	// Whether the environment is up and current enough to be asked.
	available func() bool
	// The names shown for the account configurations usage is counted under.
	accountNames func() map[string]string
	// Stands in for the environment in tests.
	probe func(context.Context, float64, bool) (tokenUsageSnapshot, error)
}

// usage returns the Server's statistics. Servers are also made as plain
// values, so it is set up on first use.
func (s *Server) usage() *tokenUsageService {
	s.tokenUsage.once.Do(func() {
		s.tokenUsage.file = filepath.Join(s.profile, "token-usage.json")
		s.tokenUsage.guest = s.link()
		s.tokenUsage.available = s.tokenUsageAvailable
		s.tokenUsage.accountNames = s.tokenUsageAccountNames
	})
	return &s.tokenUsage
}

func (u *tokenUsageService) load() (tokenUsageState, error) {
	state := tokenUsageState{Enabled: true}
	data, err := os.ReadFile(u.file)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, usererror.Russian("Не удалось прочитать локальную статистику использования.")
	}
	if json.Unmarshal(data, &state) != nil {
		return state, usererror.Russian("Недопустимый формат локальной статистики. Исходный файл сохранён.")
	}
	return state, nil
}

func (s *Server) tokenUsageAvailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready && !s.closing && !s.guestUpdateRequired
}

// tokenUsageAccountNames lists what each account configuration is called.
func (s *Server) tokenUsageAccountNames() map[string]string {
	names := map[string]string{}
	s.claudeAccounts.mu.Lock()
	list, _ := s.loadClaudeAccounts()
	s.claudeAccounts.mu.Unlock()
	for _, account := range list.Accounts {
		if account.Source != "default" {
			label := account.Label
			if label == "" {
				label = "独立配置 " + account.ID[:min(6, len(account.ID))]
			}
			names[account.guestID()] = label
		}
	}
	return names
}

func (u *tokenUsageService) view(state tokenUsageState) any {
	sources := map[string]string{"default": "默认配置（归属未核验）", "unknown": "来源不明（重复历史）"}
	for id, name := range u.accountNames() {
		sources[id] = name
	}
	for _, day := range state.Snapshot.Days {
		if _, ok := sources[day.Source]; !ok {
			sources[day.Source] = "已移除的账号配置"
		}
	}
	return struct {
		tokenUsageState
		Available bool              `json:"available"`
		Sources   map[string]string `json:"sources"`
	}{state, u.available(), sources}
}

func (u *tokenUsageService) get(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	state, err := u.load()
	u.mu.Unlock()
	if err != nil {
		requestError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, u.view(state))
}

func (u *tokenUsageService) mutate(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Action  string `json:"action"`
		Enabled *bool  `json:"enabled"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	state, err := u.load()
	if err != nil {
		requestError(w, err)
		return
	}
	switch input.Action {
	case "refresh":
		if !state.Enabled {
			russianRequestError(w, "Локальный сбор статистики использования приостановлен.")
			return
		}
		if err = u.collect(r.Context(), &state, true); err != nil {
			requestError(w, err)
			return
		}
	case "configure":
		if input.Enabled == nil {
			russianRequestError(w, "Укажите, нужно ли включить локальный сбор статистики.")
			return
		}
		state.Enabled = *input.Enabled
	case "clear":
		// Apply to both stores before acknowledging. New requests alone can be
		// imported afterwards; retained transcripts are never removed or edited.
		state.Cutoff = float64(time.Now().UnixMilli()) / 1000
		state.Snapshot = tokenUsageSnapshot{Version: 1, Days: []tokenUsageDay{}}
		if err = writePrivate(u.file, state); err != nil {
			russianRequestError(w, "Не удалось сохранить точку начала нового подсчёта. Повторите попытку.")
			return
		}
		if err = u.collect(r.Context(), &state, false); err != nil {
			requestError(w, err)
			return
		}
	default:
		russianHTTPError(w, "Неизвестная операция со статистикой использования.", http.StatusBadRequest)
		return
	}
	if err = writePrivate(u.file, state); err != nil {
		russianRequestError(w, "Статистика использования ещё не сохранена. Повторите попытку.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, u.view(state))
}

func (u *tokenUsageService) collect(ctx context.Context, state *tokenUsageState, scan bool) error {
	if !u.available() {
		return usererror.Russian("Запустите среду и обновите её компоненты перед обновлением статистики.")
	}
	probe := u.probe
	if probe == nil {
		probe = func(ctx context.Context, cutoff float64, scan bool) (tokenUsageSnapshot, error) {
			return readTokenUsage(ctx, u.guest, cutoff, scan)
		}
	}
	snapshot, err := probe(ctx, state.Cutoff, scan)
	if err != nil {
		return usererror.Russian("Статистика использования Claude Code временно недоступна. Сохранённые данные не изменились.")
	}
	if snapshot.Version != 1 || snapshot.Days == nil {
		return usererror.Russian("Формат записей об использовании пока не поддерживается. Сохранённая статистика не изменилась.")
	}
	for _, d := range snapshot.Days {
		switch d.Client {
		case "", "unknown", "terminal", "desktop_code", "cowork", "ide", "automation", "remote", "other":
		default:
			return usererror.Russian("Проверка записи о запуске не прошла. Сохранённая статистика не изменилась.")
		}
		if _, e := time.Parse("2006-01-02", d.Date); e != nil || d.Input < 0 || d.Output < 0 || d.Read < 0 || d.Write < 0 || d.Requests < 0 || len(d.Model) > 128 || !(d.Source == "unknown" || validClaudeGuestID(d.Source)) {
			return usererror.Russian("Проверка записи об использовании не прошла. Сохранённая статистика не изменилась.")
		}
	}
	state.Snapshot = snapshot
	state.Cutoff = max(state.Cutoff, snapshot.Cutoff)
	return nil
}

var tokenUsageEncoded = func() string {
	var data bytes.Buffer
	w, _ := gzip.NewWriterLevel(&data, gzip.BestCompression)
	_, _ = w.Write([]byte(tokenUsageHelper))
	_ = w.Close()
	return cliTransport85(data.Bytes())
}()

func tokenUsageCommand() string {
	code := fmt.Sprintf("import base64,gzip;exec(compile(gzip.decompress(base64.b85decode('%s')),'<statistics>','exec'))", tokenUsageEncoded)
	return shellescape.QuoteCommand([]string{"python3", "-I", "-c", code})
}

// readTokenUsage asks the environment for the usage recorded since cutoff.
// It needs the environment and nothing else of the workbench.
func readTokenUsage(ctx context.Context, guest Guest, cutoff float64, scan bool) (tokenUsageSnapshot, error) {
	var result tokenUsageSnapshot
	input := map[string]any{"cutoff": cutoff, "scan": scan}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, _ := json.Marshal(input)
	// Collected every minute while the environment runs.
	output, _, err := guest.QuickInput(ctx, "exec "+tokenUsageCommand(), data, 4<<20)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return result, err
	}
	return result, nil
}

// watch collects once a minute while the environment can be asked, nothing
// else has it busy and the account is unlocked; a collection ends when the
// account locks.
func (u *tokenUsageService) watch(ctx context.Context, busy func() bool, access func() (context.Context, bool)) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if u.available() && !busy() {
			if epoch, ok := access(); ok && u.mu.TryLock() {
				state, err := u.load()
				if err == nil && state.Enabled {
					call, cancel := context.WithCancel(ctx)
					stop := context.AfterFunc(epoch, cancel)
					if u.collect(call, &state, true) == nil && call.Err() == nil {
						_ = writePrivate(u.file, state)
					}
					stop()
					cancel()
				}
				u.mu.Unlock()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

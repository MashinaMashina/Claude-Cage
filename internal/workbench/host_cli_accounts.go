package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

func (s *Server) cliPinnedAccount() (string, error) {
	data, err := os.ReadFile(filepath.Join(s.profile, "host-cli-account.json"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var record struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &record) != nil || record.ID != "" && !validClaudeID(record.ID) {
		return "", usererror.Russian("Недопустимая настройка аккаунта CLI. Восстановите автоматическое назначение командой cage account use auto.")
	}
	return record.ID, nil
}

func resolveCLIAccount(list claudeAccountList, selector string) (string, error) {
	if strings.TrimSpace(selector) == "" {
		return "", usererror.Russian("Укажите номер аккаунта из списка cage account list.")
	}
	// IDs and human-readable numbers remain stable across renames. Accept
	// the zero-padded number shown by the desktop as well as the CLI spelling.
	number, numberErr := strconv.ParseUint(strings.TrimPrefix(selector, "#"), 10, 32)
	for _, a := range list.Accounts {
		if a.ID == selector || numberErr == nil && number > 0 && uint64(a.Number) == number {
			return a.ID, nil
		}
	}
	if id, err := list.byCLIName(selector); err == nil {
		return id, nil
	}
	// Explicit account subcommands also accept an email or an old display label.
	var id string
	for _, a := range list.Accounts {
		if !strings.EqualFold(a.Email, selector) && a.Label != selector {
			continue
		}
		if id != "" {
			return "", usererror.Russian("Несколько аккаунтов имеют одинаковое имя. Используйте номер из списка cage account list.")
		}
		id = a.ID
	}
	if id == "" {
		return "", usererror.Russian("Аккаунт Claude не найден. Выполните cage account list.")
	}
	return id, nil
}

func namedCLIAccount(list claudeAccountList, name, expectedID string) (claudeSelection, error) {
	id, err := list.byCLIName(name)
	if err != nil {
		return claudeSelection{}, err
	}
	if expectedID != "" && expectedID != id {
		return claudeSelection{}, usererror.Russian("Аккаунт с этим именем изменился. Сверьтесь со списком cage account list и повторите попытку.")
	}
	return list.explicitCodeAccount(id)
}

func (s *Server) renameHostCLIAccount(ctx context.Context, selector, name string) error {
	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err != nil {
		return err
	}
	id, err := resolveCLIAccount(list, selector)
	if err != nil {
		return err
	}
	if err = list.renameCLIAccount(id, name); err != nil {
		return err
	}
	s.account.mu.Lock()
	defer s.account.mu.Unlock()
	if !s.mobileAuthorized(ctx) {
		return errMobileLocked
	}
	return s.saveClaudeAccounts(list)
}

func (s *Server) cliAccountRoster() (claudeAccountList, error) {
	s.claudeAccounts.mu.Lock()
	defer s.claudeAccounts.mu.Unlock()
	return s.loadClaudeAccounts()
}

func (s *Server) saveCLIAccount(ctx context.Context, id string, onlyIfUnpinned bool) error {
	s.account.mu.Lock()
	defer s.account.mu.Unlock()
	if !s.mobileAuthorized(ctx) {
		return errMobileLocked
	}
	if onlyIfUnpinned {
		pin, err := s.cliPinnedAccount()
		if err != nil || pin != "" {
			return err
		}
	}
	return writePrivate(filepath.Join(s.profile, "host-cli-account.json"), map[string]string{"id": id})
}

func (s *Server) cliAccountCommand(ctx context.Context, c *hostCLIConn, in hostCLIRequest) error {
	if in.Action == "rename-account" {
		if err := s.renameHostCLIAccount(ctx, in.Account, in.Name); err != nil {
			return err
		}
		return c.event(hostCLIEvent{Type: "exit", Message: "Имя аккаунта Cage сохранено."})
	}
	list, err := s.cliAccountRoster()
	if err != nil {
		return err
	}
	if in.Action == "resolve-name" {
		account, err := namedCLIAccount(list, in.Name, "")
		if err != nil {
			return err
		}
		if _, err = io.WriteString(hostCLIOutput{c, 'o'}, account.ID); err != nil {
			return err
		}
		return c.event(hostCLIEvent{Type: "exit"})
	}
	if in.Action == "account-status" {
		count := 0
		for _, a := range list.Accounts {
			if a.Status == "ready" && !a.CodeUnlinked {
				count++
			}
		}
		if _, err := fmt.Fprintf(hostCLIOutput{c, 'o'}, "Зарегистрированных аккаунтов Claude Code, готовых к работе: %d\n", count); err != nil {
			return err
		}
		return c.event(hostCLIEvent{Type: "exit"})
	}
	if in.Action == "use-account" {
		id := ""
		if in.Account != "auto" {
			id, err = resolveCLIAccount(list, in.Account)
			if err != nil {
				return err
			}
			a := list.find(id)
			if a.CodeUnlinked || a.Status != "ready" {
				return usererror.Russian("В выбранный аккаунт Claude Code ещё не выполнен вход.")
			}
		}
		if err = s.saveCLIAccount(ctx, id, false); err != nil {
			return err
		}
		return c.event(hostCLIEvent{Type: "exit", Message: "Выбор аккаунта для CLI сохранён."})
	}
	pin, err := s.cliPinnedAccount()
	if err != nil {
		return err
	}
	var b strings.Builder
	if pin == "" {
		b.WriteString("CLI использует правила распределения аккаунтов из рабочего пространства.\n")
	}
	if len(list.Accounts) == 0 {
		b.WriteString("Аккаунты Claude ещё не добавлены. Для входа выполните cage login.\n")
	}
	table := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	if len(list.Accounts) > 0 {
		fmt.Fprintln(table, "#\tID\tNAME\tEMAIL\tSTATUS")
	}
	for _, a := range list.Accounts {
		state := a.Status
		if a.CodeUnlinked {
			state = "требуется авторизация"
		}
		mark := ""
		if a.ID == pin {
			mark = " [CLI]"
		}
		fmt.Fprintf(table, "#%d\t%s\t%s\t%s\t%s%s\n", a.Number, a.ID, a.Name, a.Email, state, mark)
	}
	table.Flush()
	if _, err = (hostCLIOutput{c, 'o'}).Write([]byte(b.String())); err != nil {
		return err
	}
	return c.event(hostCLIEvent{Type: "exit"})
}

func (s *Server) cliDefaultAccount(ctx context.Context, project string) (claudeSelection, error) {
	id, err := s.cliPinnedAccount()
	if err != nil {
		return claudeSelection{}, err
	}
	selection, err := s.selectClaudeAccount(id, false, project)
	if id != "" || !errors.Is(err, errNoClaudeAllocation) {
		return selection, err
	}
	// A single account registered by the desktop is not automatically
	// enrolled in scheduling. It is still the user's only CLI identity.
	list, readErr := s.cliAccountRoster()
	if readErr != nil {
		return selection, readErr
	}
	registered := slices.DeleteFunc(list.Accounts, claudeAccount.browserDraft)
	if len(registered) != 1 {
		return selection, err
	}
	a := registered[0]
	if a.Enabled || a.Status != "ready" || a.CodeUnlinked {
		return selection, err
	}
	if a.Source == "managed" && !a.BrowserProfile {
		// An archived login keeps its settings in the default directory.
		// Probe its identity without enrolling a different subscription.
		probe, cancel := context.WithTimeout(ctx, claudeDefaultProbeTimeout)
		defer cancel()
		if reading, err := s.probeClaude(probe, "default"); err == nil && a.signedInByDefault(reading.subject()) {
			return claudeSelection{ID: a.ID, GuestID: "default", Subject: a.subject()}, nil
		}
	}
	return s.selectClaudeAccount(a.ID, false, project)
}

// A login the CLI user just completed can be used explicitly without
// enrolling that account in the desktop's automatic scheduling pool.
func (s *Server) bindCLILogin(ctx context.Context, subject string) error {
	list, err := s.cliAccountRoster()
	if err != nil {
		return err
	}
	a := list.bySubject(subject)
	if a == nil || a.CodeUnlinked || a.Status != "ready" {
		return usererror.Russian("Claude авторизован, но этот аккаунт ещё не зарегистрирован как доступный для Code.")
	}
	for _, entry := range list.Accounts {
		if entry.Enabled && entry.Status == "ready" && !entry.CodeUnlinked {
			return nil
		}
	}
	return s.saveCLIAccount(ctx, a.ID, true)
}

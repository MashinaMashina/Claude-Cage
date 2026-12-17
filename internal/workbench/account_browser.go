package workbench

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

const (
	pendingBrowserLabel      = "待登录账号"
	accountBrowserOpener     = "/usr/local/lib/desktop-auth-browser.py"
	accountBrowserIPPage     = "https://api.ip.sb/ip"
	accountBrowserClaudePage = "https://claude.ai/login"
)

var errAccountBrowserIdentity = errors.New("登录身份与账号浏览器不匹配，请使用对应账号重新授权。")

func (s *Server) newAccountBrowser(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountID string `json:"account_id"`
		Label     string `json:"label"`
		Node      string `json:"proxy_node_id"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !s.accountDesktopsSupported() {
		russianHTTPError(w, "В этой среде браузер аккаунта пока недоступен.", http.StatusNotImplemented)
		return
	}
	if !s.op.TryLock() {
		russianHTTPError(w, "Среда занята другой операцией. Повторите попытку позже.", http.StatusConflict)
		return
	}
	defer s.op.Unlock()
	m := &s.claudeAccounts
	m.mu.Lock()
	defer m.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err == nil {
		var id string
		id, err = s.configureAccountBrowser(&list, input.AccountID, input.Label, input.Node)
		if err == nil {
			err = s.saveClaudeAccounts(list)
		}
		if err == nil {
			jsonReply(w, list.desktopEntry(id))
			return
		}
	}
	requestError(w, err)
}

func (s *Server) configureAccountBrowser(list *claudeAccountList, accountID, label, node string) (string, error) {
	if accountID == "" {
		label = strings.TrimSpace(label)
		if !validClaudeLabel(label) {
			return "", usererror.Russian("Укажите имя браузера аккаунта. Допустимо до 64 символов без управляющих символов.")
		}
		if node != "" {
			if err := s.validateAccountNode(node); err != nil {
				return "", err
			}
		}
		accountID = randomToken()[:24]
		if list.find(accountID) != nil || list.PendingLogin == accountID {
			return "", usererror.Russian("Конфликт идентификаторов браузера аккаунта. Повторите попытку.")
		}
		list.Accounts = append(list.Accounts, claudeAccount{ID: accountID, Source: "managed", Status: "signed_out", Label: label, ProxyNodeID: node})
	}
	a := list.find(accountID)
	if a == nil || a.DesktopDedicatedNetwork {
		return "", usererror.Russian("Для создания браузера выберите отдельный аккаунт и его прокси-выход.")
	}
	if a.BrowserProfile {
		return a.BrowserInstanceID, nil
	}
	if s.claudeLoginActive(a.ID) {
		return "", usererror.Russian("Завершите вход в этот аккаунт перед включением браузера аккаунта.")
	}
	id := a.DesktopInstanceID
	if !validClaudeID(id) {
		id = a.ID
		if list.displayOwner(id) != nil || list.DesktopRedirects[id] != "" || id == list.PendingDesktop {
			id = randomToken()[:24]
		}
	}
	a.BrowserProfile = true
	a.BrowserInstanceID = id
	return id, nil
}

// First login reserves a distinct account before the CLI opens its URL.
// A retry can reopen the same profile, even before the client knows the email.
func (s *Server) prepareAccountBrowser(id, guest string) (claudeAccount, error) {
	var empty claudeAccount
	m := &s.claudeAccounts
	m.mu.Lock()
	defer m.mu.Unlock()
	list, err := s.loadClaudeAccounts()
	if err != nil {
		return empty, err
	}
	a := list.find(id)
	if a == nil {
		if !validClaudeID(guest) || list.find(guest) != nil || (id != "" && (id != list.PendingLogin || id != guest)) {
			return empty, errors.New("账号记录已变化，请重新选择账号")
		}
		a = &claudeAccount{ID: guest, Source: "managed", Status: "signed_out", Label: pendingBrowserLabel}
		if id != "" {
			a.ProxyNodeID = list.PendingProxyNode
			list.PendingLogin, list.PendingProxyNode = "", ""
		}
		list.Accounts = append(list.Accounts, *a)
		a = &list.Accounts[len(list.Accounts)-1]
	}
	if a.BrowserProfile {
		return *a, nil
	}
	if _, err = s.configureAccountBrowser(&list, a.ID, "", ""); err != nil {
		return empty, err
	}
	if err = s.saveClaudeAccounts(list); err != nil {
		return empty, err
	}
	return *a, nil
}

// Check the node before opening an account window, using the egress gate's
// existing policy. The browser itself still runs inside the selected scope.
func (s *Server) checkAccountBrowserNode(parent context.Context, node string) error {
	ctx, cancel := context.WithTimeout(parent, 24*time.Second)
	defer cancel()
	gate, err := cage.OpenGateClient(s.instanceDir())
	if err == nil {
		err = gate.CheckAccountNode(ctx, node)
	}
	if err != nil {
		return errors.New("账号出口不可用，请检查节点或确认切换出口。")
	}
	return nil
}

// Start the registered profile and send the address under the same operation
// lock used to change its route or delete it.
func (s *Server) openAccountBrowserPage(ctx context.Context, a claudeAccount, address string) error {
	if !a.BrowserProfile {
		return usererror.Russian("У этого аккаунта нет отдельного профиля браузера.")
	}
	if err := s.changeAccountDesktop(ctx, a.BrowserInstanceID, a, "browser"); err != nil {
		return err
	}
	return s.sendAccountBrowser(ctx, a, address)
}

// Send the URL on stdin so SSH command arguments and sudo logs do not carry
// official authorization links. The guest opens it in the account display.
func (s *Server) sendAccountBrowser(parent context.Context, a claudeAccount, address string) error {
	if !a.BrowserProfile || !validClaudeID(a.BrowserInstanceID) {
		return usererror.Russian("Недопустимая конфигурация браузера аккаунта.")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	command := "exec " + accountBrowserOpener + " --account-id " + a.BrowserInstanceID + " --stdin"
	cmd := s.sshCommand(ctx, "-T", s.sshTarget(), "--", command)
	cmd.Stdin = strings.NewReader(address)
	if err := cmd.Run(); err != nil {
		return errors.New("账号浏览器未能打开页面，请确认配置已打开。")
	}
	return nil
}

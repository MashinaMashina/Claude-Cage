package workbench

import (
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type DesktopOptions = desktopclient.DesktopOptions

type DesktopResult = desktopclient.DesktopResult

var workloadLauncher = desktopclient.WorkloadLauncher(workloadChildEnv, controllerHasVM, stopAndHandoff)

func stopAndHandoff(c *desktopclient.Controller) error {
	legacy := c.Launch.Controller.Protocol == 0
	var owner legacyProcessIdentity
	var err error
	if legacy {
		owner, err = identifyLegacyController(c.Profile, c.Record)
		if err != nil {
			return err
		}
	} else if c.Launch.Controller.Protocol != desktopclient.ControlProtocol {
		return usererror.Russian("Эта версия Cage не поддерживает протокол текущего бэкенда. Работающая среда сохранена. Остановите её совместимой версией Cage.")
	}
	u, _ := url.Parse(c.Launch.URL)
	status, err := c.Call("POST", "/api/session", map[string]string{"token": u.Fragment}, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return usererror.Russian("Не удалось установить сессию для остановки среды. Повторите попытку.")
	}
	var clientContext ClientContext
	contextStatus, contextErr := c.Call("GET", "/api/client/context", nil, &clientContext)
	if contextErr == nil && contextStatus == http.StatusOK && (clientContext.Mode == "remote" || clientContext.ClientOnly) {
		path := "/api/client/local"
		if clientContext.ClientOnly {
			path = "/api/client/disconnect"
		}
		status, err = c.Call("POST", path, map[string]string{"connection_id": clientContext.ConnectionID}, nil)
		if err != nil || status != http.StatusOK {
			return usererror.Russian("Не удалось отключить локальную службу удалённых подключений. Обновление не продолжено.")
		}
		if clientContext.ClientOnly {
			status, err = c.Call("POST", "/api/handoff", map[string]string{"token": c.Record.Token}, nil)
			if err != nil || status != http.StatusOK {
				return usererror.Russian("Локальная служба подключений ещё работает. Повторите попытку позже.")
			}
			return c.WaitForExit()
		}
	} else if !legacy && !c.Launch.DesktopGateway && !c.Launch.ClientOnly &&
		c.Launch.ConfigPath != "" && filepath.Dir(c.Launch.ConfigPath) == filepath.Clean(c.Profile) &&
		contextErr == nil && contextStatus == http.StatusOK && !clientContext.DesktopGateway &&
		clientContext.Mode == "local" && clientContext.ConnectionID == "local" {
		// A selection change after the context request must not send the
		// stop request to a remote workload.
		c.ConnectionID = clientContext.ConnectionID
		c.SetTrustedViewCookie(u)
	}
	var requested Job
	status, err = c.Call("POST", "/api/stop", map[string]any{}, &requested)
	if err != nil {
		return err
	}
	if status != http.StatusOK || requested.ID == "" {
		return usererror.Russian("Бэкенд отклонил запрос на остановку. Обновление отменено.")
	}
	deadline := time.Now().Add(desktopclient.ControllerUpdateStopTimeout)
	for {
		var state struct {
			VMRunning *bool `json:"vm_running"`
			Job       Job   `json:"job"`
		}
		status, err = c.Call("GET", "/api/status", nil, &state)
		if err != nil {
			return err
		}
		if status != http.StatusOK || state.VMRunning == nil || state.Job.ID != requested.ID {
			return usererror.Russian("Состояние остановки изменилось. Бэкенд не завершён. Проверьте текущие задачи и повторите попытку.")
		}
		if !state.Job.Running {
			if state.Job.Error != "" || *state.VMRunning {
				return usererror.Russian("Не удалось безопасно остановить среду. Обновление не продолжено. Проверьте результат остановки в исходном рабочем пространстве.")
			}
			break
		}
		if time.Now().After(deadline) {
			return usererror.Russian("Среда не остановилась вовремя. Бэкенд продолжает работать. Повторите обновление позже.")
		}
		time.Sleep(200 * time.Millisecond)
	}
	var terminals []struct {
		Closed bool `json:"closed"`
	}
	status, err = c.Call("GET", "/api/terminals", nil, &terminals)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return usererror.Russian("Не удалось подтвердить остановку терминалов. Обновление не продолжено.")
	}
	for _, terminal := range terminals {
		if !terminal.Closed {
			return usererror.Russian("Терминалы ещё работают. Обновление не продолжено.")
		}
	}
	if legacy {
		verified, err := identifyLegacyController(c.Profile, c.Record)
		if err != nil || verified != owner {
			return usererror.Russian("Идентификатор прежнего процесса бэкенда изменился. Сигнал завершения не отправлен. Повторите обновление.")
		}
		var final struct {
			VMRunning *bool `json:"vm_running"`
			Job       Job   `json:"job"`
		}
		status, err = c.Call("GET", "/api/status", nil, &final)
		if err != nil || status != http.StatusOK || final.VMRunning == nil || *final.VMRunning || final.Job.ID != requested.ID || final.Job.Running || final.Job.Error != "" || controllerHasVM(c.Profile) {
			return usererror.Russian("После остановки появились новые задачи среды. Прежний бэкенд не завершён. Сохраните работу, остановите среду и повторите попытку.")
		}
		if err = terminateLegacy(owner.PID); err != nil {
			return usererror.Russian("Прежний бэкенд не завершил работу. Приложение не заменено.")
		}
	} else {
		status, err = c.Call("POST", "/api/handoff", map[string]string{"token": c.Record.Token}, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return usererror.Russian("Бэкенд выполняет задачи. Обновление не продолжено. Сохраните работу, остановите среду и повторите попытку.")
		}
	}
	return c.WaitForExit()
}

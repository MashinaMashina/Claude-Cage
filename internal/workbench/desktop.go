package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/vm"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type DesktopOptions struct{ CompleteUpdate, UseExisting bool }
type DesktopResult struct {
	Status     string             `json:"status"`
	URL        string             `json:"url,omitempty"`
	Message    string             `json:"message,omitempty"`
	Legacy     bool               `json:"legacy,omitempty"`
	Controller ControllerIdentity `json:"controller"`
}
type controllerClient struct {
	profile, origin string
	connectionID    string
	record          controlFile
	launch          launchResponse
	client          *http.Client
}

var errControllerUnavailable = errors.New("control service is unavailable")

const (
	// Ordinary launcher requests only read controller memory.
	controllerRequestTimeout = 5 * time.Second
	// Status and handoff probe the VM synchronously, so their budget must
	// outlast that probe.
	controllerVMRequestTimeout = vmProbeTimeout + 5*time.Second
	// Release probes once for its decision and once more before handing off.
	controllerReleaseRequestTimeout = 2*vmProbeTimeout + 5*time.Second
	// Connecting may start a controller and then wait for its first status.
	localBootstrapTimeout = controllerVMRequestTimeout + 12*time.Second
	// Lima can wait 190 seconds for its host agent and another 180 seconds
	// for the instance. Leave room for stop-job bookkeeping and polling.
	controllerUpdateStopTimeout = 7 * time.Minute
)

// controllerRequestBudget extends the client timeout only for the requests
// whose handlers wait on a VM state probe.
func controllerRequestBudget(path string) time.Duration {
	switch path {
	case "/api/desktop-local/status", "/api/handoff":
		return controllerVMRequestTimeout
	case "/api/desktop-local/release":
		return controllerReleaseRequestTimeout
	}
	return 0
}

func openController(profile string) (*controllerClient, error) {
	path := filepath.Join(profile, "control.json")
	if err := host.CheckPrivateFile(path); err != nil {
		if os.IsNotExist(err) || controlRecordBusy(err) {
			return nil, errControllerUnavailable
		}
		return nil, err
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) || controlRecordBusy(err) {
		return nil, errControllerUnavailable
	}
	if err != nil {
		return nil, err
	}
	var record controlFile
	if json.Unmarshal(b, &record) != nil || record.Port < 1024 || record.Port > 65535 || len(record.Token) != 64 || record.PID < 1 {
		return nil, usererror.Russian("Недопустимая запись бэкенда. Сохраните текущую среду и проверьте локальную конфигурацию.")
	}
	jar, _ := cookiejar.New(nil)
	c := &controllerClient{profile: profile, record: record, origin: fmt.Sprintf("http://localhost:%d", record.Port), client: &http.Client{Timeout: controllerRequestTimeout, Jar: jar, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}}
	return c, nil
}

func connectController(profile string) (*controllerClient, error) {
	if controllerLockFree(profile) {
		return nil, errControllerUnavailable
	}
	c, err := openController(profile)
	if err != nil {
		if controllerLockFree(profile) {
			return nil, errControllerUnavailable
		}
		return nil, err
	}
	record := c.record
	status, err := c.call("POST", "/api/launch", map[string]string{"token": record.Token}, &c.launch)
	if err != nil {
		c.close()
		var networkError *url.Error
		if errors.As(err, &networkError) {
			return nil, errControllerUnavailable
		}
		return nil, err
	}
	if status != http.StatusOK {
		c.close()
		if status == http.StatusServiceUnavailable {
			return nil, errControllerUnavailable
		}
		// A dead controller can leave a record whose port or PID is now reused.
		// Only a free profile lock permits a new controller to replace that
		// record. An occupied or inaccessible lock must preserve its owner.
		if controllerLockFree(profile) {
			return nil, errControllerUnavailable
		}
		if status == http.StatusUnauthorized {
			// The replacement may have published its private record while the
			// request using the previous credentials was in flight.
			if latest, err := openController(profile); err == nil {
				defer latest.close()
				if latest.record.Port != record.Port || latest.record.PID != record.PID || latest.record.Token != record.Token {
					return nil, errControllerUnavailable
				}
			}
		}
		return nil, usererror.Russian("Не удалось проверить подлинность существующего бэкенда. Его остановка или замена не предпринималась.")
	}
	u, err := url.Parse(c.launch.URL)
	if err != nil || u.Scheme != "http" || u.Host != fmt.Sprintf("localhost:%d", record.Port) || u.User != nil || u.Fragment == "" {
		c.close()
		return nil, usererror.Russian("Бэкенд вернул недопустимый адрес входа. Прежнее рабочее пространство не подключено.")
	}
	if c.launch.Controller.Protocol != 0 && c.launch.Controller.PID != record.PID {
		c.close()
		return nil, usererror.Russian("Идентификатор бэкенда изменился. Повторите подключение.")
	}
	return c, nil
}
func (c *controllerClient) close() { c.client.CloseIdleConnections() }

// The private launcher record supplies the same desktop proof used by the
// local workbench. Protected requests still require a session and unlock.
func (c *controllerClient) setTrustedViewCookie(origin *url.URL) {
	c.client.Jar.SetCookies(origin, []*http.Cookie{{
		Name: cookieName + "_" + origin.Port() + "-desktop", Value: trustedViewProof(c.record.Token),
		Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}})
}

// Shutdown removes the record before releasing the profile lock. A new window
// can arrive in that interval; wait for retirement or a ready service without
// spawning a replacement against an occupied lock.
func waitControllerReady(ctx context.Context, profile string) (*controllerClient, error) {
	for {
		c, err := connectController(profile)
		if !errors.Is(err, errControllerUnavailable) {
			return c, err
		}
		free, lockErr := controllerLockStatus(profile)
		if lockErr != nil {
			return nil, lockErr
		}
		if free {
			return nil, errControllerUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, usererror.Russian("Локальный бэкенд ещё не завершил работу или не отвечает. Повторите попытку позже.")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
func (c *controllerClient) call(method, path string, input, output any) (int, error) {
	return c.callContext(context.Background(), method, path, input, output)
}

func (c *controllerClient) callContext(ctx context.Context, method, path string, input, output any) (int, error) {
	status, _, err := c.callReason(ctx, method, path, input, output)
	return status, err
}

// callReason also returns a short plain-text refusal from a non-200 response,
// so a launcher can report which condition kept the controller running.
func (c *controllerClient) callReason(ctx context.Context, method, path string, input, output any) (int, string, error) {
	var body []byte
	var err error
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil {
			return 0, "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Origin", c.origin)
	req.Header.Set("Content-Type", "application/json")
	if c.connectionID != "" {
		req.Header.Set(connectionHeader, c.connectionID)
	}
	client := c.client
	if budget := controllerRequestBudget(path); client.Timeout != 0 && client.Timeout < budget {
		longer := *client
		longer.Timeout = budget
		client = &longer
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, refusalText(res.Body), nil
	}
	if output != nil {
		if err = json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(output); err != nil {
			return res.StatusCode, "", usererror.Russian("Недопустимый ответ бэкенда. Обновление не продолжено.")
		}
	}
	return res.StatusCode, "", nil
}

// refusalText keeps one bounded line of a controller's plain-text refusal.
func refusalText(body io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(body, 512))
	text := strings.TrimSpace(strings.ToValidUTF8(string(b), ""))
	if line, _, found := strings.Cut(text, "\n"); found {
		text = strings.TrimSpace(line)
	}
	return text
}
func pendingUpdate(c *controllerClient) DesktopResult {
	return DesktopResult{Status: "upgrade_pending", Legacy: c.launch.Controller.Protocol == 0, Controller: c.launch.Controller, Message: "新版已准备好，当前后台仍在运行。请先打开现有环境保存文件，再选择“保存后停止环境并完成更新”。终端任务会结束，项目和登录状态会保留。"}
}

// Desktop never silently loads a different build's UI. Completing an update is
// an explicit user action because it stops the existing environment's work.
func Desktop(configPath string, options DesktopOptions) (DesktopResult, error) {
	return desktopLaunch(filepath.Dir(configPath), false, options, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), localBootstrapTimeout)
		defer cancel()
		c, err := startController(ctx, configPath)
		if c != nil {
			c.close()
		}
		return err
	})
}

func desktopLaunch(profile string, gateway bool, options DesktopOptions, start func() error) (DesktopResult, error) {
	want, err := currentController()
	if err != nil {
		return DesktopResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	current, err := waitControllerReady(ctx, profile)
	if err == nil {
		defer current.close()
		if current.launch.DesktopGateway != gateway {
			return DesktopResult{}, usererror.Russian("Этот каталог уже используется другим типом службы Cage. Проверьте путь к конфигурации.")
		}
		if options.CompleteUpdate {
			if current.launch.DesktopGateway {
				err = current.releaseDesktopEntry()
			} else {
				err = current.stopAndHandoff()
			}
			if err != nil {
				return DesktopResult{}, err
			}
		} else if want.matches(current.launch.Controller) && !options.UseExisting && sessionChanged(current.launch.SessionID) && current.launch.Controller.Protocol == controlProtocol {
			status, handoffErr := current.call("POST", "/api/handoff", map[string]string{"token": current.record.Token}, nil)
			if handoffErr == nil && status == http.StatusOK {
				if err = current.waitForExit(); err != nil {
					return DesktopResult{}, err
				}
			} else {
				return DesktopResult{Status: "ready", URL: current.launch.URL, Controller: current.launch.Controller}, nil
			}
		} else if want.matches(current.launch.Controller) || options.UseExisting {
			status := "ready"
			if !want.matches(current.launch.Controller) {
				status = "existing"
			}
			return DesktopResult{Status: status, URL: current.launch.URL, Controller: current.launch.Controller, Legacy: current.launch.Controller.Protocol == 0}, nil
		} else {
			if current.launch.Controller.Protocol != controlProtocol {
				return pendingUpdate(current), nil
			}
			status, handoffErr := current.call("POST", "/api/handoff", map[string]string{"token": current.record.Token}, nil)
			if handoffErr != nil {
				return DesktopResult{}, handoffErr
			}
			if status != http.StatusOK {
				return pendingUpdate(current), nil
			}
			if err = current.waitForExit(); err != nil {
				return DesktopResult{}, err
			}
		}
	} else if !errors.Is(err, errControllerUnavailable) {
		return DesktopResult{}, err
	}
	if err = start(); err != nil {
		return DesktopResult{}, err
	}
	for i := 0; i < 60; i++ {
		c, readErr := connectController(profile)
		if readErr == nil {
			c.close()
			if c.launch.DesktopGateway != gateway {
				return DesktopResult{}, usererror.Russian("Идентификатор службы управления изменился во время открытия. Выберите подключение снова.")
			}
			if want.matches(c.launch.Controller) {
				return DesktopResult{Status: "ready", URL: c.launch.URL, Controller: c.launch.Controller}, nil
			}
			return pendingUpdate(c), nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return DesktopResult{}, usererror.Russian("Не удалось запустить рабочее пространство. Проверьте control.log в каталоге конфигурации и повторите попытку.")
}

// PrepareUpdate is shared by the explicit migration button and the installer.
// It returns only after the old service has released its profile lock.
func PrepareUpdate(configPath string, stop bool) (DesktopResult, error) {
	// A closing controller stops accepting requests before releasing its lock.
	// Use the same bounded retirement wait as desktop startup; the lock and VM
	// checks below still decide whether replacing the application is safe.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	c, err := waitControllerReady(ctx, filepath.Dir(configPath))
	if errors.Is(err, errControllerUnavailable) {
		lock, lockErr := openControllerLock(filepath.Dir(configPath), os.O_RDWR)
		if lockErr == nil {
			defer lock.Close()
			if lockController(lock) != nil {
				return DesktopResult{}, usererror.Russian("Бэкенд временно недоступен и ещё не завершил работу. Восстановите подключение и повторите обновление.")
			}
			defer unlockController(lock)
		} else if !os.IsNotExist(lockErr) {
			return DesktopResult{}, lockErr
		}
		if controllerHasVM(filepath.Dir(configPath)) {
			return DesktopResult{}, usererror.Russian("Бэкенд недоступен, но процессы среды ещё работают. Подключитесь к рабочему пространству, сохраните работу и остановите среду перед обновлением.")
		}
		return DesktopResult{Status: "prepared"}, nil
	}
	if err != nil {
		return DesktopResult{}, err
	}
	defer c.close()
	if stop {
		if err = c.stopAndHandoff(); err != nil {
			return DesktopResult{}, err
		}
		return DesktopResult{Status: "prepared"}, nil
	}
	reason := ""
	if c.launch.Controller.Protocol == controlProtocol {
		// Routine status probes also hold the operation lock. Retry briefly.
		// every request still checks running jobs, terminals and VM ownership.
		// The retry window bounds conflicts only: each request keeps its own
		// VM probe budget, which a Windows guest needs in full.
		retryUntil := time.Now().Add(3 * time.Second)
		for {
			var status int
			status, reason, err = c.callReason(context.Background(), "POST", "/api/handoff", map[string]string{"token": c.record.Token}, nil)
			if err != nil {
				return DesktopResult{}, err
			}
			if status == http.StatusOK {
				if err = c.waitForExit(); err != nil {
					return DesktopResult{}, err
				}
				return DesktopResult{Status: "prepared"}, nil
			}
			if status != http.StatusConflict || time.Now().After(retryUntil) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	message := "请保存文件后确认停止环境并安装更新。终端任务会结束，项目和登录状态会保留。"
	// Earlier controllers answer every refusal with this generic sentence.
	if reason != "" && reason != "请先保存工作并停止环境，再完成更新。" {
		message += "当前原因：" + reason
	}
	return DesktopResult{Status: "stop_required", Message: message}, nil
}
func (c *controllerClient) stopAndHandoff() error {
	legacy := c.launch.Controller.Protocol == 0
	var owner legacyProcessIdentity
	var err error
	if legacy {
		owner, err = identifyLegacyController(c.profile, c.record)
		if err != nil {
			return err
		}
	} else if c.launch.Controller.Protocol != controlProtocol {
		return usererror.Russian("Эта версия Cage не поддерживает протокол текущего бэкенда. Работающая среда сохранена. Остановите её совместимой версией Cage.")
	}
	u, _ := url.Parse(c.launch.URL)
	status, err := c.call("POST", "/api/session", map[string]string{"token": u.Fragment}, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return usererror.Russian("Не удалось установить сессию для остановки среды. Повторите попытку.")
	}
	var clientContext ClientContext
	contextStatus, contextErr := c.call("GET", "/api/client/context", nil, &clientContext)
	if contextErr == nil && contextStatus == http.StatusOK && (clientContext.Mode == "remote" || clientContext.ClientOnly) {
		path := "/api/client/local"
		if clientContext.ClientOnly {
			path = "/api/client/disconnect"
		}
		status, err = c.call("POST", path, map[string]string{"connection_id": clientContext.ConnectionID}, nil)
		if err != nil || status != http.StatusOK {
			return usererror.Russian("Не удалось отключить локальную службу удалённых подключений. Обновление не продолжено.")
		}
		if clientContext.ClientOnly {
			status, err = c.call("POST", "/api/handoff", map[string]string{"token": c.record.Token}, nil)
			if err != nil || status != http.StatusOK {
				return usererror.Russian("Локальная служба подключений ещё работает. Повторите попытку позже.")
			}
			return c.waitForExit()
		}
	} else if !legacy && !c.launch.DesktopGateway && !c.launch.ClientOnly &&
		c.launch.ConfigPath != "" && filepath.Dir(c.launch.ConfigPath) == filepath.Clean(c.profile) &&
		contextErr == nil && contextStatus == http.StatusOK && !clientContext.DesktopGateway &&
		clientContext.Mode == "local" && clientContext.ConnectionID == "local" {
		// A selection change after the context request must not send the
		// stop request to a remote workload.
		c.connectionID = clientContext.ConnectionID
		c.setTrustedViewCookie(u)
	}
	var requested Job
	status, err = c.call("POST", "/api/stop", map[string]any{}, &requested)
	if err != nil {
		return err
	}
	if status != http.StatusOK || requested.ID == "" {
		return usererror.Russian("Бэкенд отклонил запрос на остановку. Обновление отменено.")
	}
	deadline := time.Now().Add(controllerUpdateStopTimeout)
	for {
		var state struct {
			VMRunning *bool `json:"vm_running"`
			Job       Job   `json:"job"`
		}
		status, err = c.call("GET", "/api/status", nil, &state)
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
	status, err = c.call("GET", "/api/terminals", nil, &terminals)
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
		verified, err := identifyLegacyController(c.profile, c.record)
		if err != nil || verified != owner {
			return usererror.Russian("Идентификатор прежнего процесса бэкенда изменился. Сигнал завершения не отправлен. Повторите обновление.")
		}
		var final struct {
			VMRunning *bool `json:"vm_running"`
			Job       Job   `json:"job"`
		}
		status, err = c.call("GET", "/api/status", nil, &final)
		if err != nil || status != http.StatusOK || final.VMRunning == nil || *final.VMRunning || final.Job.ID != requested.ID || final.Job.Running || final.Job.Error != "" || controllerHasVM(c.profile) {
			return usererror.Russian("После остановки появились новые задачи среды. Прежний бэкенд не завершён. Сохраните работу, остановите среду и повторите попытку.")
		}
		if err = terminateLegacy(owner.PID); err != nil {
			return usererror.Russian("Прежний бэкенд не завершил работу. Приложение не заменено.")
		}
	} else {
		status, err = c.call("POST", "/api/handoff", map[string]string{"token": c.record.Token}, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return usererror.Russian("Бэкенд выполняет задачи. Обновление не продолжено. Сохраните работу, остановите среду и повторите попытку.")
		}
	}
	return c.waitForExit()
}
func (c *controllerClient) waitForExit() error {
	f, err := openControllerLock(c.profile, os.O_RDWR)
	if err != nil {
		return usererror.Russian("Не удалось подтвердить завершение работы бэкенда. Обновление не продолжено.")
	}
	defer f.Close()
	for i := 0; i < controllerExitPolls; i++ {
		if lockController(f) == nil {
			_ = unlockController(f)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return c.exitTimeout()
}

// Number of 100 ms lock checks while a handed-off controller exits.
var controllerExitPolls = 100

// exitTimeout names the service that kept its lock. A different process in the
// record means a launcher started a replacement while this one was exiting.
func (c *controllerClient) exitTimeout() error {
	service := "后台"
	if c.launch.DesktopGateway {
		service = "桌面连接服务"
	}
	if next, err := openController(c.profile); err == nil && next.record.PID != c.record.PID {
		next.close()
		return fmt.Errorf("%s退出期间又启动了新的%s（进程 %d，原进程 %d），通常是 Cage 窗口正在重新连接。未强制结束进程，请关闭 Cage 窗口后重试更新。", service, service, next.record.PID, c.record.PID)
	}
	return fmt.Errorf("%s（进程 %d）尚未退出，未强制结束进程。请稍后重试更新。", service, c.record.PID)
}
func startController(ctx context.Context, configPath string) (*controllerClient, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	c, _, err := startControllerExecutable(ctx, configPath, exe)
	return c, err
}

// started identifies the caller that actually spawned the controller. A
// desktop may release its own idle launch if connecting the window fails.
func startControllerExecutable(ctx context.Context, configPath, exe string, extraEnv ...string) (client *controllerClient, started bool, err error) {
	profile := filepath.Dir(configPath)
	lock, err := acquireControllerLaunch(ctx, profile)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()
	defer unlockController(lock)
	if c, err := waitControllerReady(ctx, profile); !errors.Is(err, errControllerUnavailable) {
		return c, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := startDetached(windowHidden, func() *exec.Cmd {
		cmd := exec.Command(exe, "log-relay", "controller")
		cmd.Dir = profile
		cmd.Env = append(vm.ChildEnv(), cage.ConfigEnv+"="+configPath)
		cmd.Env = append(cmd.Env, extraEnv...)
		return cmd
	}); err != nil {
		return nil, false, err
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if c, err := connectController(profile); !errors.Is(err, errControllerUnavailable) {
			return c, true, err
		}
		select {
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-tick.C:
		}
	}
}

type windowVisibility bool

const (
	windowHidden  windowVisibility = false
	windowVisible windowVisibility = true
)

// startDetached starts a process that must outlive its caller.
// Windows first asks to leave the caller's job, which automation shells may
// close with kill-on-close; a job that forbids leaving refuses the start, so
// it is retried inside the job with the previous behaviour.
func startDetached(visibility windowVisibility, newCommand func() *exec.Cmd) error {
	cmd := newCommand()
	cmd.SysProcAttr = detachedProcessAttributes(true, visibility)
	err := cmd.Start()
	if err != nil && breakawayRefused(err) {
		cmd = newCommand()
		cmd.SysProcAttr = detachedProcessAttributes(false, visibility)
		err = cmd.Start()
	}
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

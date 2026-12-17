package workbench

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/controlapi"
	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

const (
	aptFailureMarker  = "APT_FAILED "
	aptPartialMarker  = "APT_PARTIAL bytes="
	aptTailLines      = 6
	aptTailLineBytes  = 200
	aptCommandBytes   = 300
	aptNotFoundNeedle = "unable to locate package"
)

// APT appends the endpoint it used as "[IP: address port]". Inside the guest
// that is the install proxy; Redact masks the address but not a bare port. The
// job log is already redacted, so the address may be the "[ip]" placeholder.
var aptEndpointNote = regexp.MustCompile(`\s*\[IP: (?:\[ip\]|[^\]])*\]`)

var aptMissingPackage = regexp.MustCompile(`(?i)unable to locate package ([a-z0-9][a-z0-9+.-]*)|package '?([a-z0-9][a-z0-9+.-]*)'? has no installation candidate`)

// aptEvidence is what the setup script reported about a failed apt-get call.
type aptEvidence struct {
	exit, command string
	packages      []string
	tail          []string
	sourceBlocked bool
	// partialBytes is the size of unfinished downloads APT keeps for resuming.
	partialBytes int64
}

// parseAPTFailure reads the last APT failure marker written by
// agent-vm.setup.sh, apt-bootstrap.sh or the desktop installers, together with
// the output lines before it. It returns nil
// when the log has no marker, so older guests keep the generic message.
func parseAPTFailure(log string) *aptEvidence {
	lines := strings.Split(strings.ReplaceAll(log, "\r", ""), "\n")
	// On a first boot the Debian dependency script runs under cloud-init, and
	// Lima relays its marker and APT output wrapped as logrus lines. Read what
	// the guest printed, so that stage is not reported as a bare exit status.
	for i, line := range lines {
		if guest, ok := cloudInitLine(strings.TrimSpace(line)); ok {
			lines[i] = guest
		}
	}
	at := -1
	payload := ""
	for i := len(lines) - 1; i >= 0; i-- {
		// Older setup scripts may still report the former marker.
		for _, marker := range []string{aptFailureMarker, "CAGE_APT_FAILED "} {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(lines[i]), marker); ok {
				at, payload = i, rest
				break
			}
		}
		if at >= 0 {
			break
		}
	}
	if at < 0 {
		return nil
	}
	ev := &aptEvidence{}
	// The inner maintenance CLI reports its own proxy decision after apt
	// exits. A denial in an earlier attempt must not override this failure.
	for _, line := range lines[at+1:] {
		if strings.Contains(line, "（代码 "+maintenanceBlockedCode+"）") {
			ev.sourceBlocked = true
			break
		}
	}
	for _, field := range strings.SplitN(payload, " command=", 2) {
		if strings.HasPrefix(field, "exit=") {
			ev.exit = strings.TrimPrefix(field, "exit=")
		} else {
			ev.command = field
		}
	}
	for _, arg := range strings.Fields(ev.command) {
		if !strings.HasPrefix(arg, "-") && arg != "apt-get" && arg != "install" && arg != "update" && !strings.Contains(arg, "=") {
			ev.packages = append(ev.packages, arg)
		}
	}
	start := at - 1
	for start >= 0 && strings.TrimSpace(lines[start]) == "" {
		start--
	}
	// The installer reports kept downloads on the line just before the marker;
	// an earlier report belongs to another APT call.
	if start >= 0 {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(lines[start]), aptPartialMarker); ok {
			if n, err := strconv.ParseInt(rest, 10, 64); err == nil && n > 0 {
				ev.partialBytes = n
			}
			start--
		}
	}
	for i := start; i >= 0 && len(ev.tail) < aptTailLines; i-- {
		// A short final attempt can otherwise inherit an earlier download error.
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "APT_RETRY ") {
			break
		}
		if line := strings.TrimSpace(aptEndpointNote.ReplaceAllString(lines[i], "")); line != "" {
			ev.tail = append([]string{clip(line, aptTailLineBytes)}, ev.tail...)
		}
	}
	return ev
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

func aptPartialSize(n int64) string {
	if n < 1<<20 {
		return strconv.FormatInt(max((n+1023)/1024, 1), 10) + " KiB"
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// packageInstallFailure explains a failed base package stage. Only fields the
// guest reported are shown, and everything passes through diagnostics.Redact so
// proxy addresses, credentials and paths never reach the interface.
func packageInstallFailure(action string, cause error, log string) error {
	ev := parseAPTFailure(log)
	if ev == nil {
		return nil
	}
	tail := strings.Join(ev.tail, "\n")
	reason := "Команда APT завершилась с кодом " + ev.exit + " без распознаваемой причины в выводе"
	next := "Посмотрите последние строки вывода ниже. Если причина по-прежнему неясна, экспортируйте пакет диагностики и приложите эти сведения."
	lower := strings.ToLower(tail)
	matched := false
	for _, rule := range []struct {
		patterns     []string
		reason, next string
	}{
		{[]string{"dpkg was interrupted"}, "Прерванная установка не завершилась автоматически. Менеджер пакетов среды остался в незавершённом состоянии", "Повторите попытку. Если ошибка повторится, экспортируйте пакет диагностики в настройках. Не удаляйте вручную файлы состояния или блокировки dpkg."},
		// Lock files that cannot be opened at all mean APT ran without root;
		// waiting or retrying cannot change that.
		{[]string{"could not open lock file", "are you root"}, "APT 没有取得软件包管理所需的系统权限", "这不是等待可以解决的问题，请导出诊断包反馈。不要手动修改 dpkg 的锁文件。"},

		{[]string{"temporary failure resolving", "could not resolve", "name or service not known", "something wicked happened resolving", "no address associated with hostname"}, "APT не удалось разрешить доменное имя сервера загрузки", "Проверьте выбранный прокси-узел и DNS в разделе «Сеть и прокси», затем продолжите установку."},
		{[]string{"unexpected eof while reading", "error reading from server"}, "Соединение для загрузки APT прервалось", "Проверьте выбранный прокси и повторите установку. Скачанную часть можно использовать повторно."},
		{[]string{"connection timed out", "timed out", "could not connect to", "unable to connect to", "connection failed", "connection refused"}, "APT не удалось подключиться к серверу загрузки либо истекло время ожидания", "Проверьте доступность выбранного прокси, затем продолжите установку."},
		{[]string{"proxy authentication required", "407 proxy"}, "Прокси-сервер отклонил текущие данные входа", "Обновите аккаунт прокси или подписку в разделе «Сеть и прокси», затем примените узел снова."},
		{[]string{aptNotFoundNeedle, "has no installation candidate"}, "В источнике пакетов не найден нужный пакет", "Убедитесь, что источник пакетов доступен и apt update выполнена успешно, затем продолжите установку."},
		{[]string{"no space left on device"}, "На диске недостаточно места для записи", "Освободите место на диске, где находится среда, и продолжите."},
		// Any other fetch error (HTTP status, hash or size mismatch). Completed
		// packages stay in the guest's APT cache, and a retry still goes through
		// the selected proxy only.
		{[]string{"failed to fetch", "unable to fetch some archives"}, "APT не удалось скачать часть файлов из источника пакетов", "Проверьте источник пакетов и выбранный прокси, затем повторите установку. APT может использовать из кеша пакеты с совпадающими версиями и контрольными суммами."},
	} {
		for _, p := range rule.patterns {
			if strings.Contains(lower, p) {
				reason, next, matched = rule.reason, rule.next, true
				break
			}
		}
		if matched {
			break
		}
	}
	if ev.sourceBlocked {
		reason, next = maintenanceBlockedReason, "请在操作详情中检查被拒绝的软件源，确认安装源或插件的下载地址是否变更。"
	} else if finalPackageLockError(ev.tail) {
		reason, next = aptLockBusyReason, aptLockBusyNext
	}
	pkgs := strings.Join(ev.packages, " ")
	if m := aptMissingPackage.FindStringSubmatch(tail); m != nil {
		if pkg := m[1] + m[2]; pkg != "" {
			pkgs = pkg
		}
	}
	detail := "Команда, завершившаяся ошибкой: " + clip(ev.command, aptCommandBytes)
	if pkgs != "" && strings.Contains(ev.command, "install") {
		detail += ". Пакеты: " + clip(pkgs, aptCommandBytes)
	}
	if tail != "" {
		detail += ". Последние строки вывода ошибки: " + strings.ReplaceAll(tail, "\n", " | ")
	}
	if ev.partialBytes > 0 {
		next += " В кеше APT сохранилось " + aptPartialSize(ev.partialBytes) + " данных из недокачанных пакетов. При повторном запуске установки APT попробует использовать подходящие данные из кеша, если сервер поддерживает возобновление загрузки."
		detail += ". Сохранено частично загруженных данных: " + strconv.FormatInt(ev.partialBytes, 10) + " байт"
	}
	diagnostics.Log("error", "package-install", "reason="+reason+" "+detail)
	if ev.sourceBlocked {
		return usererror.Coded(maintenanceBlockedCode, action, reason, diagnostics.Redact(detail)+"。"+next, cause)
	}
	if reason == aptLockBusyReason {
		// Only a lock held by another live process is known to clear by
		// itself. The job records it, so an agent can retry after a wait.
		return &jobRecoveryError{Recovery: PackageManagerBusyRecovery, Err: usererror.Coded(aptLockBusyCode, action, reason, diagnostics.Redact(detail)+"。"+next, cause)}
	}
	return russianOperationFailure(action, reason, diagnostics.Redact(detail)+". "+next, cause)
}

// The guest already waited (DPkg::Lock::Timeout and the bounded dpkg replay
// loop) before reporting these, so the other process is long-running.
const (
	// PackageManagerBusyRecovery is Job.Recovery for that failure.
	PackageManagerBusyRecovery = controlapi.PackageManagerBusyRecovery
	aptLockBusyCode            = "package.lock.busy"
	aptLockBusyReason          = "环境中另一个软件包管理进程（例如首次开机的系统自动更新）在限定等待时间内仍未释放 APT 或 dpkg 锁"
	aptLockBusyNext            = "该进程结束后锁会自动释放，请稍等几分钟后重新启动环境；Cage 不会删除锁文件或结束该进程，请不要手动删除。"
)

// A preceding wait message may remain in the tail after APT acquired the
// lock and failed for another reason. Only classify the final error.
func finalPackageLockError(lines []string) bool {
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.ToLower(strings.TrimSpace(lines[i]))
		if !strings.HasPrefix(line, "e:") && !strings.HasPrefix(line, "dpkg: error:") {
			continue
		}
		// APT appends this summary to both contention and permission errors.
		// Require the preceding specific lists-lock diagnostic, not a stale wait.
		if line == "e: unable to lock directory /var/lib/apt/lists/" {
			for j := i - 1; j >= 0; j-- {
				line = strings.ToLower(strings.TrimSpace(lines[j]))
				if strings.HasPrefix(line, "e:") {
					break
				}
			}
			if !strings.HasPrefix(line, "e: could not get lock /var/lib/apt/lists/lock") {
				return false
			}
		}
		return strings.Contains(line, "lock") && (strings.Contains(line, "held by process") || strings.Contains(line, "is another process using it") || strings.Contains(line, " lock was locked by ") || strings.Contains(line, "resource temporarily unavailable"))
	}
	return false
}

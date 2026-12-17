package workbench

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

const failureHelp = "在设置中导出诊断包，并附上出错时正在执行的操作。"

var limaNameTooLong = regexp.MustCompile("\\binstance name [`'\"]?[a-z0-9_.-]+[`'\"]? too long\\b")

// Only recognize known diagnostics. Unrecognized process output stays in the
// existing operation log and never becomes an arbitrary user-facing message.
func executionFailure(action string, err error, output string) error {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "unix_path_max") ||
		strings.Contains(lower, "vm name too long") ||
		strings.Contains(output, cage.LimaSocketPathReason) ||
		limaNameTooLong.MatchString(lower) {
		return russianOperationFailure(action, "Путь к сокету виртуальной машины Lima слишком длинный", "Поместите конфигурацию Cage в локальный каталог с более коротким путём и повторите попытку. Если вы вручную перенесли хранилище среды через ссылку, используйте локальный каталог с более коротким путём.", err)
	}
	if reason, next, ok := imageDownloadFailure(output); ok {
		return russianOperationFailure(action, reason, next, err)
	}
	if strings.Contains(output, vm.DirectoryProbeFailure) {
		return russianOperationFailure(action, "После нескольких проверок не удалось подтвердить доступ к каталогам внутри среды", "Повторите попытку позже. Если ошибка повторится, откройте «Сведения об операции» и посмотрите ошибку подключения.", err)
	}
	if strings.Contains(output, vm.ErrStartPending.Error()) {
		return russianOperationFailure(action, "Процесс управления виртуальной машиной ещё не готов. Состояние запуска пока не подтверждено", "Подождите. При повторном запуске Cage проверит существующий процесс. Если он не отвечает, откройте «Сведения об операции».", err)
	}
	for _, rule := range []struct {
		patterns     []string
		reason, next string
	}{
		{[]string{strings.ToLower(host.HypervisorLaunchOff)}, "Гипервизор Windows не запустился вместе с системой (hypervisorlaunchtype установлен в Off)", "Запустите bcdedit /set hypervisorlaunchtype auto в терминале от имени администратора и перезагрузите компьютер. Изменение вступит в силу после перезагрузки. Cage не меняет параметры запуска."},
		{[]string{strings.ToLower(host.HypervisorLaunchUnchecked)}, "Гипервизор Windows не работает. Не удалось определить значение hypervisorlaunchtype для текущего запуска", "В терминале от имени администратора выполните bcdedit /enum, чтобы посмотреть hypervisorlaunchtype текущей загрузочной записи. Если указано Off, смените его на Auto и перезагрузите компьютер. Убедитесь, что в настройках прошивки включена аппаратная виртуализация и активирован компонент Windows Hypervisor Platform."},
		{[]string{strings.ToLower(host.HypervisorPlatformMissing), strings.ToLower(host.HypervisorNotReady)}, "Виртуализация Windows ещё не готова", "Включите компонент «Платформа гипервизора Windows» в окне «Включение или отключение компонентов Windows». Убедитесь, что в настройках прошивки включена аппаратная виртуализация, затем перезагрузите компьютер."},
		{[]string{"is still running, or lima cannot say"}, "Не удалось подтвердить остановку среды: состояние процессов среды отличается от ожидаемого. Например, процесс управления мог завершиться, пока виртуальная машина продолжает работать", "Cage сохранил среду. Повторите остановку. Если ошибка повторится, экспортируйте пакет диагностики в настройках. Не удаляйте каталог среды."},
		{[]string{`qemu-img": executable file not found`, `qemu-img\": executable file not found`, `qemu-system-x86_64": executable file not found`, `qemu-system-x86_64\": executable file not found`, "lima needs 'qemu-"}, "Не найдены компоненты QEMU, необходимые для запуска виртуальной машины, например qemu-img", "Повторно запустите установщик Cage, чтобы восстановить комплект QEMU. При запуске Cage из WSL или скрипта убедитесь, что переменная PATHEXT содержит .EXE."},
		{[]string{"base vm not found"}, "Нет базового шаблона для создания или сброса среды", "Сначала завершите установку среды. Сохраните диски существующих сред и не удаляйте личные данные."},
		{[]string{"base vm setup did not complete"}, "Установка базового шаблона ещё не завершена", "Продолжите установку среды и повторите попытку. Сохраните диски существующих сред и не удаляйте личные данные."},
		{[]string{"desktop file service state=failed"}, "Файловая служба Claude Desktop завершила работу", "Откройте Claude Desktop снова из Cage. Если приложение снова закроется, проверьте использование ресурсов в настройках и экспортируйте пакет диагностики."},
		{[]string{"curl: (7)", "connection refused"}, "Целевая служба не приняла подключение", "Убедитесь, что среда и выбранный прокси запущены. При передаче файла снова откройте приложение-получатель и повторите попытку."},
		{[]string{"no space left on device", "not enough space on the disk"}, "На диске недостаточно места для записи", "Освободите место на диске, где находится среда, и продолжите. Не удаляйте каталог личных данных Cage."},
		{[]string{"dpkg was interrupted"}, "Прерванная установка не завершилась автоматически. Менеджер пакетов среды остался в незавершённом состоянии", "Повторите попытку. Если ошибка повторится, экспортируйте пакет диагностики в настройках. Не удаляйте вручную файлы состояния или блокировки dpkg."},
		{[]string{"could not get lock", "unable to acquire the dpkg", "another process using it"}, "В среде уже работает другой процесс установки или обновления", "Дождитесь завершения текущей установки. Не удаляйте файлы блокировки вручную."},
		{[]string{"temporary failure resolving", "could not resolve host", "curl: (6)", "something wicked happened resolving", "no address associated with hostname"}, "Не удалось разрешить доменное имя сервера загрузки", "Проверьте выбранный прокси-узел и DNS в разделе «Сеть и прокси», затем продолжите установку."},
		{[]string{"curl: (28)", "connection timed out", "operation timed out"}, "Превышено время ожидания загрузки или подключения к среде", "Проверьте доступность выбранного прокси и продолжите. Cage попытается возобновить сохранённые загрузки."},
		{[]string{"curl: (60)", "certificate verify failed", "certificate verification failed"}, "Не удалось проверить сертификат сервера загрузки", "Проверьте время на компьютере и выбранный прокси. Если ошибка повторится, экспортируйте пакет диагностики. Не отключайте проверку сертификатов."},
		{[]string{"curl: (35)", "unexpected eof while reading", "ssl_error_syscall"}, "Подключение к серверу загрузки прервалось до завершения рукопожатия TLS", "Это обычно происходит между выбранным прокси или его выходным узлом и сервером. Выберите другой узел в настройках сети и повторите попытку. Если ошибка повторится, включите в разделе «Настройки → Сеть и прокси» режим совместимости загрузок и установки инструментов, ограничивающий curl версией TLS 1.2. Не отключайте проверку сертификатов."},
		{[]string{"407 proxy authentication", "proxy authentication required"}, "Прокси-сервер отклонил текущие данные входа", "Обновите аккаунт прокси или подписку в разделе «Сеть и прокси» и примените узел снова."},
		{[]string{"permission denied", "access is denied"}, "Система отказала в доступе к файлам или программам, необходимым для установки", "Проверьте права на каталоги приложения и среды. Если Cage заблокировало защитное ПО, сначала проверьте его журнал."},
		{[]string{"which lima cannot mount"}, "В пути к каталогу есть пробелы. Lima не может подключить его к среде", "Путь указан в сведениях об операции. Переместите каталог в место без пробелов и повторите попытку. Для служебного каталога передачи данных рядом с конфигурацией Cage см. раздел устранения неполадок о пробелах в пути к домашнему каталогу."},
		{[]string{"is also your own lima's home", "set agent_vm_lima_home to a folder for agent-vm alone"}, "Переменная LIMA_HOME на хосте указывает на каталог виртуальной машины Cage", "Снимите LIMA_HOME или укажите другой каталог. Полностью закройте Cage и откройте его снова. Если ошибка возникла при обновлении, закройте Cage и запустите официальный установщик. Данные и диски виртуальной машины сохранятся."},
		{[]string{"tried to start delayed item"}, "Загрузка пакетов внутри среды несколько раз повторилась, но установка не завершилась", "Продолжите установку со сборкой Cage, содержащей исправление APT. Если ошибка повторится, экспортируйте пакет диагностики."},
	} {
		for _, pattern := range rule.patterns {
			if strings.Contains(lower, pattern) {
				return russianOperationFailure(action, rule.reason, rule.next, err)
			}
		}
	}
	if err == nil {
		return nil
	}
	reason := usererror.RussianReason(err)
	if reason == "" {
		reason = "Не удалось определить причину ошибки"
	}
	return russianOperationFailure(action, reason, "Откройте «Сведения об операции», чтобы посмотреть последнюю ошибку. Если причина по-прежнему неясна, экспортируйте пакет диагностики в настройках и укажите, какую операцию выполняли.", err)
}

func russianOperationFailure(action, reason, next string, cause error) error {
	message := fmt.Sprintf("%s: %s. %s", action, strings.TrimRight(reason, ".。；;"), next)
	return usererror.RussianWithCause(message, cause)
}

func serviceHTTPFailure(action string, status int) error {
	reason, next := fmt.Sprintf("服务返回 HTTP %d，尚未取得可识别的具体原因", status), failureHelp
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		reason, next = "服务拒绝了这次连接的授权", "请重新连接当前环境；若仍出现，更新环境组件后再试。"
	case http.StatusNotFound, http.StatusGone:
		reason, next = "目标窗口、文件或服务接口已不存在", "请重新打开目标窗口或重新选择文件；已有环境较旧时，先更新环境组件。"
	case http.StatusConflict:
		reason, next = "目标状态已变化，或另一个操作尚未结束", "请确认当前页面与目标文件，再重新发起这次操作。"
	case http.StatusRequestEntityTooLarge:
		reason, next = "文件或请求内容超过服务允许的大小", "请缩小文件或分批处理，再重新发起这次操作。"
	case http.StatusTooManyRequests:
		reason, next = "服务暂时限制了请求次数", "请等待片刻后重试，避免连续点击。"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		reason, next = "环境内的服务尚未就绪或已停止响应", "请先确认环境已启动；等待后仍无法连接时，查看环境设置中的组件状态。"
	case http.StatusGatewayTimeout:
		reason, next = "等待环境内服务响应超时", "请检查环境负载并稍后再试；持续超时则导出诊断包。"
	}
	return usererror.New(action, reason, next, nil)
}

func fileServiceFailure(status int, data []byte) error {
	known := map[string]string{
		"上传窗口已关闭，请重新选择文件":         "上传窗口已关闭。请重新点击应用内的上传按钮，再选择文件。",
		"原文件窗口已关闭":                "原文件窗口已关闭。请在接收文件的应用中重新打开文件窗口。",
		"请先完成已打开的文件窗口":            "另一个文件窗口尚未处理。请先完成或关闭该窗口，再重新选择文件。",
		"每个文件不能超过 2 GB":           "单个文件超过 2 GB 上限。请缩小文件后重新上传。",
		"项目文件夹尚未连接，请重新打开项目":       "项目文件夹尚未连接。请先在 Cage 中重新打开该项目，再选择目录。",
		"目标没有接收文件，请点击支持附件的输入框后重试": "目标没有接收文件。请先点击应用内支持附件的输入框，再重新选择文件。",
		"上传已取消":                   "上传已被取消。需要继续时，请重新选择文件。",
		"当前窗口没有请求文件夹":             "当前窗口需要选择文件，不能接收文件夹。请按应用的窗口提示重新选择。",
		"文件夹正在交给应用":               "文件夹仍在传给应用。请等待当前操作结束后再选择。",
		"文件位置无法读取":                "接收文件的应用无法读取该位置。请确认项目目录已连接，并重新选择。",
		"下载服务不可用":                 "环境内的下载服务尚未就绪。请重新打开应用；旧环境请先更新环境组件。",
		"文件请求过大":                  "这次文件请求超过服务允许的大小。请减少一次传递的文件数量。",
		"请选择项目文件夹":                "当前操作需要一个已连接的项目文件夹。请先在 Cage 中打开项目，再重新选择目录。",
	}
	if reason := known[strings.TrimSpace(string(data))]; reason != "" {
		return fmt.Errorf("传递文件失败：%s", reason)
	}
	return serviceHTTPFailure("传递文件", status)
}

func browserOperation(path string) string {
	switch path {
	case "/navigate":
		return "打开网页"
	case "/reload":
		return "刷新网页"
	case "/audit":
		return "读取浏览器检测结果"
	case "/tabs":
		return "读取浏览器标签页"
	case "/paste-image":
		return "粘贴图片"
	case "/editor-restart":
		return "打开编辑器"
	case "/extensions":
		return "读取浏览器扩展"
	default:
		return "执行浏览器操作"
	}
}

type failureOutput struct {
	mu   sync.Mutex
	tail []byte
}

func (b *failureOutput) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(data)
	if len(data) > 8192 {
		data = data[len(data)-8192:]
	}
	b.tail = append(b.tail, data...)
	if len(b.tail) > 8192 {
		b.tail = b.tail[len(b.tail)-8192:]
	}
	return n, nil
}
func (b *failureOutput) String() string { b.mu.Lock(); defer b.mu.Unlock(); return string(b.tail) }
func (b *failureOutput) writer(dst io.Writer) io.Writer {
	if dst == nil {
		return b
	}
	return io.MultiWriter(dst, b)
}

//go:build !cage_cloud

package workbench

import (
	"regexp"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

// The summary line carries only fixed codes; anything else is not accepted,
// so process output never becomes an arbitrary user-facing message.
var imageDownloadLine = regexp.MustCompile(`^` + vm.ImageDownloadMarker + `((?: (?:official|nju|ustc|other):(?:http-[1-5][0-9][0-9]|eof|timeout|tls|dns|refused|proxy|proxy-config|checksum|other):(?:kept|none))+)\s*$`)

var imageMirrorNames = map[string]string{
	"official": "официальный источник Debian",
	"nju":      "зеркало Нанкинского университета",
	"ustc":     "зеркало Университета науки и технологий Китая",
	"other":    "другой адрес загрузки",
}

var imageCauseNames = map[string]string{
	"http-403":     "HTTP 403, сервер отказал в доступе",
	"http-404":     "HTTP 404, файл не найден",
	"http-429":     "HTTP 429, слишком много запросов",
	"eof":          "соединение прервалось",
	"timeout":      "превышено время ожидания подключения",
	"tls":          "ошибка TLS или сертификата",
	"dns":          "не удалось разрешить доменное имя",
	"refused":      "в подключении отказано",
	"proxy":        "не удалось подключиться к прокси хоста",
	"proxy-config": "не удалось прочитать настройки прокси хоста",
	"checksum":     "контрольная сумма файла не совпала, скачанные данные удалены",
	"other":        "другая ошибка",
}

// imageDownloadFailure explains a failed Debian image download by location:
// which mirror, why, and whether partial data remains for resuming.
func imageDownloadFailure(output string) (reason, next string, ok bool) {
	var tokens []string
	for _, line := range strings.Split(output, "\n") {
		if m := imageDownloadLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			tokens = strings.Fields(m[1])
		}
	}
	if len(tokens) == 0 {
		return "", "", false
	}
	parts, kept, hostProxy, hostProxyConfig := make([]string, 0, len(tokens)), false, false, false
	for _, token := range tokens {
		fields := strings.Split(token, ":")
		hostProxy = hostProxy || fields[1] == "proxy"
		hostProxyConfig = hostProxyConfig || fields[1] == "proxy-config"
		cause, known := imageCauseNames[fields[1]]
		if !known {
			cause = "HTTP " + strings.TrimPrefix(fields[1], "http-")
			if strings.HasPrefix(fields[1], "http-5") {
				cause += ", ошибка сервера"
			}
		}
		if fields[2] == "kept" {
			kept = true
			cause += ", скачанная часть сохранена"
		}
		parts = append(parts, imageMirrorNames[fields[0]]+" ("+cause+")")
	}
	reason = "Не удалось загрузить образ Debian ни с одного из адресов: " + strings.Join(parts, "; ")
	next = "Проверьте подключение хоста к зеркалу или продолжите установку позже"
	if hostProxy {
		// The image is fetched by the host through its own proxy settings,
		// so a different Cage node cannot fix this failure.
		next = "Хост скачивает образ через системный прокси или настройки из HTTP_PROXY, HTTPS_PROXY и ALL_PROXY. Смена узла Cage на эту загрузку не влияет. Убедитесь, что настройки указывают на порт работающего прокси. На macOS также проверьте пользовательские переменные через launchctl getenv. После этого продолжите установку"
	}
	if hostProxyConfig {
		next = "Хост скачивает образ через системный прокси. Смена узла Cage на эту загрузку не влияет. Не удалось прочитать или разобрать настройки системного прокси либо PAC. Загрузка остановлена, прямое соединение не использовалось. Проверьте системный прокси, PAC и соответствующее приложение или задайте HTTPS_PROXY, затем продолжите установку"
	}
	if kept {
		next += ". Скачанная часть сохранится. При продолжении установки загрузка возобновится с места остановки"
	}
	return reason, next + ".", true
}

// Package usererror describes known system failures without exposing raw
// command arguments, network responses or credentials in the user interface.
package usererror

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unicode"
)

type failure struct {
	message string
	code    string
	cause   error
}

type russianError struct {
	message string
	cause   error
}

func (e *russianError) Error() string { return e.message }
func (e *russianError) Unwrap() error { return e.cause }

func Russian(message string) error { return RussianWithCause(message, nil) }

func RussianWithCause(message string, cause error) error {
	return &russianError{message: message, cause: cause}
}

func RussianMessage(err error) (string, bool) {
	var message *russianError
	if errors.As(err, &message) {
		return message.message, true
	}
	return "", false
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.cause }

func New(action, reason, next string, cause error) error {
	return &failure{message: action + "失败：" + strings.TrimRight(reason, "。；;") + "。" + next, cause: cause}
}

// Coded is New for a failure with a name of its own: lowercase words joined
// by dots, from the area to the exact cause. The code closes the message, so
// a report or a screenshot names the failure whatever language the rest is
// shown in, and it does not change when the wording does.
func Coded(code, action, reason, next string, cause error) error {
	return &failure{message: action + "失败：" + strings.TrimRight(reason, "。；;") + "。" + next + "（代码 " + code + "）", code: code, cause: cause}
}

// Code returns the code of the outermost coded failure in err's chain.
func Code(err error) string {
	var coded *failure
	for errors.As(err, &coded) {
		if coded.code != "" {
			return coded.code
		}
		err = coded.cause
	}
	return ""
}

func Wrap(action string, cause error, next string) error {
	if cause == nil {
		return nil
	}
	reason := Reason(cause)
	if reason == "" {
		reason = "未能取得可识别的错误原因"
	}
	return New(action, reason, next, cause)
}

// Existing Chinese validation messages describe product rules and must survive
// unchanged. Unknown system exceptions receive an operation and a next step.
func Display(action string, cause error, next string) error {
	if cause == nil {
		return nil
	}
	if _, ok := RussianMessage(cause); ok {
		return cause
	}
	switch cause.(type) {
	case *fs.PathError, *os.SyscallError, syscall.Errno, *exec.ExitError, net.Error:
		return Wrap(action, cause, next)
	}
	if strings.IndexFunc(cause.Error(), func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0 {
		return cause
	}
	return Wrap(action, cause, next)
}

func Reason(err error) string {
	return reason(err, func(chinese, _ string) string { return chinese })
}

func RussianReason(err error) string {
	return reason(err, func(_, russian string) string { return russian })
}

func reason(err error, text func(chinese, russian string) string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return text("操作已取消", "Операция отменена")
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return text("等待响应超时", "Превышено время ожидания ответа")
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return text("无法解析服务器域名", "Не удалось разрешить доменное имя сервера")
	}
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var certificate x509.CertificateInvalidError
	var record tls.RecordHeaderError
	if errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &certificate) {
		return text("服务器证书验证未通过", "Не удалось проверить сертификат сервера")
	}
	// net/http replaces the record header error with this sentinel when the
	// peer answered a TLS ClientHello with plain HTTP.
	if errors.Is(err, http.ErrSchemeMismatch) {
		return text("服务器在加密连接上返回了明文 HTTP 响应，协议或端口可能不匹配", "Сервер вернул незашифрованный HTTP-ответ при попытке защищённого подключения. Возможно, указан неверный протокол или порт")
	}
	if errors.As(err, &record) {
		return text("服务器没有返回有效的加密连接响应", "Сервер не вернул действительный ответ для защищённого подключения")
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return text("系统拒绝访问所需文件或目录", "Система отказала в доступе к нужному файлу или каталогу")
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, exec.ErrNotFound):
		return text("所需文件或程序不存在", "Не найден нужный файл или программа")
	case errors.Is(err, syscall.ENOSPC) || runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39))):
		return text("磁盘剩余空间不足", "На диске недостаточно места")
	case errors.Is(err, syscall.EROFS):
		return text("目标磁盘为只读，无法写入", "Целевой диск доступен только для чтения")
	case ConnectionRefused(err):
		return text("目标服务拒绝了连接", "Целевая служба отклонила подключение")
	case ConnectionReset(err), errors.Is(err, syscall.EPIPE), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return text("连接在返回完整结果前中断", "Подключение прервалось до получения полного ответа")
	case isErrno(err, unreachableErrnos):
		return text("当前网络无法到达目标服务", "Целевая служба недоступна из текущей сети")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf(text("程序提前结束（退出码 %d），未返回可识别的原因", "Программа завершилась досрочно (код выхода %d) без распознаваемой причины"), exit.ExitCode())
	}
	return ""
}

// ConnectionRefused recognizes a refused dial across host platforms.
func ConnectionRefused(err error) bool { return isErrno(err, refusedErrnos) }

// ConnectionReset reports that the peer reset or aborted the connection, by
// the code each platform's sockets use for it.
func ConnectionReset(err error) bool { return isErrno(err, resetErrnos) }

func isErrno(err error, codes []syscall.Errno) bool {
	for _, code := range codes {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}

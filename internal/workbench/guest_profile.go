package workbench

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/guestprofile"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
	"github.com/Lee-xeo/Claude-Cage/internal/vm"
)

func (s *Server) linuxTemplate(script string) (string, error) {
	p, err := guestprofile.Load(s.profile)
	if err != nil {
		return "", err
	}
	return p.Linux(script), nil
}

func (s *Server) linuxPathHasPrefix(path, prefix string) bool {
	rendered, err := s.linuxTemplate(prefix)
	return err == nil && strings.HasPrefix(path, rendered)
}

func (s *Server) guestProfileOptions(w http.ResponseWriter, r *http.Request) {
	if !s.hasTrustedView(r) {
		russianHTTPError(w, "Настройте гостевую систему в доверенном окне Cage.", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost {
		var options guestprofile.Options
		if !readJSON(w, r, &options) {
			return
		}
		p, err := guestprofile.New(options)
		if err != nil {
			requestError(w, err)
			return
		}
		jsonReply(w, p.Options)
		return
	}
	p, err := guestprofile.Load(s.profile)
	if err != nil {
		requestError(w, err)
		return
	}
	exists, err := s.hasGuestEnvironment(r.Context())
	if err != nil {
		requestError(w, err)
		return
	}
	jsonReply(w, struct {
		Profile     *guestprofile.Profile     `json:"profile"`
		Editable    bool                      `json:"editable"`
		HostOS      string                    `json:"host_os"`
		Container   bool                      `json:"container"`
		AudioModels []guestprofile.AudioModel `json:"audio_models"`
	}{p, p == nil && !exists && !s.busy(), runtime.GOOS, containerenv.Configured(s.profile), guestprofile.AudioModels()})
}

func (s *Server) hasGuestEnvironment(ctx context.Context) (bool, error) {
	if containerenv.Configured(s.profile) {
		environment, err := containerenv.Load(s.profile)
		if err != nil {
			return false, err
		}
		state, err := environment.State(ctx)
		return state.Exists, err
	}
	location, err := cage.GetStorageLocation(s.profile)
	return location.HasEnvironment, err
}

// Called inside the installation operation lock, before any disk is created.
// Legacy environments retain their accounts and settings on ordinary upgrades.
func (s *Server) prepareGuestProfile(options *guestprofile.Options) error {
	if options != nil {
		if err := options.Validate(); err != nil {
			return err
		}
		if err := options.ValidatePlatform("linux"); err != nil {
			return err
		}
		if options.GPUBackend == "virgl" && (runtime.GOOS != "linux" || containerenv.Configured(s.profile)) {
			return usererror.Russian("VirGL пока поддерживается только в гостевых системах QEMU на хосте Linux.")
		}
	}
	p, err := guestprofile.Load(s.profile)
	if err != nil {
		return err
	}
	if p != nil {
		if err := p.Options.ValidatePlatform("linux"); err != nil {
			return fmt.Errorf("已保存的配置与所选系统不兼容，请继续安装原系统或创建独立环境：%w", err)
		}
		if options != nil && !options.Matches(p.Options) {
			return usererror.Russian("Конфигурация создания сохранена. Продолжите текущую установку. Имена существующих аккаунтов и дисков сохранятся.")
		}
		return nil
	}
	exists, err := s.hasGuestEnvironment(s.operationContext())
	if err != nil {
		return err
	}
	if exists {
		if options != nil {
			return usererror.Russian("Нельзя изменить конфигурацию создания существующей среды. Создайте отдельную среду.")
		}
		return nil
	}
	o := guestprofile.Options{}
	if options != nil {
		o = *options
		if o.GPUBackend == "virgl" {
			if err := vm.CheckVirGLHost(); err != nil {
				return err
			}
		}
	}
	_, err = guestprofile.Create(s.profile, o)
	return err
}

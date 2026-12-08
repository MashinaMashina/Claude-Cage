package workbench

import (
	"errors"
	"net/http"

	"github.com/Lee-xeo/Claude-Cage/internal/transfermeta"
)

func transferMetadataError(w http.ResponseWriter, err error) {
	if errors.Is(err, transfermeta.ErrUnsupported) {
		http.Error(w, transfermeta.ErrUnsupported.Error(), http.StatusUnprocessableEntity)
	} else if errors.Is(err, transfermeta.ErrMalformed) {
		http.Error(w, transfermeta.ErrMalformed.Error(), http.StatusUnprocessableEntity)
	} else {
		russianHTTPError(w, "Не удалось очистить метаданные файлов. Повторите попытку.", http.StatusInternalServerError)
	}
}

func (s *Server) transferOptions() transfermeta.Options {
	s.mu.Lock()
	defer s.mu.Unlock()
	return transfermeta.Options{AllowUnclean: s.preferences.TransferAllowUnclean}
}

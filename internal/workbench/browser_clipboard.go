package workbench

import (
	"net/http"

	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
)

// The Linux guest shares the system clipboard, so a web copy never needs to be
// fetched through this route. It still validates the request it declines.
func (s *Server) browserClipboard(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID       string `json:"id"`
		Tab      string `json:"tab"`
		Context  string `json:"context"`
		Document string `json:"document"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if !desktopclient.BrowserFileID.MatchString(input.ID) || !validInputToken(input.Tab) || !validInputToken(input.Context) || !validInputToken(input.Document) {
		russianHTTPError(w, "Содержимое буфера обмена или контекст страницы недействительны.", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if !ready {
		http.Error(w, "环境尚未就绪", http.StatusConflict)
		return
	}
	russianHTTPError(w, "Гостевая система использует общий системный буфер обмена.", http.StatusNotImplemented)
}

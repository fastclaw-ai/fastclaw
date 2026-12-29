package api

import (
	"net/http"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
)

// ExecuteTurn reuses the actual chat/AGC handlers, including their billing,
// end-user namespace, agent ownership checks and SSE format. The broker
// supplies a fresh request carrying the identity authenticated at submission.
func (s *Server) ExecuteTurn(w http.ResponseWriter, r *http.Request) {
	if s.gatewayCfg != nil && !s.gatewayCfg.HTTP.Endpoints.ChatCompletions.Enabled {
		http.NotFound(w, r)
		return
	}
	ident, ok := auth.FromContext(r.Context())
	if !ok || s.authResolver == nil {
		writeUnauth(w, "missing turn identity")
		return
	}
	if !s.limiter.allow(ident.AccountID()) {
		writeAPIError(w, 429, "rate_limit_error", "rate_limited", "rate limit exceeded")
		return
	}
	next, err := s.authResolver.SwitchToAppUser(r.Context(), ident, r.Header.Get(auth.EndUserHeader))
	if err != nil {
		writeBadRequest(w, "invalid end user")
		return
	}
	r = r.WithContext(auth.WithIdentity(r.Context(), next))
	switch r.URL.Path {
	case "/v1/chat/completions":
		s.HandleChatCompletions(w, r)
	case "/v1/group-chat/completions":
		s.HandleGroupChatCompletions(w, r)
	default:
		http.NotFound(w, r)
	}
}

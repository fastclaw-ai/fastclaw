package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProductTurnRoutes(t *testing.T) {
	mux := http.NewServeMux()
	s := NewServer(nil, nil, nil)
	s.TurnBroker = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	s.RegisterRoutes(mux)
	for _, target := range []string{"POST /v1/turns", "POST /v1/turns/job/claim", "GET /v1/turns/job/stream", "DELETE /v1/turns/job"} {
		method, path, _ := strings.Cut(target, " ")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != 204 {
			t.Errorf("%s got %d", target, w.Code)
		}
	}
}

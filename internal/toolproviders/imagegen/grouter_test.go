package imagegen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

func TestGRouterImageEditAsyncPolling(t *testing.T) {
	var postBody map[string]any
	var authHeader string
	var polls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images/generations":
			if err := json.NewDecoder(r.Body).Decode(&postBody); err != nil {
				t.Errorf("decode post: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "img_task_123",
				"status": "in_progress",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/generations/img_task_123":
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "img_task_123", "status": "in_progress"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "img_task_123",
				"status": "completed",
				"result": map[string]any{
					"data": []map[string]any{
						{"url": "https://cdn.example.com/out.png"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	g := &GRouter{HTTPClient: srv.Client(), PollInterval: 5 * time.Millisecond}
	resp, err := g.Execute(context.Background(), toolproviders.Request{
		Args: map[string]any{
			"prompt":     "extend to 16:9 mountain lake",
			"aspect":     "16:9",
			"image_urls": []string{"data:image/png;base64,AAAA"},
		},
		Config: toolproviders.ProviderConfig{
			APIKey:   "gr_test_key",
			Endpoint: srv.URL + "/api/v1",
			Model:    "nano-banana-2",
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if authHeader != "Bearer gr_test_key" {
		t.Fatalf("auth = %q", authHeader)
	}
	if postBody["model"] != "nano-banana-2" || postBody["size"] != "1536x1024" || postBody["async"] != true {
		t.Fatalf("post body = %+v", postBody)
	}
	imgs, _ := postBody["image"].([]any)
	if len(imgs) != 1 || imgs[0] != "data:image/png;base64,AAAA" {
		t.Fatalf("image field = %#v", postBody["image"])
	}
	if len(resp.Images) != 1 || resp.Images[0].URL != "https://cdn.example.com/out.png" {
		t.Fatalf("resp images = %+v", resp.Images)
	}
	if polls.Load() != 2 {
		t.Fatalf("polls = %d, want 2", polls.Load())
	}
}

func TestGRouterImageSyncBase64(t *testing.T) {
	rawPNG := []byte("\x89PNG\r\n\x1a\nhello")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"b64_json": base64.StdEncoding.EncodeToString(rawPNG)},
			},
		})
	}))
	defer srv.Close()

	g := &GRouter{HTTPClient: srv.Client(), PollInterval: 5 * time.Millisecond}
	resp, err := g.Execute(context.Background(), toolproviders.Request{
		Args: map[string]any{"prompt": "cat"},
		Config: toolproviders.ProviderConfig{
			APIKey:   "gr_key",
			Endpoint: srv.URL, // bare origin → /v1
			Model:    "gpt-image-2",
			Options:  map[string]string{"async": "false"},
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(resp.Images) != 1 || string(resp.Images[0].Data) != string(rawPNG) {
		t.Fatalf("resp = %+v", resp.Images)
	}
}

func TestGRouterImageCancelDeletesTask(t *testing.T) {
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "img_cancel", "status": "in_progress"})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "img_cancel", "status": "in_progress"})
		case http.MethodDelete:
			if r.URL.Path == "/v1/images/generations/img_cancel" {
				deleted.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	g := &GRouter{HTTPClient: srv.Client(), PollInterval: 10 * time.Millisecond}
	_, err := g.Execute(ctx, toolproviders.Request{
		Args: map[string]any{"prompt": "slow"},
		Config: toolproviders.ProviderConfig{
			APIKey:   "gr_key",
			Endpoint: srv.URL + "/v1",
		},
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	var re *toolproviders.RetriableError
	if !errors.As(err, &re) {
		t.Fatalf("expected retriable error, got %v", err)
	}
	if !deleted.Load() {
		t.Fatal("expected DELETE cancel request on ctx cancel")
	}
}

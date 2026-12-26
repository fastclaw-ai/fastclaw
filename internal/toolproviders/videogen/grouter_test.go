package videogen

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

func TestGRouterVideoGenerationAsyncPolling(t *testing.T) {
	var postBody map[string]any
	var polls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos/generations":
			_ = json.NewDecoder(r.Body).Decode(&postBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "vid_1",
				"status": "in_progress",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/generations/vid_1":
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "vid_1", "status": "in_progress"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "vid_1",
				"status": "completed",
				"result": map[string]any{
					"video_url": "https://cdn.example.com/clip.mp4",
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
			"prompt":       "camera slowly pans across the snow mountains",
			"aspect_ratio": "16:9",
			"resolution":   "2K",
			"duration":     5,
			"image_urls":   []string{"data:image/png;base64,FIRST", "data:image/png;base64,LAST"},
		},
		Config: toolproviders.ProviderConfig{
			APIKey:   "gr_key",
			Endpoint: srv.URL + "/v1",
			Model:    "minimax-h3",
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if postBody["model"] != "minimax-h3" || postBody["aspect_ratio"] != "16:9" || postBody["resolution"] != "2K" {
		t.Fatalf("post body = %+v", postBody)
	}
	if postBody["first_image_url"] != "data:image/png;base64,FIRST" || postBody["last_image_url"] != "data:image/png;base64,LAST" {
		t.Fatalf("image fields = %+v", postBody)
	}
	if len(resp.Videos) != 1 || resp.Videos[0].URL != "https://cdn.example.com/clip.mp4" {
		t.Fatalf("resp videos = %+v", resp.Videos)
	}
}

func TestGRouterVideoGenerationReferenceVideos(t *testing.T) {
	var postBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/videos/generations" {
			_ = json.NewDecoder(r.Body).Decode(&postBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "completed",
				"result": map[string]any{"video_url": "https://cdn.example.com/edited.mp4"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	g := &GRouter{HTTPClient: srv.Client(), PollInterval: 5 * time.Millisecond}
	_, err := g.Execute(context.Background(), toolproviders.Request{
		Args: map[string]any{
			"prompt":       "replace the tiger with a lion",
			"aspect_ratio": "3:4",
			"duration":     10,
			"image_urls":   []string{"data:image/png;base64,SCENE"},
			"video_urls":   []string{"data:video/mp4;base64,PREV"},
		},
		Config: toolproviders.ProviderConfig{
			APIKey:   "gr_key",
			Endpoint: srv.URL + "/v1",
			Model:    "happy-wan",
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if _, exists := postBody["first_image_url"]; exists {
		t.Fatalf("first_image_url must not be combined with reference inputs: %+v", postBody)
	}
	if _, exists := postBody["last_image_url"]; exists {
		t.Fatalf("last_image_url must not be combined with reference inputs: %+v", postBody)
	}
	vidRefs, _ := postBody["reference_video_urls"].([]any)
	if len(vidRefs) != 1 || vidRefs[0] != "data:video/mp4;base64,PREV" {
		t.Fatalf("reference_video_urls = %+v", postBody["reference_video_urls"])
	}
	imgRefs, _ := postBody["reference_image_urls"].([]any)
	if len(imgRefs) != 1 || imgRefs[0] != "data:image/png;base64,SCENE" {
		t.Fatalf("reference_image_urls = %+v", postBody["reference_image_urls"])
	}
}

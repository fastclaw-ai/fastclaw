package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/agl"
	"github.com/fastclaw-ai/fastclaw/internal/billing"
	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

type fakeVideoProvider struct {
	resp toolproviders.Response
	args map[string]any
}

func (f *fakeVideoProvider) Category() string     { return "video_gen" }
func (f *fakeVideoProvider) Name() string         { return "grouter" }
func (f *fakeVideoProvider) CredentialFree() bool { return true }
func (f *fakeVideoProvider) Execute(_ context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	f.args = req.Args
	return f.resp, nil
}

func TestVideoGenStoresVideoInWorkspace(t *testing.T) {
	t.Setenv(billing.EnvAllowPrivate, "true")
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("ftypmp42fakevideo"))
	}))
	defer cdn.Close()

	p := &fakeVideoProvider{resp: toolproviders.Response{
		Videos: []toolproviders.Video{{URL: cdn.URL + "/clip.mp4"}},
	}}
	reg := toolproviders.NewRegistry()
	reg.Register(p)
	r := NewRegistry(t.TempDir(), t.TempDir())
	r.SetSessionID("thinkany:s1")

	var savedName, savedCT string
	var savedData []byte
	files := &ImageFiles{
		Save: func(_ context.Context, session, project, name string, data []byte, ct string) (string, error) {
			savedName, savedCT, savedData = name, ct, data
			return name, nil
		},
		Load: func(_ context.Context, session, project, path string) (agl.ToolFile, error) {
			return agl.ToolFile{Name: "frame.png", Bytes: testPNG}, nil
		},
	}
	RegisterVideoGenChain(r, &toolproviders.Chain{
		Category: "video_gen", Order: []string{"grouter/minimax-h3"}, Registry: reg,
		GetConfig: func(string) toolproviders.ProviderConfig { return toolproviders.ProviderConfig{} },
	}, files)

	out, err := r.Execute(context.Background(), "video_gen", `{"prompt":"pan across lake","aspect_ratio":"16:9","duration":5,"images":["/workspace/frame.png"]}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.HasPrefix(savedName, "video-") || !strings.HasSuffix(savedName, ".mp4") || savedCT != "video/mp4" {
		t.Fatalf("saved = %q (%q)", savedName, savedCT)
	}
	if string(savedData) != "ftypmp42fakevideo" {
		t.Fatalf("saved data = %q", savedData)
	}
	refs, _ := p.args["image_urls"].([]string)
	if len(refs) != 1 || !strings.HasPrefix(refs[0], "data:image/png;base64,") {
		t.Fatalf("provider image_urls = %v", p.args["image_urls"])
	}
	var res struct {
		Videos     []string `json:"videos"`
		PutInReply string   `json:"putInReply"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Videos) != 1 {
		t.Fatalf("result = %q", out)
	}
	if !strings.Contains(res.PutInReply, "/workspace/"+savedName) {
		t.Fatalf("putInReply = %q", res.PutInReply)
	}
}

func TestVideoGenAttachesReferenceVideos(t *testing.T) {
	t.Setenv(billing.EnvAllowPrivate, "true")
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("ftypmp42editedvideo"))
	}))
	defer cdn.Close()

	p := &fakeVideoProvider{resp: toolproviders.Response{
		Model:  "happy-wan",
		Videos: []toolproviders.Video{{URL: cdn.URL + "/edited.mp4"}},
	}}
	reg := toolproviders.NewRegistry()
	reg.Register(p)
	r := NewRegistry(t.TempDir(), t.TempDir())
	r.SetSessionID("thinkany:s2")

	files := &ImageFiles{
		Save: func(_ context.Context, session, project, name string, data []byte, ct string) (string, error) {
			return name, nil
		},
		Load: func(_ context.Context, session, project, p string) (agl.ToolFile, error) {
			if strings.HasSuffix(p, ".mp4") {
				return agl.ToolFile{Name: "prev.mp4", Bytes: []byte("\x00\x00\x00\x18ftypmp42fake")}, nil
			}
			return agl.ToolFile{Name: "frame.png", Bytes: testPNG}, nil
		},
	}
	RegisterVideoGenChain(r, &toolproviders.Chain{
		Category: "video_gen", Order: []string{"grouter/happy-wan"}, Registry: reg,
		GetConfig: func(string) toolproviders.ProviderConfig { return toolproviders.ProviderConfig{} },
	}, files)

	_, err := r.Execute(context.Background(), "video_gen", `{"prompt":"replace tiger with lion","aspect_ratio":"3:4","duration":10,"images":["/workspace/frame.png"],"videos":["/workspace/prev.mp4"]}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	videoRefs, _ := p.args["video_urls"].([]string)
	if len(videoRefs) != 1 || !strings.HasPrefix(videoRefs[0], "data:video/mp4;base64,") {
		t.Fatalf("provider video_urls = %v", p.args["video_urls"])
	}
	imageRefs, _ := p.args["image_urls"].([]string)
	if len(imageRefs) != 1 || !strings.HasPrefix(imageRefs[0], "data:image/png;base64,") {
		t.Fatalf("provider image_urls = %v", p.args["image_urls"])
	}
}

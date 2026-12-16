package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/billing"
	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

const (
	maxVideoBytes   = 100 << 20
	maxVideoRefs    = 2
	videoFetchLimit = 120 * time.Second
)

var videoHTTP = &http.Client{
	Timeout:   videoFetchLimit,
	Transport: &http.Transport{DialContext: billing.GuardedDial},
}

// RegisterVideoGenChain registers the video_gen tool against a provider
// chain. Only registered when at least one provider in the chain has
// credentials configured and "none" is not in the chain. Generated videos
// are saved into the chat's workspace via files so the reply carries a
// /workspace/<name> link.
func RegisterVideoGenChain(r *Registry, chain *toolproviders.Chain, files *ImageFiles) {
	if chain == nil {
		return
	}
	for _, ref := range chain.Order {
		name := ref
		if i := strings.IndexByte(ref, '/'); i >= 0 {
			name = ref[:i]
		}
		if name == "none" {
			return
		}
	}
	if !chain.Available() {
		return
	}
	desc := []string{
		"Generate a short video clip from a text prompt (or animate a reference image into video) with a video model, ready to show in this chat.",
		"Write \"prompt\" as a clear visual + motion description: subject, camera movement, action, lighting, and atmosphere.",
		"It returns putInReply: include that in your reply so the video is linked/embedded for the user.",
	}
	props := map[string]any{
		"prompt":       map[string]any{"type": "string", "description": "What happens in the video, in detail."},
		"aspect_ratio": map[string]any{"type": "string", "enum": []string{"16:9", "9:16", "1:1", "4:3", "3:4", "21:9"}, "description": "Frame aspect ratio (optional)."},
		"resolution":   map[string]any{"type": "string", "description": "Optional output resolution such as 720p, 768P, 2K, or 4K."},
		"duration":     map[string]any{"type": "integer", "description": "Optional clip length in seconds (e.g. 5 or 10)."},
	}
	if files != nil && files.Load != nil {
		desc = append(desc, "To animate a photo the user sent (image-to-video), pass its /workspace path in \"images\" (1 image for start frame, or 2 for start + end frame).")
		props["images"] = filesSchema(fmt.Sprintf(`Reference images from this chat, by workspace path, e.g. ["/workspace/image_3jk7l_0.jpg"] (at most %d).`, maxVideoRefs))
	}
	r.Register("video_gen", strings.Join(desc, "\n"), map[string]any{
		"type":       "object",
		"properties": props,
		"required":   []string{"prompt"},
	}, func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args map[string]any
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}
		turn := r.forContext(ctx)
		if err := attachRefsLimit(ctx, files, turn, args, maxVideoRefs); err != nil {
			return "", err
		}
		applyVideoTurnParams(turn, args)
		resp, err := chain.Execute(ctx, args)
		if err != nil {
			return "", err
		}
		if files == nil || files.Save == nil || len(resp.Videos) == 0 {
			if len(resp.Videos) > 0 {
				return videoURLsOnly(resp.Videos), nil
			}
			return resp.Text, nil
		}
		return storeVideos(ctx, files, turn, resp.Videos, resp.Model)
	})
}

func applyVideoTurnParams(turn *Registry, args map[string]any) {
	tp := turn.TurnParams()
	if len(tp) == 0 {
		return
	}
	capName, _ := tp["capability"].(string)
	if capName != "video" {
		return
	}
	if model, _ := tp["model"].(string); strings.TrimSpace(model) != "" {
		args["model"] = strings.TrimSpace(model)
	}
	if ar, _ := args["aspect_ratio"].(string); strings.TrimSpace(ar) == "" {
		if v, _ := tp["aspect_ratio"].(string); strings.TrimSpace(v) != "" && v != "auto" && v != "adaptive" {
			args["aspect_ratio"] = strings.TrimSpace(v)
		}
	}
	if res, _ := args["resolution"].(string); strings.TrimSpace(res) == "" {
		if v, _ := tp["resolution"].(string); strings.TrimSpace(v) != "" && v != "auto" {
			args["resolution"] = strings.TrimSpace(v)
		}
	}
	if _, hasDur := args["duration"]; !hasDur {
		if v, ok := tp["duration"]; ok {
			args["duration"] = v
		}
	}
}

func storeVideos(ctx context.Context, files *ImageFiles, turn *Registry, videos []toolproviders.Video, model string) (string, error) {
	stamp := time.Now().Format("20060102-150405")
	var paths []string
	var failed []string
	for i, vid := range videos {
		data, ct := vid.Data, vid.ContentType
		if len(data) == 0 && vid.URL != "" {
			var err error
			data, ct, err = fetchVideo(ctx, vid.URL)
			if err != nil {
				failed = append(failed, err.Error())
				continue
			}
		}
		if len(data) == 0 {
			continue
		}
		if ct == "" || !strings.HasPrefix(ct, "video/") {
			ct = "video/mp4"
		}
		name := fmt.Sprintf("video-%s-%d%s", stamp, i+1, videoExt(ct))
		saved, err := files.Save(ctx, turn.SessionID(), turn.ProjectID(), name, data, ct)
		if err != nil {
			failed = append(failed, err.Error())
			continue
		}
		paths = append(paths, "/workspace/"+saved)
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("video_gen: the video was generated but could not be stored: %s", strings.Join(failed, "; "))
	}
	var reply strings.Builder
	for i, p := range paths {
		fmt.Fprintf(&reply, "[video %d](%s)\n", i+1, p)
	}
	out := map[string]any{
		"videos":     paths,
		"putInReply": strings.TrimSpace(reply.String()),
	}
	if strings.TrimSpace(model) != "" {
		out["model"] = strings.TrimSpace(model)
	}
	blob, _ := json.Marshal(out)
	return string(blob), nil
}

func fetchVideo(ctx context.Context, u string) ([]byte, string, error) {
	if err := billing.CheckScheme(u); err != nil {
		return nil, "", fmt.Errorf("video url: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, videoFetchLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := videoHTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("download video: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download video: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxVideoBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("download video: %w", err)
	}
	if len(data) > maxVideoBytes {
		return nil, "", fmt.Errorf("video larger than %d MB", maxVideoBytes>>20)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func videoExt(ct string) string {
	switch {
	case strings.HasPrefix(ct, "video/webm"):
		return ".webm"
	case strings.HasPrefix(ct, "video/quicktime"):
		return ".mov"
	}
	return ".mp4"
}

func videoURLsOnly(videos []toolproviders.Video) string {
	var b strings.Builder
	n := 0
	for _, vid := range videos {
		if vid.URL == "" {
			continue
		}
		n++
		fmt.Fprintf(&b, "[video %d](%s)\n", n, vid.URL)
	}
	if n == 0 {
		return "The video was generated but can't be shown in this chat (no workspace to store it)."
	}
	return "putInReply:\n" + b.String()
}

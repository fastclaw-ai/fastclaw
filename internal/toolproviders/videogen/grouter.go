package videogen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

const (
	defaultGRouterEndpoint   = "https://api.grouter.ai/v1"
	defaultGRouterVideoModel = "minimax-h3"
)

// GRouter generates videos (text-to-video and image-to-video) via a gRouter
// gateway's POST <root>/videos/generations + GET <root>/videos/generations/{id}
// async task flow.
type GRouter struct {
	HTTPClient   *http.Client
	PollInterval time.Duration
}

func (GRouter) Category() string { return Category }
func (GRouter) Name() string     { return "grouter" }

func (g *GRouter) client() *http.Client {
	if g.HTTPClient != nil {
		return g.HTTPClient
	}
	return http.DefaultClient
}

func (g *GRouter) pollDelay(attempt int) time.Duration {
	if g.PollInterval > 0 {
		return g.PollInterval
	}
	switch {
	case attempt <= 2:
		return 2 * time.Second
	case attempt <= 6:
		return 4 * time.Second
	default:
		return 5 * time.Second
	}
}

func (g *GRouter) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	apiKey := strings.TrimSpace(req.Config.APIKey)
	if apiKey == "" {
		return toolproviders.Response{}, fmt.Errorf("grouter: missing api key")
	}
	model := strings.TrimSpace(req.Config.Model)
	if override, ok := req.Args["model"].(string); ok && strings.TrimSpace(override) != "" {
		model = strings.TrimSpace(override)
	}
	if model == "" {
		model = defaultGRouterVideoModel
	}
	apiRoot, err := gRouterAPIRoot(req.Config.Endpoint)
	if err != nil {
		return toolproviders.Response{}, err
	}

	wantAsync := !strings.EqualFold(strings.TrimSpace(req.Config.Options["async"]), "false")
	body := map[string]any{
		"model":  model,
		"prompt": a.Prompt,
	}
	if wantAsync {
		body["async"] = true
	}
	if a.Duration > 0 {
		body["duration"] = a.Duration
	}
	if a.AspectRatio != "" && a.AspectRatio != "auto" && a.AspectRatio != "adaptive" {
		body["aspect_ratio"] = a.AspectRatio
	}
	if a.Resolution != "" && a.Resolution != "auto" {
		body["resolution"] = a.Resolution
	}
	if a.GenerateAudio != nil {
		body["generate_audio"] = *a.GenerateAudio
	}
	if len(a.VideoRefs) > 0 {
		// Reference-to-video mode: gRouter rejects mixing first_image_url/last_image_url
		// with reference_*_urls, so any paired images go in reference_image_urls.
		body["reference_video_urls"] = a.VideoRefs
		if len(a.Refs) > 0 {
			body["reference_image_urls"] = a.Refs
		}
	} else if len(a.Refs) > 2 {
		body["reference_image_urls"] = a.Refs
	} else {
		if len(a.Refs) > 0 {
			body["first_image_url"] = a.Refs[0]
		}
		if len(a.Refs) > 1 {
			body["last_image_url"] = a.Refs[1]
		}
	}

	// Video generation commonly takes 1–5 minutes.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	buf, _ := json.Marshal(body)
	genURL := apiRoot + "/videos/generations"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, genURL, bytes.NewReader(buf))
	if err != nil {
		return toolproviders.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := g.client().Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter video request: %w", err))
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	resp.Body.Close()
	if readErr != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter video read: %w", readErr))
	}
	if err := gRouterHTTPStatus("grouter", resp.StatusCode, rawBody); err != nil {
		return toolproviders.Response{}, err
	}

	var rawMap map[string]any
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		return toolproviders.Response{}, fmt.Errorf("grouter video decode: %w", err)
	}
	status := strings.ToLower(strings.TrimSpace(asString(rawMap["status"])))
	switch status {
	case "failed":
		return toolproviders.Response{}, fmt.Errorf("grouter video failed: %s", formatGRouterError(rawMap["error"]))
	case "canceled", "cancelled":
		return toolproviders.Response{}, fmt.Errorf("grouter video canceled: %s", formatGRouterError(rawMap["error"]))
	}
	if urls := extractVideoURLs(rawMap); len(urls) > 0 && (status == "" || status == "completed" || status == "succeeded") {
		return toolproviders.Response{Text: renderVideoURLs(a.Prompt, urls), Model: model, Videos: urlVideos(urls)}, nil
	}
	if status == "completed" || status == "succeeded" {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}

	taskID := strings.TrimSpace(asString(rawMap["id"]))
	if taskID == "" {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	return g.pollVideoTask(ctx, apiRoot, apiKey, taskID, a.Prompt, model)
}

func (g *GRouter) pollVideoTask(ctx context.Context, apiRoot, apiKey, taskID, prompt, model string) (toolproviders.Response, error) {
	pollURL := apiRoot + "/videos/generations/" + url.PathEscape(taskID)
	transientFailures := 0
	for attempt := 0; ; attempt++ {
		timer := time.NewTimer(g.pollDelay(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			g.cancelTask(pollURL, apiKey)
			return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter video poll canceled: %w", ctx.Err()))
		case <-timer.C:
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			return toolproviders.Response{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)

		resp, err := g.client().Do(httpReq)
		if err != nil {
			transientFailures++
			if transientFailures >= 3 {
				return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter video poll: %w", err))
			}
			continue
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if readErr != nil {
			transientFailures++
			if transientFailures >= 3 {
				return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter video poll read: %w", readErr))
			}
			continue
		}
		if err := gRouterHTTPStatus("grouter", resp.StatusCode, rawBody); err != nil {
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				transientFailures++
				if transientFailures < 3 {
					continue
				}
			}
			return toolproviders.Response{}, err
		}
		transientFailures = 0

		var rawMap map[string]any
		if err := json.Unmarshal(rawBody, &rawMap); err != nil {
			return toolproviders.Response{}, fmt.Errorf("grouter video poll decode: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(asString(rawMap["status"]))) {
		case "completed", "succeeded":
			urls := extractVideoURLs(rawMap)
			if len(urls) == 0 {
				return toolproviders.Response{}, toolproviders.ErrNoResults
			}
			return toolproviders.Response{Text: renderVideoURLs(prompt, urls), Model: model, Videos: urlVideos(urls)}, nil
		case "failed":
			return toolproviders.Response{}, fmt.Errorf("grouter video failed: %s", formatGRouterError(rawMap["error"]))
		case "canceled", "cancelled":
			return toolproviders.Response{}, fmt.Errorf("grouter video canceled: %s", formatGRouterError(rawMap["error"]))
		}
	}
}

func (g *GRouter) cancelTask(taskURL, apiKey string) {
	cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cancelCtx, http.MethodDelete, taskURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := g.client().Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
}

func extractVideoURLs(payload any) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if (strings.HasPrefix(x, "http://") || strings.HasPrefix(x, "https://") || strings.HasPrefix(x, "data:video/")) && !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		case map[string]any:
			for _, k := range []string{"url", "video_url", "videoUrl"} {
				if s, ok := x[k].(string); ok {
					walk(s)
				}
			}
			for _, k := range []string{"data", "result", "output", "video", "videos"} {
				if child, ok := x[k]; ok {
					walk(child)
				}
			}
		}
	}
	walk(payload)
	return out
}

func gRouterAPIRoot(endpoint string) (string, error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return defaultGRouterEndpoint, nil
	}
	raw = strings.TrimRight(raw, "/")
	raw = strings.TrimSuffix(raw, "/videos/generations")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("grouter: invalid endpoint %q", endpoint)
	}
	if u.Path == "" || u.Path == "/" {
		return strings.TrimRight(raw, "/") + "/v1", nil
	}
	return raw, nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func gRouterHTTPStatus(name string, status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	var parsed map[string]any
	msg := ""
	if json.Unmarshal(body, &parsed) == nil && parsed["error"] != nil {
		msg = formatGRouterError(parsed["error"])
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
	}
	err := fmt.Errorf("%s HTTP %d: %s", name, status, msg)
	switch {
	case status == http.StatusTooManyRequests,
		status == http.StatusRequestTimeout,
		status >= 500:
		return toolproviders.Retry(err)
	default:
		return err
	}
}

func formatGRouterError(v any) string {
	if v == nil {
		return "request failed"
	}
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		return "request failed"
	}
	if obj, ok := v.(map[string]any); ok {
		msg := strings.TrimSpace(asString(obj["message"]))
		if msg == "" {
			msg = "request failed"
		}
		var parts []string
		if p := strings.TrimSpace(asString(obj["provider"])); p != "" {
			parts = append(parts, p)
		}
		if c := obj["code"]; c != nil && fmt.Sprint(c) != "" {
			parts = append(parts, fmt.Sprintf("status %v", c))
		}
		if t := strings.TrimSpace(asString(obj["type"])); t != "" && t != "upstream_error" {
			parts = append(parts, t)
		}
		if len(parts) > 0 {
			return fmt.Sprintf("%s (%s)", msg, strings.Join(parts, ", "))
		}
		return msg
	}
	return fmt.Sprint(v)
}

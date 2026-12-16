package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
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
	defaultGRouterEndpoint = "https://api.grouter.ai/v1"
	defaultGRouterModel    = "nano-banana-2"
)

// GRouter generates and edits images through a gRouter OpenAI-compatible
// gateway (https://api.grouter.ai/v1 or a self-hosted instance).
//
// POST <root>/images/generations covers both text-to-image and editing:
// passing "image" (array of data: or http(s) URLs) switches the gateway to
// edit mode. Requests use gRouter's "async": true extension by default and
// poll GET <root>/images/generations/{id} so slow models don't hit proxy
// timeouts; synchronous responses ({data: [...]}) are also handled directly.
type GRouter struct {
	// HTTPClient overrides http.DefaultClient (tests).
	HTTPClient *http.Client
	// PollInterval overrides the initial async polling delay (tests).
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
		return time.Second
	case attempt <= 6:
		return 2 * time.Second
	default:
		return 3 * time.Second
	}
}

func (g *GRouter) Execute(ctx context.Context, req toolproviders.Request) (toolproviders.Response, error) {
	a, err := parseArgs(req.Args)
	if err != nil {
		return toolproviders.Response{}, err
	}
	if strings.TrimSpace(req.Config.APIKey) == "" {
		return toolproviders.Response{}, fmt.Errorf("grouter: missing api key")
	}
	model := strings.TrimSpace(req.Config.Model)
	if override, ok := req.Args["model"].(string); ok && strings.TrimSpace(override) != "" {
		model = strings.TrimSpace(override)
	}
	if model == "" {
		model = defaultGRouterModel
	}
	apiRoot, err := gRouterAPIRoot(req.Config.Endpoint)
	if err != nil {
		return toolproviders.Response{}, err
	}

	wantAsync := !strings.EqualFold(strings.TrimSpace(req.Config.Options["async"]), "false")
	body := map[string]any{
		"model":  model,
		"prompt": a.Prompt,
		"n":      a.N,
	}
	if wantAsync {
		body["async"] = true
	}
	if len(a.Refs) > 0 {
		body["image"] = a.Refs
	}
	if a.Size != "" {
		body["size"] = a.Size
	} else if size := gRouterImageSize(a.Aspect); size != "" {
		body["size"] = size
	}
	if q := strings.TrimSpace(req.Config.Options["quality"]); q != "" {
		body["quality"] = q
	}
	if f := strings.TrimSpace(req.Config.Options["output_format"]); f != "" {
		body["output_format"] = f
	}

	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	buf, _ := json.Marshal(body)
	genURL := apiRoot + "/images/generations"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, genURL, bytes.NewReader(buf))
	if err != nil {
		return toolproviders.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(req.Config.APIKey))

	resp, err := g.client().Do(httpReq)
	if err != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter image request: %w", err))
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
	resp.Body.Close()
	if readErr != nil {
		return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter image read: %w", readErr))
	}
	if err := gRouterHTTPStatus("grouter", resp.StatusCode, rawBody); err != nil {
		return toolproviders.Response{}, err
	}

	var envelope gRouterImageEnvelope
	if err := json.Unmarshal(rawBody, &envelope); err != nil {
		return toolproviders.Response{}, fmt.Errorf("grouter decode: %w", err)
	}

	// Sync response (or already-completed async envelope).
	if imgs, urls, b64s := extractGRouterImages(envelope.Data); len(imgs) > 0 {
		return buildImageResponse(a.Prompt, model, imgs, urls, b64s), nil
	}
	if envelope.Status == "completed" {
		if imgs, urls, b64s := extractGRouterImages(envelope.Result.Data); len(imgs) > 0 {
			return buildImageResponse(a.Prompt, model, imgs, urls, b64s), nil
		}
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	if envelope.Status == "failed" || envelope.Status == "canceled" || envelope.Status == "cancelled" {
		return toolproviders.Response{}, fmt.Errorf("grouter image %s: %s", envelope.Status, formatGRouterError(envelope.Error))
	}

	taskID := strings.TrimSpace(envelope.ID)
	if taskID == "" {
		return toolproviders.Response{}, toolproviders.ErrNoResults
	}
	return g.pollImageTask(ctx, apiRoot, strings.TrimSpace(req.Config.APIKey), taskID, a.Prompt, model)
}

func (g *GRouter) pollImageTask(ctx context.Context, apiRoot, apiKey, taskID, prompt, model string) (toolproviders.Response, error) {
	pollURL := apiRoot + "/images/generations/" + url.PathEscape(taskID)
	transientFailures := 0
	for attempt := 0; ; attempt++ {
		timer := time.NewTimer(g.pollDelay(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			g.cancelTask(pollURL, apiKey)
			return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter image poll canceled: %w", ctx.Err()))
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
				return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter image poll: %w", err))
			}
			continue
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
		resp.Body.Close()
		if readErr != nil {
			transientFailures++
			if transientFailures >= 3 {
				return toolproviders.Response{}, toolproviders.Retry(fmt.Errorf("grouter image poll read: %w", readErr))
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

		var task gRouterImageEnvelope
		if err := json.Unmarshal(rawBody, &task); err != nil {
			return toolproviders.Response{}, fmt.Errorf("grouter image poll decode: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(task.Status)) {
		case "completed", "succeeded":
			data := task.Result.Data
			if len(data) == 0 {
				data = task.Data
			}
			imgs, urls, b64s := extractGRouterImages(data)
			if len(imgs) == 0 {
				return toolproviders.Response{}, toolproviders.ErrNoResults
			}
			return buildImageResponse(prompt, model, imgs, urls, b64s), nil
		case "failed":
			return toolproviders.Response{}, fmt.Errorf("grouter image failed: %s", formatGRouterError(task.Error))
		case "canceled", "cancelled":
			return toolproviders.Response{}, fmt.Errorf("grouter image canceled: %s", formatGRouterError(task.Error))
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

type gRouterImageItem struct {
	URL     string `json:"url"`
	B64JSON string `json:"b64_json"`
}

type gRouterImageEnvelope struct {
	ID     string             `json:"id"`
	Status string             `json:"status"`
	Data   []gRouterImageItem `json:"data"`
	Result struct {
		Data []gRouterImageItem `json:"data"`
	} `json:"result"`
	Error json.RawMessage `json:"error"`
}

func extractGRouterImages(items []gRouterImageItem) ([]toolproviders.Image, []string, []string) {
	images := make([]toolproviders.Image, 0, len(items))
	urls := make([]string, 0, len(items))
	b64s := make([]string, 0, len(items))
	for _, d := range items {
		switch {
		case d.URL != "":
			urls = append(urls, d.URL)
			images = append(images, toolproviders.Image{URL: d.URL})
		case d.B64JSON != "":
			data, err := base64.StdEncoding.DecodeString(d.B64JSON)
			if err != nil {
				continue
			}
			b64s = append(b64s, d.B64JSON)
			images = append(images, toolproviders.Image{Data: data, ContentType: "image/png"})
		}
	}
	return images, urls, b64s
}

func buildImageResponse(prompt, model string, images []toolproviders.Image, urls, b64s []string) toolproviders.Response {
	text := renderURLs(prompt, urls)
	if text == "" {
		text = renderB64(prompt, b64s)
	}
	return toolproviders.Response{Text: text, Model: model, Images: images}
}

func gRouterAPIRoot(endpoint string) (string, error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return defaultGRouterEndpoint, nil
	}
	raw = strings.TrimRight(raw, "/")
	raw = strings.TrimSuffix(raw, "/images/generations")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("grouter: invalid endpoint %q", endpoint)
	}
	if u.Path == "" || u.Path == "/" {
		return strings.TrimRight(raw, "/") + "/v1", nil
	}
	return raw, nil
}

func gRouterImageSize(aspect string) string {
	switch strings.ToLower(strings.TrimSpace(aspect)) {
	case "square", "1:1":
		return "1024x1024"
	case "landscape", "16:9", "3:2", "4:3", "21:9":
		return "1536x1024"
	case "portrait", "9:16", "2:3", "3:4", "9:21":
		return "1024x1536"
	default:
		return ""
	}
}

func gRouterHTTPStatus(name string, status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	msg := describeGRouterBody(status, body)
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

func describeGRouterBody(status int, body []byte) string {
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		if msg := formatGRouterError(parsed.Error); msg != "" {
			return msg
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300]
	}
	if s == "" {
		return http.StatusText(status)
	}
	return s
}

func formatGRouterError(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "request failed"
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		if strings.TrimSpace(str) != "" {
			return strings.TrimSpace(str)
		}
		return "request failed"
	}
	var obj struct {
		Message  string `json:"message"`
		Type     string `json:"type"`
		Code     any    `json:"code"`
		Provider string `json:"provider"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		msg := strings.TrimSpace(obj.Message)
		if msg == "" {
			msg = "request failed"
		}
		var parts []string
		if obj.Provider != "" {
			parts = append(parts, obj.Provider)
		}
		if obj.Code != nil && fmt.Sprint(obj.Code) != "" {
			parts = append(parts, fmt.Sprintf("status %v", obj.Code))
		}
		if obj.Type != "" && obj.Type != "upstream_error" {
			parts = append(parts, obj.Type)
		}
		if len(parts) > 0 {
			return fmt.Sprintf("%s (%s)", msg, strings.Join(parts, ", "))
		}
		return msg
	}
	return strings.TrimSpace(string(raw))
}

// Package videogen bundles built-in video_gen providers. Providers accept a
// prompt (+ optional aspect_ratio/resolution/duration/image_urls) and return
// generated video URLs/bytes that the video_gen tool stores in /workspace.
package videogen

import (
	"fmt"
	"strings"

	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

// Category is the tool category these providers plug into.
const Category = "video_gen"

// RegisterAll installs every built-in video_gen provider in r.
func RegisterAll(r *toolproviders.Registry) {
	r.Register(&GRouter{})
	r.Register(&None{})
}

type args struct {
	Prompt        string
	AspectRatio   string
	Resolution    string
	Duration      int
	GenerateAudio *bool
	Refs          []string
	VideoRefs     []string
}

func parseArgs(raw map[string]any) (args, error) {
	var a args
	if s, ok := raw["prompt"].(string); ok {
		a.Prompt = strings.TrimSpace(s)
	}
	if a.Prompt == "" {
		return a, fmt.Errorf("prompt is required")
	}
	if s, ok := raw["aspect_ratio"].(string); ok {
		a.AspectRatio = strings.TrimSpace(s)
	}
	if s, ok := raw["resolution"].(string); ok {
		a.Resolution = strings.TrimSpace(s)
	}
	switch v := raw["duration"].(type) {
	case float64:
		if v > 0 {
			a.Duration = int(v)
		}
	case int:
		if v > 0 {
			a.Duration = v
		}
	}
	if b, ok := raw["generate_audio"].(bool); ok {
		a.GenerateAudio = &b
	}
	a.Refs = parseStringSlice(raw["image_urls"])
	a.VideoRefs = parseStringSlice(raw["video_urls"])
	return a, nil
}

func parseStringSlice(raw any) []string {
	var out []string
	switch v := raw.(type) {
	case []string:
		for _, s := range v {
			if s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, u := range v {
			if s, ok := u.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func urlVideos(urls []string) []toolproviders.Video {
	out := make([]toolproviders.Video, 0, len(urls))
	for _, u := range urls {
		if u != "" {
			out = append(out, toolproviders.Video{URL: u})
		}
	}
	return out
}

func renderVideoURLs(prompt string, urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Generated %d video(s) for: %s\n\n", len(urls), prompt)
	for i, u := range urls {
		fmt.Fprintf(&sb, "%d. [video %d](%s)\n", i+1, i+1, u)
	}
	return sb.String()
}

package provider

import (
	"regexp"
	"strings"
)

// contextOverflowPatterns matches provider error messages indicating the request
// exceeded the model's context window (aligned with pi-ai's isContextOverflow).
var contextOverflowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)prompt is too long`),
	regexp.MustCompile(`(?i)input is too long`),
	regexp.MustCompile(`(?i)maximum context length`),
	regexp.MustCompile(`(?i)context_length_exceeded`),
	regexp.MustCompile(`(?i)context window exceeds`),
	regexp.MustCompile(`(?i)exceeds the context window`),
	regexp.MustCompile(`(?i)exceeds the maximum number of tokens`),
	regexp.MustCompile(`(?i)exceeds maximum input`),
	regexp.MustCompile(`(?i)too many tokens`),
	regexp.MustCompile(`(?i)token limit exceeded`),
	regexp.MustCompile(`(?i)tokens? exceed`),
	regexp.MustCompile(`(?i)request_too_large`),
	regexp.MustCompile(`(?i)content_too_large`),
	regexp.MustCompile(`(?i)request exceeds the maximum size`),
	regexp.MustCompile(`(?i)reduce the length of the messages`),
	regexp.MustCompile(`(?i)API error 413\b`),
}

// IsContextOverflowError reports whether err indicates the LLM request exceeded
// the model's context window or payload token limit, meaning the caller should
// compact conversation history and retry rather than failing the turn or doing
// a blind backoff retry of the same oversized request.
func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.TrimSpace(msg) == "" {
		return false
	}
	for _, re := range contextOverflowPatterns {
		if re.MatchString(msg) {
			return true
		}
	}
	return false
}

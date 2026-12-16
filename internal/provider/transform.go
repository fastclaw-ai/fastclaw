package provider

import "strings"

// TransformMessages normalizes a conversation history before provider-specific
// wire serialization (mirrors pi-ai's transformMessages pipeline).
//
// It performs provider-agnostic hygiene without mutating the caller's slice:
//   - drops entries with an empty role
//   - strips orphan tool calls (assistant tool_calls without an immediately
//     following matching tool result run) and orphan tool results
//   - drops degenerate assistant messages that have no content, parts, thinking,
//     or valid tool calls left after orphan stripping (preventing HTTP 400
//     "expected a string or a list" / "content: null" across providers)
//   - ensures remaining tool calls carry valid type="function" and non-empty
//     JSON object arguments ("{}")
func TransformMessages(msgs []Message) []Message {
	cleaned := withoutRolelessMessages(msgs)
	orphanAssistant, orphanTool := findOrphanToolCalls(cleaned)

	out := make([]Message, 0, len(cleaned))
	for i, m := range cleaned {
		if orphanTool[i] {
			continue
		}
		if m.Role == "assistant" {
			if orphanAssistant[i] {
				// Strip dangling tool calls and cached wire JSON (which carries those calls).
				m.ToolCalls = nil
				m.RawAssistant = nil
				if m.Content == "" && len(m.ContentParts) == 0 && m.Thinking == "" {
					continue
				}
			} else if len(m.ToolCalls) > 0 {
				m.ToolCalls = normalizeOpenAIToolCalls(m.ToolCalls)
			} else if m.Content == "" && len(m.ContentParts) == 0 && m.Thinking == "" && len(m.RawAssistant) == 0 {
				continue
			}
		}
		if m.Role == "system" && strings.TrimSpace(m.Content) == "" && len(m.ContentParts) == 0 {
			continue
		}
		out = append(out, m)
	}
	return out
}

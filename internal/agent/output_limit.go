package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/provider"
	"github.com/fastclaw-ai/fastclaw/internal/session"
)

// maxOutputLimitRetries is how many times a turn re-asks the model after a
// reply that stopped at the output token limit with nothing usable: no text,
// or tool calls whose arguments may be cut off.
const maxOutputLimitRetries = 2

// maxEmptyReplyRetries is how many times a reply with no text and no
// tool calls is asked for again before the turn fails.
const maxEmptyReplyRetries = 2

// cutOffAtOutputLimit reports whether resp stopped at the output limit and
// can't be used as is. A cut-off answer with text and no tool calls is kept:
// the user still gets most of it.
func cutOffAtOutputLimit(resp *provider.Response) bool {
	return resp.Truncated && (resp.HasToolCalls() || resp.Content == "")
}

// outputLimitMessage tells the model its last reply was cut off and dropped,
// and how to fit the next one under the limit.
func outputLimitMessage(maxTokens int) provider.Message {
	limit := "the output limit"
	if maxTokens > 0 {
		limit = fmt.Sprintf("the output limit (%d tokens)", maxTokens)
	}
	return provider.Message{
		Role: "system",
		Content: "Your last reply was cut off at " + limit + " and was discarded: nothing in it ran. " +
			"Keep every reply and every tool call well under that limit. Don't put a long script, prompt or document into one tool call; " +
			"write long content to a file in several smaller parts, or do the work in smaller steps.",
	}
}

// isPrematureStreamEOF reports whether err came from an upstream SSE stream
// terminating without a finish_reason / message_stop / [DONE] marker (e.g. an
// OpenAI-compat gateway dropping a response that hit max_tokens or an upstream
// proxy timeout while buffering thinking + a huge tool call).
func isPrematureStreamEOF(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ended before completion") ||
		strings.Contains(msg, "ended before message_stop") ||
		strings.Contains(msg, "unexpected EOF")
}

// prematureStreamEOFMessage nudges the model to emit smaller, modular tool calls
// after an upstream gateway cut off a long streaming generation mid-flight.
func prematureStreamEOFMessage(maxTokens int) provider.Message {
	limitNote := ""
	if maxTokens > 0 {
		limitNote = fmt.Sprintf(" (current output budget: %d tokens)", maxTokens)
	}
	return provider.Message{
		Role: "system",
		Content: "Your previous response was cut off mid-stream by the upstream gateway before completing" + limitNote + ", so nothing in it ran. " +
			"This typically happens when a single generation (thinking + a huge script/file in one tool call) takes too long or hits the output limit. " +
			"Work in smaller incremental steps: keep your thinking brief, write a concise focused file first (under ~150 lines), and build or run the next pieces in subsequent tool calls.",
	}
}

// recordTurnFailure saves why a turn ended without an answer as the turn's
// assistant message, so the conversation shows it after the live events
// are gone — API and IM turns have no other record of it.
func (a *Agent) recordTurnFailure(sess *session.Session, text string) {
	sess.Append(provider.Message{
		Role:      "assistant",
		Content:   text,
		Timestamp: time.Now().UnixMilli(),
		Metadata:  map[string]any{"error": true},
	})
}

const turnErrorReplyPrefix = "Sorry, I hit an error while processing this:"

// withoutTurnErrorMessages strips synthetic turn-failure replies before
// sending session history to the LLM. Persisted error bubbles stay in the
// session archive for the chat UI, but feeding a streak of previous API
// errors back as assistant turns causes the model to in-context-learn and
// parrot the old error string verbatim even after the underlying error is
// fixed and the API returns HTTP 200.
func withoutTurnErrorMessages(msgs []provider.Message) []provider.Message {
	for i, m := range msgs {
		if !isTurnErrorMessage(m) {
			continue
		}
		out := make([]provider.Message, 0, len(msgs)-1)
		out = append(out, msgs[:i]...)
		for _, rem := range msgs[i+1:] {
			if !isTurnErrorMessage(rem) {
				out = append(out, rem)
			}
		}
		return out
	}
	return msgs
}

func isTurnErrorMessage(m provider.Message) bool {
	if m.Role != "assistant" || len(m.ToolCalls) > 0 {
		return false
	}
	if m.Metadata != nil {
		if isErr, ok := m.Metadata["error"].(bool); ok && isErr {
			return true
		}
	}
	return strings.HasPrefix(strings.TrimSpace(m.Content), turnErrorReplyPrefix)
}

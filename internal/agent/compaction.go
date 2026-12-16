package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/provider"
)

const (
	// DefaultTokenThreshold is the legacy fallback compaction threshold (80K tokens)
	// used when no model context window is supplied.
	DefaultTokenThreshold = 80000
	// DefaultContextWindow is assumed when a model does not declare its own contextWindow.
	DefaultContextWindow = 128000
	// defaultReserveTokens leaves headroom for the next model response and tool schemas
	// (mirrors pi-coding-agent's reserveTokens = 16384).
	defaultReserveTokens = 16384
	// defaultKeepRecentTokens is the token budget kept verbatim in the recent tail
	// during compaction (mirrors pi-coding-agent's keepRecentTokens = 20000).
	defaultKeepRecentTokens = 20000
	// PruneTurnAge is the message count floor/cap used by pruning and legacy callers.
	PruneTurnAge = 20
	// truncatedPlaceholder replaces pruned tool results.
	truncatedPlaceholder = "[Result truncated - see memory logs]"
	// estimatedInlineImageTokens is a deliberately conservative fixed cost.
	// Exact vision accounting depends on provider-side tiling and dimensions,
	// but counting images as zero lets multimodal sessions evade compaction.
	estimatedInlineImageTokens = 1500
	// summaryPrefix identifies a previous compaction summary message so subsequent
	// compactions can incrementally update it instead of re-summarizing blindly.
	summaryPrefix = "[Conversation Summary]"
	// maxSummarizerInputChars bounds the serialized older-history transcript handed
	// to the compaction LLM so summarization itself never overflows the context window.
	maxSummarizerInputChars = 120000
	// compactionCallTimeout prevents a hung summarization request from wedging a turn.
	compactionCallTimeout = 90 * time.Second
)

// CompactOptions configures context-aware compaction.
type CompactOptions struct {
	// ThresholdTokens overrides DefaultTokenThreshold when > 0.
	ThresholdTokens int
	// KeepRecentTokens sets how many recent tokens to keep verbatim after compression.
	// Zero defaults to defaultKeepRecentTokens.
	KeepRecentTokens int
	// LastKnownInputTokens is the provider-reported prompt token count from the most
	// recent LLM call in this turn. When larger than the heuristic estimate, it is
	// used so compaction reacts to real tokenizer counts (including system prompt + tools).
	LastKnownInputTokens int
	// Force runs compaction even when estimated tokens are below ThresholdTokens
	// (used for explicit /compact and context-overflow recovery).
	Force bool
}

// EstimateTokens provides a rough token estimate across text, multimodal parts,
// tool calls, and thinking. ASCII averages ~4 bytes/token; non-ASCII (CJK, etc.)
// averages ~2 UTF-8 bytes/token, preventing the ~2x undercount on Chinese chats.
func EstimateTokens(messages []provider.Message) int {
	total := 0
	for _, m := range messages {
		total += estimateStringTokens(m.Content)
		total += estimateStringTokens(m.Thinking)
		for _, part := range m.ContentParts {
			switch part.Type {
			case "text":
				total += estimateStringTokens(part.Text)
			case "image_url":
				total += estimatedInlineImageTokens
			}
		}
		for _, tc := range m.ToolCalls {
			total += estimateStringTokens(tc.Function.Arguments)
			total += estimateStringTokens(tc.Function.Name)
		}
	}
	return total
}

func estimateStringTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for i := 0; i < len(s); i++ {
		if s[i] < 0x80 {
			ascii++
		} else {
			nonASCII++
		}
	}
	return ascii/4 + nonASCII/2
}

// CompactionThresholdForWindow computes the prompt token threshold at which
// automatic compaction should trigger for a given model context window and
// maxOutputTokens. Mirrors pi-coding-agent's `contextWindow - reserveTokens`
// while keeping a safety margin for system prompt + tool definitions.
func CompactionThresholdForWindow(contextWindow, maxOutputTokens int) int {
	if contextWindow <= 0 {
		return DefaultTokenThreshold
	}
	reserve := defaultReserveTokens
	if maxOutputTokens > 0 && maxOutputTokens+8192 > reserve {
		reserve = maxOutputTokens + 8192
	}
	threshold := contextWindow - reserve
	// Never let reserve eat more than 35% of small windows, and floor at 24K.
	if maxByRatio := int(float64(contextWindow) * 0.80); threshold > maxByRatio {
		threshold = maxByRatio
	}
	if threshold < 24000 {
		threshold = 24000
	}
	return threshold
}

// CompactResult holds the result of a compaction operation.
type CompactResult struct {
	Messages []provider.Message
	Pruned   bool
	LogFile  string
	// Usage is the summarization call's usage when one ran (nil
	// otherwise) — the caller meters it against the turn.
	Usage *provider.Usage
}

// CompactMessages prunes and optionally compresses the message history when it exceeds the token threshold.
// Step 1 (Pruning): For messages older than PruneTurnAge, strip tool result content.
// Step 2 (Compression): If still over threshold after pruning, summarize older messages
// using the LLM and write full history to a log file.
func CompactMessages(messages []provider.Message, workspace string, prov provider.Provider, model string) (*CompactResult, error) {
	return CompactMessagesWithContext(context.Background(), messages, workspace, prov, model, CompactOptions{})
}

// CompactMessagesWithContext is the context-aware, Pi-aligned compaction entry point.
// Unlike the legacy helper, it always propagates a valid context (fixing nil-ctx failures),
// respects model-specific context windows + real usage counts, supports Force mode for
// overflow recovery, and produces structured incremental summaries with file tracking.
func CompactMessagesWithContext(ctx context.Context, messages []provider.Message, workspace string, prov provider.Provider, model string, opts CompactOptions) (*CompactResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	threshold := opts.ThresholdTokens
	if threshold <= 0 {
		threshold = DefaultTokenThreshold
	}
	estTokens := EstimateTokens(messages)
	effectiveTokens := estTokens
	if opts.LastKnownInputTokens > effectiveTokens {
		effectiveTokens = opts.LastKnownInputTokens
	}
	if !opts.Force && effectiveTokens < threshold {
		return &CompactResult{Messages: messages}, nil
	}

	slog.Info("context compaction triggered",
		"estimated_tokens", estTokens,
		"effective_tokens", effectiveTokens,
		"threshold", threshold,
		"force", opts.Force,
		"message_count", len(messages),
	)

	// Write full history to log file before any modifications (best-effort).
	var logFile string
	if workspace != "" {
		var err error
		logFile, err = writeHistoryLog(messages, workspace)
		if err != nil {
			slog.Warn("failed to write history log", "error", err)
		}
	}

	// Step 1: Pruning - strip large tool results from older messages.
	pruned := pruneOldToolResults(messages)
	prunedTokens := EstimateTokens(pruned)
	prunedChanged := prunedTokens < estTokens

	slog.Info("after pruning", "tokens_before", estTokens, "tokens_after", prunedTokens)

	// When not forced and pruning alone brought us comfortably under threshold
	// (and we weren't already notified of a larger real prompt token count that
	// pruning didn't reduce below threshold), pruning is sufficient.
	reduction := estTokens - prunedTokens
	effectiveAfterPrune := effectiveTokens - reduction
	if !opts.Force && prunedTokens < threshold && effectiveAfterPrune < threshold {
		return &CompactResult{
			Messages: pruned,
			Pruned:   prunedChanged,
			LogFile:  logFile,
		}, nil
	}

	// Step 2: Compression - structured LLM summarization of older messages.
	keepRecent := opts.KeepRecentTokens
	if keepRecent <= 0 {
		keepRecent = defaultKeepRecentTokens
	}
	compressed, summaryUsage, err := compressOlderMessagesWithContext(ctx, pruned, prov, model, keepRecent, opts.Force)
	if err != nil {
		slog.Warn("compression failed, falling back", "error", err, "force", opts.Force)
		if opts.Force {
			// Overflow recovery MUST shrink the payload even if the summarizer call failed.
			fallback := emergencyDropOlderMessages(pruned, keepRecent/2)
			return &CompactResult{
				Messages: fallback,
				Pruned:   true,
				LogFile:  logFile,
				Usage:    summaryUsage,
			}, nil
		}
		return &CompactResult{
			Messages: pruned,
			Pruned:   true,
			LogFile:  logFile,
			Usage:    summaryUsage,
		}, nil
	}

	slog.Info("after compression",
		"tokens_before", prunedTokens,
		"tokens_after", EstimateTokens(compressed),
		"messages_before", len(messages),
		"messages_after", len(compressed),
	)

	return &CompactResult{
		Messages: compressed,
		Pruned:   true,
		LogFile:  logFile,
		Usage:    summaryUsage,
	}, nil
}

// safeCompactionCutoff advances cutoff forward past any leading tool
// messages so the recent tail never starts with a "tool" role. If we
// shipped a list of the form [summary_user, tool, ...] to the
// provider, OpenAI-compatible APIs would reject with:
//
//	"Messages with role 'tool' must be a response to a preceding
//	 message with 'tool_calls'"
//
// — the previous assistant.tool_calls that "tool" was answering got
// swallowed into the summary on its own side of cutoff. Anthropic
// won't 400 on this but the contract is the same: a tool reply
// without its parent call is semantic garbage.
//
// We only need to step past leading tool messages. If the tail begins
// with assistant(tool_calls), that's fine — its tool replies (if any)
// come AFTER it in the tail.
//
// Pure function; no allocation; safe with cutoff at any value.
func safeCompactionCutoff(messages []provider.Message, cutoff int) int {
	if cutoff < 0 {
		cutoff = 0
	}
	for cutoff < len(messages) && messages[cutoff].Role == "tool" {
		cutoff++
	}
	return cutoff
}

// findTokenBudgetCutoff walks backwards from the end of messages accumulating
// tokens until keepRecentTokens is reached, ensuring we always compact at least
// some older prefix when possible and never split an assistant(tool_calls)/tool pair.
func findTokenBudgetCutoff(messages []provider.Message, keepRecentTokens int) int {
	if len(messages) <= 2 {
		return 0
	}
	if keepRecentTokens <= 0 {
		keepRecentTokens = defaultKeepRecentTokens
	}
	acc := 0
	cutoff := len(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		msgTokens := EstimateTokens(messages[i : i+1])
		if acc+msgTokens > keepRecentTokens && cutoff < len(messages) {
			break
		}
		acc += msgTokens
		cutoff = i
	}
	// Never leave the cut at index 0 if there are multiple messages to compact
	// and caller asked for compression; keep at most half the messages when forced.
	cutoff = safeCompactionCutoff(messages, cutoff)
	return cutoff
}

// pruneOldToolResults strips tool result content from messages older than PruneTurnAge.
func pruneOldToolResults(messages []provider.Message) []provider.Message {
	if len(messages) <= PruneTurnAge {
		return messages
	}

	cutoff := len(messages) - PruneTurnAge
	result := make([]provider.Message, len(messages))
	copy(result, messages)

	for i := 0; i < cutoff; i++ {
		if result[i].Role == "tool" && len(result[i].Content) > 200 {
			result[i] = provider.Message{
				Role:       "tool",
				Content:    truncatedPlaceholder,
				ToolCallID: result[i].ToolCallID,
				Name:       result[i].Name,
			}
		}
	}

	return result
}

// compressOlderMessages asks the LLM to summarize older messages into a compact summary.
// Preserved for backwards compatibility with existing callers/tests; delegates to the
// context-aware structured summarizer using a valid Background context.
func compressOlderMessages(messages []provider.Message, prov provider.Provider, model string) ([]provider.Message, *provider.Usage, error) {
	if len(messages) <= PruneTurnAge {
		return messages, nil, nil
	}
	cutoff := safeCompactionCutoff(messages, len(messages)-PruneTurnAge)
	return compressAtCutoff(context.Background(), messages, cutoff, prov, model)
}

func compressOlderMessagesWithContext(ctx context.Context, messages []provider.Message, prov provider.Provider, model string, keepRecentTokens int, force bool) ([]provider.Message, *provider.Usage, error) {
	if len(messages) <= 2 {
		return messages, nil, nil
	}

	var cutoff int
	if !force && len(messages) <= PruneTurnAge {
		// Short message count (e.g. a few huge tool results): still allow token-budget
		// cut if the recent budget fits strictly inside the history.
		cutoff = findTokenBudgetCutoff(messages, keepRecentTokens)
		if cutoff <= 0 {
			return messages, nil, nil
		}
	} else {
		tokenCut := findTokenBudgetCutoff(messages, keepRecentTokens)
		countCut := safeCompactionCutoff(messages, len(messages)-PruneTurnAge)
		// Prefer whichever compacts MORE messages so neither many tiny messages nor
		// a few huge tool-result messages evade compaction.
		cutoff = tokenCut
		if countCut > cutoff {
			cutoff = countCut
		}
		if force && cutoff == 0 && len(messages) > 2 {
			// Forced overflow recovery with very few giant messages: compact at least the first half.
			cutoff = safeCompactionCutoff(messages, len(messages)/2)
			if cutoff >= len(messages) {
				cutoff = len(messages) - 1
			}
		}
	}
	if cutoff <= 0 {
		return messages, nil, nil
	}
	return compressAtCutoff(ctx, messages, cutoff, prov, model)
}

func compressAtCutoff(ctx context.Context, messages []provider.Message, cutoff int, prov provider.Provider, model string) ([]provider.Message, *provider.Usage, error) {
	if prov == nil {
		return nil, nil, fmt.Errorf("summarize conversation: no provider configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	olderMessages := messages[:cutoff]

	// Check whether olderMessages[0] is a prior compaction summary so we can
	// incrementally update it (Pi's update-compaction pattern) instead of
	// re-summarizing a summary into degraded mush.
	var previousSummary string
	startIdx := 0
	if len(olderMessages) > 0 && olderMessages[0].Role == "user" && strings.HasPrefix(olderMessages[0].Content, summaryPrefix) {
		previousSummary = strings.TrimSpace(strings.TrimPrefix(olderMessages[0].Content, summaryPrefix))
		startIdx = 1
	}

	readFiles, modifiedFiles := extractFileOperations(olderMessages[startIdx:])

	// Build a bounded, information-dense transcript of older messages.
	// Skip runtime-injected messages (e.g. goal_context continuations) — their
	// content is synthetic audit scaffolding, and the live one stays in the tail.
	transcript := serializeMessagesForSummary(olderMessages[startIdx:], maxSummarizerInputChars)

	var userPrompt strings.Builder
	if previousSummary != "" {
		userPrompt.WriteString("<previous-summary>\n")
		userPrompt.WriteString(previousSummary)
		userPrompt.WriteString("\n</previous-summary>\n\n")
		userPrompt.WriteString("The messages below occurred AFTER the previous summary. Update the summary incrementally — preserve still-relevant facts, decisions, and completed work, add new progress, move finished items to Done, and update Next Steps.\n\n")
	} else {
		userPrompt.WriteString("Summarize this conversation:\n\n")
	}
	userPrompt.WriteString(transcript)

	summaryPrompt := []provider.Message{
		{
			Role:    "system",
			Content: compactionSystemPrompt,
		},
		{
			Role:    "user",
			Content: userPrompt.String(),
		},
	}

	callCtx, cancel := context.WithTimeout(ctx, compactionCallTimeout)
	defer cancel()

	resp, err := prov.Chat(callCtx, summaryPrompt, nil, model, 2048, 0.2)
	if err != nil {
		return nil, nil, fmt.Errorf("summarize conversation: %w", err)
	}
	summaryUsage := resp.Usage

	summaryBody := strings.TrimSpace(resp.Content)
	if fileSection := formatFileOpsSummary(readFiles, modifiedFiles); fileSection != "" {
		summaryBody = summaryBody + "\n\n" + fileSection
	}

	// Build new message list: summary + recent tail
	tail := messages[cutoff:]
	compressed := make([]provider.Message, 0, len(tail)+1)
	compressed = append(compressed, provider.Message{
		Role:    "user",
		Content: fmt.Sprintf("%s\n%s", summaryPrefix, summaryBody),
	})
	compressed = append(compressed, tail...)

	return compressed, &summaryUsage, nil
}

const compactionSystemPrompt = `You are a context compaction assistant. Your job is to produce a structured checkpoint summary of an agent session so work can continue seamlessly without losing state.

Do NOT continue the conversation or answer questions inside the transcript — ONLY summarize it.

Use this exact structure (omit a section only if completely empty):

## Goal
[What the user is trying to accomplish]

## Constraints & Preferences
- [Key requirements, user preferences, environment facts, or hard constraints]

## Progress
### Done
- [x] [Completed steps and verified outputs/artifacts]
### In Progress
- [ ] [Work currently underway]
### Blocked / Issues
- [Errors encountered, dead ends to avoid repeating, or open blockers]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Exact next concrete step to execute]

## Critical Context
- [Exact paths, URLs, IDs, commands, or values needed to resume without re-discovering them]

Be concise, factual, and preserve exact file paths, symbol names, commands, and error messages.`

// serializeMessagesForSummary renders older messages into a compact, bounded
// text transcript suitable for the compaction LLM. Tool calls include their
// names and brief arguments, and large tool outputs are clipped so one huge
// stdout dump cannot blow out the summarizer's own context window.
func serializeMessagesForSummary(msgs []provider.Message, maxChars int) string {
	var b strings.Builder
	for _, m := range msgs {
		if m.Origin != provider.OriginUser {
			continue
		}
		switch m.Role {
		case "assistant":
			text := strings.TrimSpace(m.TextContent())
			if text != "" {
				fmt.Fprintf(&b, "[assistant] %s\n", clipForSummary(text, 2000))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "[assistant:tool_call %s] %s\n", tc.Function.Name, clipForSummary(tc.Function.Arguments, 400))
			}
		case "tool":
			name := m.Name
			if name == "" {
				name = "tool"
			}
			fmt.Fprintf(&b, "[tool:%s] %s\n", name, clipForSummary(strings.TrimSpace(m.Content), 600))
		default:
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, clipForSummary(m.TextContent(), 4000))
		}
		if maxChars > 0 && b.Len() >= maxChars {
			b.WriteString("\n[... earlier transcript clipped for compaction budget ...]\n")
			break
		}
	}
	return b.String()
}

func clipForSummary(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return truncateUTF8(s, maxBytes) + "... [truncated]"
}

// extractFileOperations deterministically scans tool calls in older messages to
// record which files were read vs modified (mirrors pi-coding-agent's file tracking).
func extractFileOperations(msgs []provider.Message) (readOnly []string, modified []string) {
	readSet := make(map[string]struct{})
	modSet := make(map[string]struct{})
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			path := extractToolPathArg(tc.Function.Arguments)
			if path == "" {
				continue
			}
			switch tc.Function.Name {
			case "read_file":
				readSet[path] = struct{}{}
			case "write_file", "edit_file", "apply_patch":
				modSet[path] = struct{}{}
			}
		}
	}
	for p := range modSet {
		delete(readSet, p)
		modified = append(modified, p)
	}
	for p := range readSet {
		readOnly = append(readOnly, p)
	}
	sort.Strings(readOnly)
	sort.Strings(modified)
	return readOnly, modified
}

func extractToolPathArg(rawArgs string) string {
	if rawArgs == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &obj); err != nil {
		return ""
	}
	for _, key := range []string{"path", "file_path", "target_file"} {
		if s, ok := obj[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func formatFileOpsSummary(readFiles, modifiedFiles []string) string {
	if len(readFiles) == 0 && len(modifiedFiles) == 0 {
		return ""
	}
	var b strings.Builder
	if len(readFiles) > 0 {
		b.WriteString("<read-files>\n")
		for _, f := range readFiles {
			b.WriteString(f)
			b.WriteByte('\n')
		}
		b.WriteString("</read-files>")
	}
	if len(modifiedFiles) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("<modified-files>\n")
		for _, f := range modifiedFiles {
			b.WriteString(f)
			b.WriteByte('\n')
		}
		b.WriteString("</modified-files>")
	}
	return b.String()
}

// emergencyDropOlderMessages is the last-resort overflow fallback when even the
// summarization LLM call fails. It strips ALL remaining large tool outputs and
// drops older turns while preserving a valid cut point and the most recent tail.
func emergencyDropOlderMessages(messages []provider.Message, keepRecentTokens int) []provider.Message {
	if len(messages) <= 2 {
		return messages
	}
	// Aggressively clip every large tool result first.
	cleaned := make([]provider.Message, len(messages))
	copy(cleaned, messages)
	for i := range cleaned {
		if cleaned[i].Role == "tool" && len(cleaned[i].Content) > 1024 {
			cleaned[i].Content = truncateUTF8(cleaned[i].Content, 512) + "\n[... truncated for context recovery ...]"
		}
	}
	cutoff := findTokenBudgetCutoff(cleaned, keepRecentTokens)
	if cutoff == 0 {
		cutoff = safeCompactionCutoff(cleaned, len(cleaned)/2)
	}
	if cutoff <= 0 || cutoff >= len(cleaned) {
		return cleaned
	}
	readFiles, modifiedFiles := extractFileOperations(cleaned[:cutoff])
	note := "Earlier conversation turns were dropped automatically to recover from a context window overflow."
	if files := formatFileOpsSummary(readFiles, modifiedFiles); files != "" {
		note += "\n\n" + files
	}
	out := make([]provider.Message, 0, len(cleaned)-cutoff+1)
	out = append(out, provider.Message{
		Role:    "user",
		Content: fmt.Sprintf("%s\n%s", summaryPrefix, note),
	})
	out = append(out, cleaned[cutoff:]...)
	return out
}

// writeHistoryLog writes the full message history to a JSONL log file.
func writeHistoryLog(messages []provider.Message, workspace string) (string, error) {
	logDir := filepath.Join(workspace, "memory", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return "", fmt.Errorf("create log dir: %w", err)
	}

	timestamp := time.Now().Format("20060102_150405")
	logFile := filepath.Join(logDir, fmt.Sprintf("history_%s.jsonl", timestamp))

	f, err := os.Create(logFile)
	if err != nil {
		return "", fmt.Errorf("create log file: %w", err)
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	for _, m := range messages {
		if err := enc.Encode(m); err != nil {
			return logFile, fmt.Errorf("encode message: %w", err)
		}
	}

	slog.Info("wrote history log", "file", logFile, "messages", len(messages))
	return logFile, nil
}

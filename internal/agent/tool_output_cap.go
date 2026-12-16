package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// maxToolResultBytes caps how much of one tool result enters the model
// context. A single exec that dumps a generated HTML page (half a MB of
// inlined assets) made the next request ~150k tokens: the provider took
// longer than the response-header timeout just to start answering, and
// every later round paid for it again. The head and tail are kept (where
// errors and summaries usually are); the full text is saved to the
// session workspace so the model can read the rest in slices.
const (
	maxToolResultBytes  = 64 << 10
	toolResultHeadBytes = 48 << 10
	toolResultTailBytes = 12 << 10

	// Shell outputs put compiler errors, stack traces, and exit summaries at the
	// bottom (Pi's bash tool does tail truncation for this reason). Keep a small
	// head for command setup context and a large tail for the actual failure.
	shellResultHeadBytes = 8 << 10
	shellResultTailBytes = 52 << 10

	// File reads naturally progress top-to-bottom (Pi's read tool does head
	// truncation with an offset hint).
	readResultHeadBytes = 56 << 10
	readResultTailBytes = 4 << 10
)

// capToolResult returns content unchanged when it fits, otherwise a
// head + tail excerpt with a note pointing at the saved full output.
// dir is the turn's working directory (Registry.HostWorkDir); "" skips
// saving and the note says the middle was dropped.
func capToolResult(content, dir, callID string) string {
	return capToolResultWithBudget(content, dir, callID, toolResultHeadBytes, toolResultTailBytes, "")
}

// capToolResultForTool applies Pi-aligned tool-aware truncation:
//   - exec / host_exec / bash_output: tail-biased (preserves errors & stack traces at end)
//   - read_file: head-biased (preserves top of file & suggests offset/limit pagination)
//   - everything else: balanced head+tail cap
func capToolResultForTool(toolName, content, dir, callID string) string {
	switch toolName {
	case "exec", "host_exec", "bash_output":
		return capToolResultWithBudget(content, dir, callID, shellResultHeadBytes, shellResultTailBytes,
			"read the part you need with read_file(path, offset, limit) or grep instead of printing it all")
	case "read_file":
		return capToolResultWithBudget(content, dir, callID, readResultHeadBytes, readResultTailBytes,
			"use read_file with offset and limit to read specific line ranges")
	default:
		return capToolResult(content, dir, callID)
	}
}

func capToolResultWithBudget(content, dir, callID string, headBytes, tailBytes int, readHint string) string {
	if len(content) <= maxToolResultBytes {
		return content
	}
	head := truncateUTF8(content, headBytes)
	tail := tailUTF8(content, tailBytes)
	omitted := len(content) - len(head) - len(tail)
	if readHint == "" {
		readHint = "read the part you need with a ranged read (read_file offset/limit, sed -n, head, tail, grep) instead of printing it all"
	}

	where := "the omitted middle was not saved"
	if dir != "" {
		name := "tool-" + sanitizeFileToken(callID) + ".txt"
		rel := filepath.Join(".tool-outputs", name)
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err == nil {
			if err := os.WriteFile(full, []byte(content), 0o644); err == nil {
				where = fmt.Sprintf("the full output is saved at %s (relative to the working directory) — %s", rel, readHint)
			} else {
				slog.Warn("save full tool output", "path", full, "error", err)
			}
		}
	}
	return fmt.Sprintf("%s\n\n[… output truncated: %d bytes total, %d bytes omitted here; %s …]\n\n%s",
		head, len(content), omitted, where, tail)
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func tailUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

func sanitizeFileToken(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
	if s == "" {
		return "output"
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

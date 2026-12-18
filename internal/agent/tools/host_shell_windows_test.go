//go:build windows

package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHostShellCommandPreservesQuotedArguments(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    string
	}{
		{
			name:    "quoted loop value",
			command: `for %i in ("hello world") do @echo [%~i]`,
			want:    "[hello world]",
		},
		{
			name:    "quoted search string after a pipe",
			command: `echo hello world | findstr /C:"hello world"`,
			want:    "hello world",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			out, err := hostShellCommand(ctx, tc.command).CombinedOutput()
			if err != nil {
				t.Fatalf("host shell command failed: %v (%q)", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("host shell output = %q, want %q", got, tc.want)
			}
		})
	}
}

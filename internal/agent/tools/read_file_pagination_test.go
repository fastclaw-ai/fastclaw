package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFilePaginationOffsetAndLimit(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d", i))
	}
	full := strings.Join(lines, "\n")
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewRegistry(dir, dir)
	r.SetSandboxRoot(dir)

	// Unpaginated small file returns verbatim content (backwards compatible).
	got, err := r.Execute(context.Background(), "read_file", `{"path":"sample.txt"}`)
	if err != nil {
		t.Fatalf("verbatim read: %v", err)
	}
	if got != full {
		t.Fatalf("unpaginated small file altered: len=%d want=%d", len(got), len(full))
	}

	// Paginated slice returns exact range + continuation hint.
	slice, err := r.Execute(context.Background(), "read_file", `{"path":"sample.txt","offset":11,"limit":5}`)
	if err != nil {
		t.Fatalf("paginated read: %v", err)
	}
	if !strings.HasPrefix(slice, "line-11\nline-12\nline-13\nline-14\nline-15") {
		t.Fatalf("unexpected slice content:\n%s", slice)
	}
	if !strings.Contains(slice, "offset=16") {
		t.Fatalf("expected continuation hint offset=16, got:\n%s", slice)
	}

	// Offset beyond EOF returns clear error.
	if _, err := r.Execute(context.Background(), "read_file", `{"path":"sample.txt","offset":999}`); err == nil {
		t.Fatal("expected error for offset beyond EOF")
	}

	// Oversized file (>2000 lines) auto-truncates head with offset=2001 hint.
	var bigLines []string
	for i := 1; i <= 2500; i++ {
		bigLines = append(bigLines, fmt.Sprintf("row-%d", i))
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Join(bigLines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	bigOut, err := r.Execute(context.Background(), "read_file", `{"path":"big.txt"}`)
	if err != nil {
		t.Fatalf("big read: %v", err)
	}
	if !strings.Contains(bigOut, "row-1\n") || !strings.Contains(bigOut, "row-2000") || strings.Contains(bigOut, "row-2001\n") {
		t.Fatalf("unexpected auto-truncated big file bounds")
	}
	if !strings.Contains(bigOut, "offset=2001") {
		t.Fatalf("expected offset=2001 hint in big file read")
	}
}

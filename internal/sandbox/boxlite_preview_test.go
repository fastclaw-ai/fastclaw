package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestBoxliteExposePort(t *testing.T) {
	var inboundCalls, tunnelCalls int
	var inboundBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/boxes/box_abc123/network/inbound":
			inboundCalls++
			b, _ := io.ReadAll(r.Body)
			inboundBody = string(b)
			w.WriteHeader(http.StatusOK)
		case r.Method == "POST" && r.URL.Path == "/boxes/box_abc123/network/tunnel":
			tunnelCalls++
			port := r.URL.Query().Get("port")
			if port == "3000" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"uri":"https://3000-d-626f78.proxy.boxlite.ai","isPublic":true}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ex := &BoxliteExecutor{
		baseURL: srv.URL,
		apiKey:  "test-key",
		boxID:   "box_abc123",
		client:  srv.Client(),
	}

	t.Setenv("FASTCLAW_BOXLITE_PREVIEW_BASE", "")
	u, err := ex.ExposePort(context.Background(), 3000)
	if err != nil {
		t.Fatalf("ExposePort tunnel: %v", err)
	}
	if u != "https://3000-d-626f78.proxy.boxlite.ai" {
		t.Fatalf("unexpected tunnel URL: %q", u)
	}
	if inboundCalls != 1 || inboundBody != `{"mode":"enabled"}` || tunnelCalls != 1 {
		t.Fatalf("expected inbound+tunnel calls, got inbound=%d body=%q tunnel=%d", inboundCalls, inboundBody, tunnelCalls)
	}

	t.Setenv("FASTCLAW_BOXLITE_PREVIEW_BASE", "https://{box}-{port}.preview.local")
	u, err = ex.ExposePort(context.Background(), 5173)
	if err != nil {
		t.Fatalf("ExposePort custom fallback: %v", err)
	}
	if u != "https://box_abc123-5173.preview.local" {
		t.Fatalf("unexpected custom URL: %q", u)
	}
}

func TestBoxliteProvisionDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "index.ts"), []byte("export {};"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "a.js"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	var uploaded []byte
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ex := &BoxliteExecutor{
		baseURL: srv.URL,
		apiKey:  "test-key",
		boxID:   "box_1",
		client:  srv.Client(),
	}
	if err := ex.ProvisionDir(context.Background(), dir, "/template"); err != nil {
		t.Fatalf("ProvisionDir: %v", err)
	}
	if gotPath != "/boxes/box_1/files?path=%2F&overwrite=true" {
		t.Fatalf("unexpected upload path: %q", gotPath)
	}

	seen := map[string]bool{}
	tr := tar.NewReader(bytes.NewReader(uploaded))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		seen[hdr.Name] = true
	}
	if !seen["template/package.json"] || !seen["template/src/index.ts"] {
		t.Fatalf("missing expected files in tar: %v", seen)
	}
	if seen["template/node_modules/pkg/a.js"] {
		t.Fatalf("node_modules should have been skipped: %v", seen)
	}
}

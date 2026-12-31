package mcp

import (
	"runtime"
	"testing"
	"time"
)

// fakeServer is a line-oriented MCP stdio server that, like FastMCP,
// refuses tools/list until notifications/initialized arrives.
const fakeServer = `initialized=0
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{"listChanged":false}},"serverInfo":{"name":"fake","version":"0"}}}' ;;
    *'"method":"notifications/initialized"'*)
      initialized=1 ;;
    *'"method":"tools/list"'*)
      if [ "$initialized" = 1 ]; then
        printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"ping","description":"d","inputSchema":{"type":"object"}}]}}'
      else
        printf '%s\n' '{"jsonrpc":"2.0","id":2,"error":{"code":-32002,"message":"Received request before initialization was complete"}}'
      fi ;;
  esac
done`

func TestStdioClientSendsInitializedNotification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake server is a POSIX shell script")
	}
	c := NewStdioClient("sh", []string{"-c", fakeServer}, nil)
	defer c.Close()

	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	tools, err := c.ListTools()
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "ping" {
		t.Fatalf("tools = %+v, want one ping tool", tools)
	}
}

func TestStdioClientTimesOutWithoutResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake server is a POSIX shell script")
	}
	c := NewStdioClient("sh", []string{"-c", "sleep 30"}, nil)
	c.timeout = 300 * time.Millisecond
	defer c.Close()

	start := time.Now()
	if err := c.Connect(); err == nil {
		t.Fatal("Connect succeeded, want timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Connect blocked for %s, want ~%s", elapsed, c.timeout)
	}
}

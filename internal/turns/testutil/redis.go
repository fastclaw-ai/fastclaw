// Package testutil starts an isolated Redis for integration tests.
package testutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func Redis(t *testing.T) *redis.Client {
	t.Helper()
	if _, e := exec.LookPath("redis-server"); e != nil {
		t.Skip("redis-server not installed")
	}
	dir, err := os.MkdirTemp("/tmp", "turns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "test.sock")
	cmd := exec.Command("redis-server", "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no", "--dir", dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	db := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	t.Cleanup(func() { db.Close(); cmd.Process.Kill(); cmd.Wait() })
	for i := 0; i < 80; i++ {
		if db.Ping(context.Background()).Err() == nil {
			return db
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("Redis unavailable")
	return nil
}

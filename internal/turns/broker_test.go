package turns

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/redis/go-redis/v9"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolatedRedis(t *testing.T) *redis.Client {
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

func TestBroker(t *testing.T) {
	db := isolatedRedis(t)
	const secret = "test-only-product-credential-0000000000"
	started := make(chan struct{})
	finishRun := make(chan struct{})
	complete := make(chan string, 1)
	var broker *Broker
	request := func(app, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/turns"+path, strings.NewReader(body))
		req.Header.Set("X-Turn-App", app)
		req.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		broker.ServeHTTP(w, req)
		return w
	}
	callback := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(raw)
		if hex.EncodeToString(mac.Sum(nil)) != r.Header.Get("X-Turn-Signature") {
			t.Error("bad signature")
			return
		}
		var evt map[string]string
		json.Unmarshal(raw, &evt)
		if evt["phase"] != "execute" {
			complete <- evt["phase"]
			return
		}
		path := "/" + evt["id"] + "/claim"
		if request("one", "POST", path, "").Code != 200 || request("one", "POST", path, "").Code != 409 {
			t.Error("claim must be single use")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-finishRun:
		case <-time.After(4 * time.Second):
		}
		fmt.Fprint(w, "data: second\n\n")
	}))
	defer callback.Close()
	var err error
	broker, err = New(db, "test", fmt.Sprintf(`{"one":{"origin":%q,"secret":%q},"two":{"origin":%q,"secret":"test-only-second-credential-111111111111"}}`, callback.URL, secret, callback.URL))
	if err != nil {
		t.Fatal(err)
	}
	broker.client.Transport = callback.Client().Transport
	body := `{"user":"alice","session":"a","kind":"group","nonce":"n","payload":{"ok":true}}`
	out := request("one", "POST", "", body)
	var meta map[string]string
	if json.Unmarshal(out.Body.Bytes(), &meta) != nil || meta["id"] == "" {
		t.Fatal(out.Body)
	}
	id := "/" + meta["id"]
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("worker didn't start")
	}
	if request("two", "GET", id, "").Code != 401 {
		t.Fatal("cross-app access")
	}
	if request("one", "POST", "", body).Body.String() != out.Body.String() {
		t.Fatal("not idempotent")
	}
	if request("one", "POST", "", strings.Replace(body, `"n"`, `"other"`, 1)).Code != 409 {
		t.Fatal("concurrent run admitted")
	}
	if request("one", "GET", "?user=bob&session=a", "").Body.String() != "null\n" {
		t.Fatal("cross-user access")
	}
	request("one", "POST", id+"/snapshot", `{"title":"ok"}`)
	if !strings.Contains(request("one", "GET", "?user=alice&session=a", "").Body.String(), "snapshot") {
		t.Fatal("missing live snapshot")
	}
	request("one", "DELETE", id, "")
	if !strings.Contains(request("one", "GET", id, "").Body.String(), "cancel") {
		t.Fatal("missing cancel")
	}
	close(finishRun)
	select {
	case phase := <-complete:
		if phase != "cancelled" {
			t.Fatal(phase)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no notification")
	}
	if got := request("one", "GET", id+"/stream", "").Body.String(); got != "data: first\n\ndata: second\n\n" {
		t.Fatal(got)
	}
	if got := request("one", "GET", id+"/stream?offset=13", "").Body.String(); got != "data: second\n\n" {
		t.Fatal(got)
	}
	if request("one", "GET", "?user=alice&session=a", "").Body.String() != "null\n" {
		t.Fatal("session still locked")
	}
}

func TestRejectUnsafeOrigins(t *testing.T) {
	db := &redis.Client{}
	for _, origin := range []string{"http://example.com", "https://evil@example.com", "https://example.com/path"} {
		if _, err := New(db, "x", fmt.Sprintf(`{"app":{"origin":%q,"secret":"12345678901234567890123456789012"}}`, origin)); err == nil {
			t.Fatal(origin)
		}
	}
}

func TestIMCBatchAcrossReplicas(t *testing.T) {
	db := isolatedRedis(t)
	results := make(chan string, 2)
	submit := func(text string) {
		b := &Broker{db: db}
		w := httptest.NewRecorder()
		b.batch(w, httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"key":"channel/chat","message":%q}`, text))), "product:")
		if w.Code != 200 {
			t.Errorf("batch %d", w.Code)
		}
		results <- strings.TrimSpace(w.Body.String())
	}
	go submit("photo")
	for i := 0; i < 100 && db.DBSize(context.Background()).Val() == 0; i++ {
		time.Sleep(time.Millisecond * 5)
	}
	go submit("caption")
	first, second := <-results, <-results
	if first == "[]" {
		first, second = second, first
	}
	if first != `["photo","caption"]` || second != "[]" {
		t.Fatalf("unexpected batches %s / %s", first, second)
	}
}

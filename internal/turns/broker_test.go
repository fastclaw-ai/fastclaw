package turns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/turns/testutil"
	"github.com/redis/go-redis/v9"
)

func request(b *Broker, key, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{AuthMethod: "apikey", UserID: "acct", APIKeyID: key, APIKeyType: "user"}))
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	return w
}
func resultID(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var got struct{ ID string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID == "" {
		t.Fatalf("bad submission %d %s", w.Code, w.Body)
	}
	return got.ID
}
func TestDetachedCompletion(t *testing.T) {
	for _, kind := range []string{"chat", "group"} {
		t.Run(kind, func(t *testing.T) {
			db := testutil.Redis(t)
			started, release := make(chan struct{}), make(chan struct{})
			b, _ := New(db, "test", func(w http.ResponseWriter, r *http.Request) {
				want := "/v1/chat/completions"
				if kind == "group" {
					want = "/v1/group-chat/completions"
				}
				ident, _ := auth.FromContext(r.Context())
				if r.URL.Path != want || r.Header.Get("Authorization") != "" || r.Header.Get("X-Fastclaw-End-User") != "alice" || ident.APIKeyID != "one" {
					t.Error("incorrect native request")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					t.Error("aborted with subscriber")
					return
				case <-time.After(time.Second * 4):
					return
				}
				fmt.Fprint(w, "data: second\n\n")
			})
			body := fmt.Sprintf(`{"user":"alice","session":"a","kind":%q,"nonce":"n","payload":{"stream":true}}`, kind)
			id := resultID(t, request(b, "one", "POST", "turns", body))
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("missing run")
			}
			if request(b, "two", "GET", "turns/"+id, "").Code != 404 {
				t.Fatal("cross-key access")
			}
			if request(b, "one", "POST", "turns/"+id+"/claim", "").Code != 404 {
				t.Fatal("native job exposed")
			}
			if resultID(t, request(b, "one", "POST", "turns", body)) != id {
				t.Fatal("idempotency")
			}
			if request(b, "one", "POST", "turns", strings.Replace(body, `"n"`, `"other"`, 1)).Code != 409 {
				t.Fatal("session lock")
			}
			if request(b, "one", "GET", "turns?user=bob&session=a", "").Body.String() != "null\n" {
				t.Fatal("cross-user lookup")
			}
			close(release)
			if got := request(b, "one", "GET", "turns/"+id+"/stream", "").Body.String(); got != "data: first\n\ndata: second\n\n" {
				t.Fatal(got)
			}
			if got := request(b, "one", "GET", "turns/"+id+"/stream?offset=13", "").Body.String(); got != "data: second\n\n" {
				t.Fatal(got)
			}
			if !strings.Contains(request(b, "one", "GET", "turns/"+id, "").Body.String(), "completed") {
				t.Fatal("missing result")
			}
		})
	}
}

func TestProductPull(t *testing.T) {
	db := testutil.Redis(t)
	started := make(chan struct{})
	stopped := make(chan struct{})
	b, _ := New(db, "test", func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done(); close(stopped) })
	body := `{"user":"u","session":"s","nonce":"n","kind":"direct","payload":{}}`
	path := "turn-runs/" + resultID(t, request(b, "k", "POST", "turn-runs", body))
	id := strings.TrimPrefix(path, "turn-runs/")
	db.ZAdd(context.Background(), b.prefix+"{"+digest("acct", "k")+"}:product:due", redis.Z{Member: id, Score: 0})
	if !strings.Contains(request(b, "k", "GET", "turn-runs/pending", "").Body.String(), id) {
		t.Fatal("cron could not discover unclaimed job")
	}
	if request(b, "k", "POST", path+"/claim", "").Code != 200 || request(b, "k", "POST", path+"/claim", "").Code != 409 {
		t.Fatal("single-use claim")
	}
	if strings.Contains(request(b, "k", "GET", "turn-runs/pending", "").Body.String(), id) {
		t.Fatal("duplicate cron dispatch")
	}
	for i := 0; i < 2; i++ {
		if request(b, "k", "POST", path+"/output?offset=0&code=200", "abc").Code != 200 {
			t.Fatal("retry")
		}
	}
	if request(b, "k", "POST", path+"/output?offset=0&code=200", "def").Code != 409 {
		t.Fatal("unexpected overwrite")
	}
	child := resultID(t, request(b, "k", "POST", "turns", fmt.Sprintf(`{"kind":"chat","user":"u","session":"s","nonce":"n","parent":%q,"payload":{}}`, id)))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("not started")
	}
	request(b, "k", "DELETE", path, "")
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel not propagated")
	}
	if request(b, "k", "GET", "turns/"+child+"/stream", "").Code == 200 {
		t.Fatal("cancelled result")
	}
	request(b, "k", "POST", path+"/finish?state=completed", "")
	if got := request(b, "k", "GET", path+"/stream", "").Body.String(); got != "abc" {
		t.Fatal(got)
	}
	if !strings.Contains(request(b, "k", "GET", path, "").Body.String(), "cancelled") {
		t.Fatal("cancel lost")
	}
	if request(b, "k", "GET", "turn-runs?user=u&session=s", "").Body.String() != "null\n" {
		t.Fatal("session still locked")
	}
}
func TestRejectUnsupportedCaller(t *testing.T) {
	b := &Broker{}
	for _, typ := range []string{"agent", "admin", ""} {
		req := httptest.NewRequest("GET", "/v1/turns", nil)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{UserID: "user", AuthMethod: "apikey", APIKeyID: "one", APIKeyType: typ})))
		if w.Code != 403 {
			t.Fatal("unexpected access")
		}
	}
}

func TestIMCBatchAcrossReplicas(t *testing.T) {
	db := testutil.Redis(t)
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

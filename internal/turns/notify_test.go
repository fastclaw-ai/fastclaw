package turns

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/billing"
	"github.com/fastclaw-ai/fastclaw/internal/turns/testutil"
	"github.com/redis/go-redis/v9"
)

const testURL = "https://93.184.216.34/api/fastclaw/notify"
const testToken = "existing-api-key-test-only"

type notifyTransport func(*http.Request) int

func (f notifyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: f(r), Body: http.NoBody, Header: http.Header{"Location": {"https://93.184.216.34/unexpected"}}}, nil
}

func submitNotification(b *Broker, path, kind, dest string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"kind":%q,"user":"alice","session":"a","nonce":"once","payload":{},"notify_url":%q}`, kind, dest)
	r := httptest.NewRequest("POST", "/v1/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testToken)
	r = r.WithContext(auth.WithIdentity(r.Context(), auth.Identity{AuthMethod: "apikey", UserID: "acct", APIKeyID: "one", APIKeyType: "user"}))
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

func startNotifications(t *testing.T, b *Broker) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); b.RunNotifications(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func waitNotify(t *testing.T, check func() bool) {
	t.Helper()
	end := time.Now().Add(4 * time.Second)
	for !check() {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for notification")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNotificationRecovery(t *testing.T) {
	db := testutil.Redis(t)
	var executions, deliveries atomic.Int32
	b, _ := New(db, "test", func(w http.ResponseWriter, r *http.Request) {
		executions.Add(1)
		fmt.Fprint(w, `{"answer":"private"}`)
	})
	id := resultID(t, submitNotification(b, "turns", "chat", testURL))
	path := "turns/" + id
	if request(b, "one", "GET", path+"/stream", "").Code != 200 {
		t.Fatal("missing stream")
	}
	if resultID(t, submitNotification(b, "turns", "chat", testURL+"-other")) != id {
		t.Fatal("duplicate submission")
	}
	k := b.prefix + "{" + digest("acct", "one") + "}:agent:" + id
	ctx := t.Context()
	if score, err := db.ZScore(ctx, b.notifyQueue(), k).Result(); err != nil || score != 0 {
		t.Fatal("not ready", score, err)
	}
	info := request(b, "one", "GET", path, "").Body.String()
	if strings.Contains(info, testURL) || strings.Contains(info, testToken) || !strings.Contains(info, `"notify_state":"pending"`) {
		t.Fatal("invalid public state")
	}
	// Simulate a worker disappearing after it has reserved a delivery.
	if got := leaseNotification.Run(ctx, db, []string{b.notifyQueue()}, 1, 2).Val(); got != k {
		t.Fatal("lease", got)
	}
	receiver := notifyTransport(func(r *http.Request) int {
		n := deliveries.Add(1)
		data, _ := io.ReadAll(r.Body)
		if r.URL.String() != testURL || r.Method != "POST" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || string(data) != `{"task_id":"`+id+`"}` {
			t.Error("unexpected callback request")
		}
		sig := r.Header.Get(billing.SignatureHeader)
		ts, _ := strconv.ParseInt(strings.TrimPrefix(strings.Split(sig, ",")[0], "t="), 10, 64)
		if ts == 0 || sig != billing.Sign(notifySecret(testToken, id), ts, data) {
			t.Error("invalid signature")
		}
		if request(b, "one", "GET", path+"/result", "").Body.String() != `{"answer":"private"}` || request(b, "two", "GET", path+"/result", "").Code != 404 {
			t.Error("result not ready or exposed")
		}
		if n == 1 {
			return 307
		}
		return 204
	})
	for range 2 {
		replica, _ := New(db, "test", b.execute)
		replica.notifyClient.Transport = receiver
		startNotifications(t, replica)
	}
	waitNotify(t, func() bool { return db.HGet(ctx, k+":notify", "attempts").Val() == "1" })
	if deliveries.Load() != 1 {
		t.Fatal("redirect followed or duplicate attempt")
	}
	db.ZAdd(ctx, b.notifyQueue(), redis.Z{Member: k, Score: 0})
	waitNotify(t, func() bool { return db.HGet(ctx, k, "notify_state").Val() == "delivered" })
	if deliveries.Load() != 2 || executions.Load() != 1 || db.Exists(ctx, k+":notify").Val() != 0 || db.ZCard(ctx, b.notifyQueue()).Val() != 0 {
		t.Fatal("notification was not settled exactly once")
	}
}

func TestNotifyTerminalStates(t *testing.T) {
	for _, want := range []string{"failed", "cancelled", "completed"} {
		t.Run(want, func(t *testing.T) {
			db := testutil.Redis(t)
			b, _ := New(db, "test", func(w http.ResponseWriter, r *http.Request) {
				switch want {
				case "failed":
					http.Error(w, "failed", 500)
				case "cancelled":
					select {
					case <-r.Context().Done():
					case <-time.After(3 * time.Second):
					}
				default:
					fmt.Fprint(w, "ok")
				}
			})
			id := resultID(t, submitNotification(b, "turns", "group", testURL))
			if want == "cancelled" {
				request(b, "one", "DELETE", "turns/"+id, "")
			}
			b.notifyClient.Transport = notifyTransport(func(r *http.Request) int {
				var status struct{ State string }
				err := json.Unmarshal(request(b, "one", "GET", "turns/"+id, "").Body.Bytes(), &status)
				if err != nil || status.State != want {
					t.Error("callback preceded result", status, err)
				}
				return 200
			})
			startNotifications(t, b)
			waitNotify(t, func() bool {
				return strings.Contains(request(b, "one", "GET", "turns/"+id, "").Body.String(), `"notify_state":"delivered"`)
			})
		})
	}
}

func TestNotifyDestinations(t *testing.T) {
	t.Setenv(billing.EnvAllowPrivate, "true")
	b, _ := New(testutil.Redis(t), "test", func(http.ResponseWriter, *http.Request) { t.Error("invalid notification was accepted") })
	for _, dest := range []string{"http://93.184.216.34/", "https://localhost/", "https://10.0.0.1/a", "https://[::1]/", "https://169.254.169.254/", "https://user:pw@93.184.216.34/", testURL + "#x", "https://93.184.216.34:8443/", "relative", testURL + strings.Repeat("a", 2048)} {
		if submitNotification(b, "turns", "chat", dest).Code != 400 {
			t.Error("accepted", dest)
		}
	}
	if submitNotification(b, "turn-runs", "imc", testURL).Code != 400 {
		t.Error("unexpected product callback")
	}
	if _, err := billing.PublicHookDial(t.Context(), "tcp", "127.0.0.1:443"); err == nil || !strings.Contains(err.Error(), "blocked address") {
		t.Fatal("dial did not guard private targets")
	}
}

// Keep the signature fixture shared with sdk/turn-notify.test.mjs.
func TestNotificationSDKSignature(t *testing.T) {
	got := billing.Sign(notifySecret("example-test-key", "EXAMPLE123"), 1720000000, []byte(`{"task_id":"EXAMPLE123"}`))
	if got != "t=1720000000,v1=53328e30ee40eec96185c92c85fbbd6980a2fc34c85925ab02c0866cdffa1690" {
		t.Fatal("SDK signature mismatch")
	}
}

func TestNotificationDeadlineAndExhaustion(t *testing.T) {
	db := testutil.Redis(t)
	b, _ := New(db, "test", func(http.ResponseWriter, *http.Request) { t.Fatal("must not rerun agent") })
	ctx := t.Context()
	k := "test:turns:{scope}:agent:lost"
	// Simulate a gateway that stopped before the turn could be completed.
	db.HSet(ctx, k, "user", "alice", "session", "s", "state", "running", "notify_state", "pending", "deadline", 1)
	db.HSet(ctx, k+":notify", "url", testURL, "secret", "x", "attempts", len(retryDelays))
	db.ZAdd(ctx, b.notifyQueue(), redis.Z{Member: k, Score: 1})
	b.notifyClient.Transport = notifyTransport(func(r *http.Request) int {
		if db.HGet(ctx, k, "state").Val() != "failed" {
			t.Error("not terminal at delivery")
		}
		return 503
	})
	startNotifications(t, b)
	waitNotify(t, func() bool { return db.HGet(ctx, k, "notify_state").Val() == "failed" })
	if db.ZCard(ctx, b.notifyQueue()).Val() != 0 || db.Exists(ctx, k+":notify").Val() != 0 {
		t.Fatal("retry exhaustion did not discard callback data")
	}
}

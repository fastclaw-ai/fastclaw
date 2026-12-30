package turns

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/billing"
	"github.com/redis/go-redis/v9"
)

// Never persist the bearer token. This signing key is useful only for a
// notification about this particular task, not for accessing its result.
func notifySecret(token, id string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("fastclaw.turn.notify.v1\x00" + id))
	return string(mac.Sum(nil))
}

func validNotifyURL(ctx context.Context, raw string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, "#\r\n\t ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" ||
		(u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	return billing.ValidatePublicHookURL(ctx, raw) == nil
}

func newNotifyClient() *http.Client {
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{DialContext: billing.PublicHookDial, IdleConnTimeout: time.Minute, MaxIdleConns: 32, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (b *Broker) notifyQueue() string { return b.prefix + "notifications" }

// The sorted set initially holds the turn deadline. Finishing normally
// advances it to "now" in the same Redis script that publishes the result.
// A lease also serves as a retry if the delivering process disappears.
var leaseNotification = redis.NewScript(`
local jobs=redis.call('ZRANGEBYSCORE',KEYS[1],'-inf',ARGV[1],'LIMIT',0,1)
if #jobs==0 then return nil end
redis.call('ZADD',KEYS[1],ARGV[2],jobs[1])
return jobs[1]`)

var settleNotification = redis.NewScript(`
if redis.call('ZSCORE',KEYS[1],KEYS[2])~=ARGV[1] then return 0 end
if ARGV[2]=='pending' then
 redis.call('HINCRBY',KEYS[3],'attempts',1)
 redis.call('ZADD',KEYS[1],ARGV[3],KEYS[2])
else
 redis.call('ZREM',KEYS[1],KEYS[2])
 redis.call('DEL',KEYS[3])
end
if redis.call('EXISTS',KEYS[2])==1 then
 redis.call('HSET',KEYS[2],'notify_state',ARGV[2])
end
return 1`)

var retryDelays = [...]time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// RunNotifications runs once per gateway. Polling picks up retries and work
// left by other replicas, while the local wakeup handles the common path.
func (b *Broker) RunNotifications(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		now := time.Now().Unix()
		lease := now + 30
		k, err := leaseNotification.Run(ctx, b.db, []string{b.notifyQueue()}, now, lease).Text()
		if err != nil {
			<-slots
			if err != redis.Nil && ctx.Err() == nil {
				slog.Warn("turn notification queue unavailable")
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-b.wake:
			}
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			b.deliverNotification(ctx, k, lease)
		})
	}
}

func (b *Broker) deliverNotification(ctx context.Context, k string, lease int64) {
	idx := strings.LastIndexByte(k, ':')
	if idx < 0 || !name.MatchString(k[idx+1:]) {
		return
	}
	p, id := k[:idx+1], k[idx+1:]
	info, err := b.db.HMGet(ctx, k, "state", "deadline").Result()
	if err != nil {
		return
	}
	if info[0] == "running" {
		// No process survived to finish this task. Publish a terminal failure
		// before notifying the caller, even if no one ever polls this turn.
		deadline, _ := info[1].(string)
		if !expired("running", deadline) || b.complete(p, id, "failed") != nil {
			return
		}
	}
	out := k + ":notify"
	var record struct {
		URL      string `redis:"url"`
		Secret   string `redis:"secret"`
		Attempts int    `redis:"attempts"`
	}
	if err := b.db.HGetAll(ctx, out).Scan(&record); err != nil {
		return
	}
	state, next := "failed", int64(0)
	if info[0] != nil && record.URL != "" && record.Secret != "" {
		if b.sendNotification(ctx, record.URL, record.Secret, id) {
			state = "delivered"
		} else if record.Attempts < len(retryDelays) {
			state = "pending"
			next = time.Now().Add(retryDelays[record.Attempts]).Unix()
		}
	}
	if state == "failed" {
		slog.Warn("turn notification exhausted", "id", id)
	}
	if err := settleNotification.Run(ctx, b.db, []string{b.notifyQueue(), k, out}, lease, state, next).Err(); err != nil && ctx.Err() == nil {
		slog.Warn("turn notification acknowledgement unavailable", "id", id)
	}
}

func (b *Broker) sendNotification(ctx context.Context, destination, secret, id string) bool {
	body, _ := json.Marshal(map[string]string{"task_id": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, destination, bytes.NewReader(body))
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "FastClaw-Turn/1")
	req.Header.Set(billing.SignatureHeader, billing.Sign(secret, time.Now().Unix(), body))
	resp, err := b.notifyClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

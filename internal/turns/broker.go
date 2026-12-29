// Package turns owns detached product runs. FastClaw keeps the product's
// signed execution request open even when every browser has disconnected.
// Products keep their existing policy, streaming transforms and settlement.
package turns

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type App struct{ Origin, Secret string }
type Broker struct {
	db     *redis.Client
	apps   map[string]App
	client *http.Client
	prefix string
}

var name = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")

const lifetime = 30 * time.Minute
const retention = time.Hour
const maxStream = 16 << 20

func New(db *redis.Client, prefix, raw string) (*Broker, error) {
	if db == nil {
		return nil, errors.New("turns require Redis")
	}
	b := &Broker{db: db, prefix: prefix + ":turns:", client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if json.Unmarshal([]byte(raw), &b.apps) != nil || len(b.apps) == 0 {
		return nil, errors.New("invalid FASTCLAW_TURN_APPS")
	}
	seen := map[string]bool{}
	for id, a := range b.apps {
		u, err := url.Parse(a.Origin)
		if !name.MatchString(id) || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || a.Origin != "https://"+u.Host || len(a.Secret) < 32 || seen[a.Secret] {
			return nil, errors.New("invalid turn app origin, name or secret")
		}
		seen[a.Secret] = true
	}
	return b, nil
}

type job struct {
	User, Session, Kind, Nonce string
	Payload                    json.RawMessage
}

func digest(parts ...string) string {
	v, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(v))
}

func respond(w http.ResponseWriter, x any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(x)
}

func unavailable(w http.ResponseWriter) { http.Error(w, "turn store unavailable", 503) }

// All keys for one product share a Redis cluster slot. A session has at
// most one active run. Repeated submissions return the original run id.
var submit = redis.NewScript(`
local old=redis.call('GET',KEYS[1])
if old then return old end
if redis.call('EXISTS',KEYS[2])==1 then return 'busy' end
redis.call('SET',KEYS[1],ARGV[1],'EX',ARGV[4])
redis.call('SET',KEYS[2],ARGV[1],'EX',ARGV[5])
redis.call('SET',KEYS[3],ARGV[2],'EX',ARGV[5])
redis.call('HSET',KEYS[4],'state','queued','kind',ARGV[6],'user',ARGV[7],'session',ARGV[8])
redis.call('EXPIRE',KEYS[4],ARGV[4])
redis.call('ZADD',KEYS[5],ARGV[3],ARGV[1])
redis.call('ZADD',KEYS[6],ARGV[9],ARGV[1])
redis.call('EXPIRE',KEYS[6],ARGV[5])
return ARGV[1]`)
var claim = redis.NewScript(`
if redis.call('HGET',KEYS[2],'cancel') then return nil end
local data=redis.call('GET',KEYS[1])
if not data then return nil end
redis.call('DEL',KEYS[1])
redis.call('HSET',KEYS[2],'state','running')
return data`)
var cancelTurn = redis.NewScript(`
local state=redis.call('HGET',KEYS[1],'state')
if state=='queued' or state=='running' then
 redis.call('HSET',KEYS[1],'cancel','1')
 redis.call('DEL',KEYS[2])
 return 1
end
return 0`)
var finish = redis.NewScript(`
if redis.call('GET',KEYS[1])==ARGV[1] then redis.call('DEL',KEYS[1]) end
redis.call('ZREM',KEYS[2],ARGV[1])
redis.call('ZREM',KEYS[3],ARGV[1])
redis.call('HSET',KEYS[4],'state',ARGV[2])
redis.call('DEL',KEYS[5])
return 1`)

func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	app := r.Header.Get("X-Turn-App")
	a, ok := b.apps[app]
	if !ok || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.Secret)) {
		http.Error(w, "unauthorized", 401)
		return
	}
	p := b.prefix + "{" + app + "}:"
	c := r.Context()
	q := r.URL.Query()
	path := strings.TrimPrefix(r.URL.Path, "/v1/turns")
	if path == "/batch" && r.Method == "POST" {
		b.batch(w, r, p)
		return
	}
	if path == "" && r.Method == "POST" {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		var j job
		if err != nil || json.Unmarshal(raw, &j) != nil || !name.MatchString(j.Kind) ||
			j.User == "" || j.Nonce == "" || j.Session == "" ||
			len(j.Session)+len(j.User)+len(j.Nonce) > 4096 {
			http.Error(w, "invalid job", 400)
			return
		}
		id := rand.Text()
		k := p + id
		now := time.Now()
		keys := []string{
			p + "nonce:" + digest(j.User, j.Session, j.Nonce),
			p + "active:" + digest(j.User, j.Session),
			k + ":input", k, p + "due", p + "user:" + digest(j.User),
		}
		result, err := submit.Run(c, b.db, keys, id, raw, now.Unix(),
			int(retention.Seconds()), int(lifetime.Seconds())+60,
			j.Kind, j.User, j.Session, now.Add(lifetime).Unix()).Text()
		if err != nil {
			unavailable(w)
			return
		}
		if result == "busy" {
			http.Error(w, "busy", 409)
			return
		}
		if result == id {
			go b.dispatch(app, id)
		}
		respond(w, map[string]string{"id": result})
		return
	}
	if path == "" && r.Method == "GET" {
		user := q.Get("user")
		if q.Get("session") == "" {
			ids, err := b.db.ZRangeByScore(c, p+"user:"+digest(user), &redis.ZRangeBy{Min: strconv.FormatInt(time.Now().Unix(), 10), Max: "+inf"}).Result()
			if err != nil {
				unavailable(w)
				return
			}
			sessions := []string{}
			for _, id := range ids {
				if s, e := b.db.HGet(c, p+id, "session").Result(); e == nil {
					sessions = append(sessions, s)
				}
			}
			respond(w, sessions)
			return
		}
		id, e := b.db.Get(c, p+"active:"+digest(user, q.Get("session"))).Result()
		if e == redis.Nil {
			respond(w, nil)
			return
		}
		if e != nil {
			unavailable(w)
			return
		}
		path = "/" + id
	}
	id, op, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !name.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	k := p + id
	if r.Method == "GET" && op == "" && q.Get("control") == "1" {
		parts, e := b.db.HMGet(c, k, "state", "cancel").Result()
		if e != nil {
			unavailable(w)
			return
		}
		if parts[0] == nil {
			http.NotFound(w, r)
			return
		}
		respond(w, map[string]any{"id": id, "state": parts[0], "cancel": parts[1]})
		return
	}
	info, err := b.db.HGetAll(c, k).Result()
	if err != nil {
		unavailable(w)
		return
	}
	if info["state"] == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method + " " + op {
	case "POST claim":
		v, e := claim.Run(c, b.db, []string{k + ":input", k}).Text()
		if e == redis.Nil {
			http.Error(w, "already claimed", 409)
			return
		}
		if e != nil {
			unavailable(w)
			return
		}
		respond(w, json.RawMessage(v))
	case "GET ":
		info["id"] = id
		respond(w, info)
	case "DELETE ":
		if cancelTurn.Run(c, b.db, []string{k, k + ":input"}).Err() != nil {
			unavailable(w)
			return
		}
		respond(w, true)
	case "POST snapshot":
		v, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		if e != nil || !json.Valid(v) {
			http.Error(w, "invalid snapshot", 400)
			return
		}
		if b.db.HSet(c, k, "snapshot", v).Err() != nil {
			unavailable(w)
			return
		}
		respond(w, true)
	case "GET stream":
		b.stream(w, r, k)
	default:
		http.NotFound(w, r)
	}
}

func (b *Broker) stream(w http.ResponseWriter, r *http.Request, k string) {
	pos, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if pos < 0 || pos > maxStream {
		http.Error(w, "invalid cursor", 400)
		return
	}
	started := false
	for {
		c := r.Context()
		fields, e := b.db.HMGet(c, k, "state", "code", "mime").Result()
		if e != nil {
			if !started {
				unavailable(w)
			}
			return
		}
		done := fields[0] != "queued" && fields[0] != "running"
		if fields[1] != nil {
			if !started {
				code, _ := strconv.Atoi(fields[1].(string))
				w.Header().Set("Content-Type", fields[2].(string))
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(code)
				started = true
			}
			chunk, e := b.db.GetRange(c, k+":out", pos, pos+65535).Bytes()
			if e != nil {
				return
			}
			if len(chunk) > 0 {
				if _, e = w.Write(chunk); e != nil {
					return
				}
				pos += int64(len(chunk))
				http.NewResponseController(w).Flush()
				continue
			}
		}
		if done {
			if !started && fields[0] == "cancelled" {
				w.WriteHeader(http.StatusNoContent)
			} else if !started {
				http.Error(w, "turn failed", 502)
			} else if fields[0] == "failed" && fields[2] == "text/event-stream" {
				io.WriteString(w, "\n\ndata: {\"type\":\"error\",\"message\":\"Turn interrupted\"}\n\n")
			}
			return
		}
		select {
		case <-c.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// A dispatch lease is retried only until the product takes its single-use
// claim. Never silently rerun an agent or a payment after an ambiguous failure.
var lease = redis.NewScript(`
local due=redis.call('ZSCORE',KEYS[1],ARGV[1])
if not due or tonumber(due)>tonumber(ARGV[2]) then return 0 end
redis.call('ZADD',KEYS[1],ARGV[3],ARGV[1])
return 1`)

func (b *Broker) Run(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			for app := range b.apps {
				p := b.prefix + "{" + app + "}:"
				ids, err := b.db.ZRangeByScore(ctx, p+"due", &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(now.Unix(), 10), Count: 64}).Result()
				if err != nil {
					continue
				}
				for _, id := range ids {
					go b.dispatch(app, id)
				}
			}
		}
	}
}

func (b *Broker) callback(ctx context.Context, app, id, phase string) (*http.Response, error) {
	a := b.apps[app]
	body, _ := json.Marshal(map[string]string{"id": id, "phase": phase, "time": strconv.FormatInt(time.Now().Unix(), 10)})
	h := hmac.New(sha256.New, []byte(a.Secret))
	h.Write(body)
	req, err := http.NewRequestWithContext(ctx, "POST", a.Origin+"/api/fastclaw/turn", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Turn-Signature", hex.EncodeToString(h.Sum(nil)))
	req.Header.Set("Content-Type", "application/json")
	return b.client.Do(req)
}

func (b *Broker) dispatch(app, id string) {
	c, cancel := context.WithTimeout(context.Background(), lifetime)
	defer cancel()
	p := b.prefix + "{" + app + "}:"
	k := p + id
	now := time.Now().Unix()
	n, err := lease.Run(c, b.db, []string{p + "due"}, id, now, now+30).Int()
	if err != nil || n != 1 {
		return
	}
	meta, err := b.db.HGetAll(c, k).Result()
	if err != nil {
		return
	}
	if len(meta) == 0 {
		b.db.ZRem(c, p+"due", id)
		return
	}
	state := "failed"
	if meta["state"] == "queued" && meta["cancel"] != "1" {
		// Renew while the signed execution request is live.
		go func() {
			tick := time.NewTicker(8 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-c.Done():
					return
				case <-tick.C:
					b.db.ZAddXX(c, p+"due", redis.Z{Member: id, Score: float64(time.Now().Unix() + 30)})
				}
			}
		}()
		res, e := b.callback(c, app, id, "execute")
		if e == nil {
			defer res.Body.Close()
			if res.StatusCode/100 != 3 && b.db.HGet(c, k, "state").Val() == "running" {
				if e = b.capture(c, k, res); e == nil && res.StatusCode < 300 {
					state = "completed"
				}
			}
		}
		if state == "failed" {
			pending, e := b.db.Exists(c, k+":input").Result()
			if e == nil && pending > 0 {
				// An unreachable product may recover. Limit retries, so a broken
				// origin does not hold a session for the entire retention window.
				attempts, e := b.db.HIncrBy(c, k, "attempts", 1).Result()
				if e != nil || attempts < 5 {
					return
				}
			}
		}
	}
	cancel()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if b.db.HGet(ctx, k, "cancel").Val() == "1" {
		state = "cancelled"
	}
	if state == "failed" {
		slog.Warn("turn failed", "app", app, "id", id)
	}
	err = finish.Run(ctx, b.db, []string{p + "active:" + digest(meta["user"], meta["session"]), p + "user:" + digest(meta["user"]), p + "due", k, k + ":input"}, id, state).Err()
	if err != nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		resp, e := b.callback(ctx, app, id, state)
		if e == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}
	slog.Warn("turn completion delivery failed", "app", app, "id", id)
}

func (b *Broker) capture(c context.Context, k string, res *http.Response) error {
	mime := "application/json"
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		mime = "text/event-stream"
	}
	if err := b.db.HSet(c, k, "code", res.StatusCode, "mime", mime).Err(); err != nil {
		return err
	}
	buf := make([]byte, 32768)
	total := 0
	for {
		n, e := res.Body.Read(buf)
		if n > 0 {
			total += n
			if total > maxStream {
				// Finishing the product response lets it settle even if its
				// retained output is too large for the replay window.
				_, _ = io.Copy(io.Discard, res.Body)
				return errors.New("turn replay limit exceeded")
			}
			_, err := b.db.TxPipelined(c, func(pipe redis.Pipeliner) error {
				pipe.Append(c, k+":out", string(buf[:n]))
				pipe.Expire(c, k+":out", retention)
				return nil
			})
			if err != nil {
				_, _ = io.Copy(io.Discard, res.Body)
				return err
			}
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}

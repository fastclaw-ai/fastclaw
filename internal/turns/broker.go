// Package turns runs native completions independently of their HTTP readers.
// A separate turn-run holds the product's orchestration, UI replay and
// settlement state. Both APIs scope results to a User key ID.
// Native completions may also signal a caller-supplied HTTPS endpoint.
package turns

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/drain"
	"github.com/fastclaw-ai/fastclaw/internal/users"
	"github.com/redis/go-redis/v9"
)

type Broker struct {
	db           *redis.Client
	execute      http.HandlerFunc
	prefix       string
	notifyClient *http.Client
	wake         chan struct{}
}

var name = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")

const lifetime = 30 * time.Minute
const retention = time.Hour
const maxStream = 16 << 20

func New(db *redis.Client, prefix string, execute http.HandlerFunc) (*Broker, error) {
	if db == nil || execute == nil {
		return nil, errors.New("turns require Redis and a completion handler")
	}
	return &Broker{db: db, prefix: prefix + ":turns:", execute: execute, notifyClient: newNotifyClient(), wake: make(chan struct{}, 1)}, nil
}

type job struct {
	User, Session, Kind, Nonce         string
	Payload                            json.RawMessage
	Parent, Agent, SessionKey, Channel string
	NotifyURL                          string `json:"notify_url"`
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
if ARGV[10]=='queued' then redis.call('SET',KEYS[3],ARGV[2],'EX',ARGV[5]) end
redis.call('HSET',KEYS[4],'state',ARGV[10],'kind',ARGV[6],'user',ARGV[7],'session',ARGV[8],'deadline',ARGV[9])
redis.call('EXPIRE',KEYS[4],ARGV[4])
if ARGV[10]=='queued' then
 redis.call('ZADD',KEYS[5],ARGV[3],ARGV[1])
 redis.call('EXPIRE',KEYS[5],ARGV[4])
end
redis.call('ZADD',KEYS[6],ARGV[9],ARGV[1])
redis.call('EXPIRE',KEYS[6],ARGV[5])
if KEYS[7] then
 redis.call('HSET',KEYS[4],'notify_state','pending')
 redis.call('HSET',KEYS[8],'url',ARGV[11],'secret',ARGV[12])
 redis.call('EXPIRE',KEYS[8],ARGV[4])
 redis.call('ZADD',KEYS[7],ARGV[9],KEYS[4])
 redis.call('EXPIRE',KEYS[7],ARGV[4])
end
return ARGV[1]`)
var claim = redis.NewScript(`
if redis.call('HGET',KEYS[2],'cancel') then return nil end
local data=redis.call('GET',KEYS[1])
if not data then return nil end
redis.call('DEL',KEYS[1])
redis.call('HSET',KEYS[2],'state','running')
redis.call('ZREM',KEYS[3],ARGV[1])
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
local state=redis.call('HGET',KEYS[4],'state')
if state~='running' and state~='queued' then return 0 end
if redis.call('HGET',KEYS[4],'cancel') then ARGV[2]='cancelled' end
if redis.call('GET',KEYS[1])==ARGV[1] then redis.call('DEL',KEYS[1]) end
redis.call('ZREM',KEYS[2],ARGV[1])
redis.call('ZREM',KEYS[3],ARGV[1])
redis.call('HSET',KEYS[4],'state',ARGV[2])
redis.call('DEL',KEYS[5])
if KEYS[6] and redis.call('ZSCORE',KEYS[6],KEYS[4])==redis.call('HGET',KEYS[4],'deadline') then
 redis.call('ZADD',KEYS[6],0,KEYS[4])
end
return 1`)

func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ident, ok := auth.FromContext(r.Context())
	if !ok || ident.AuthMethod != "apikey" || ident.APIKeyType != users.APIKeyTypeUser || ident.ReadOnly() || ident.EndUser != "" {
		http.Error(w, "a user API key is required", 403)
		return
	}
	// Stable across a token rotation, isolated even for keys of the same owner.
	if ident.APIKeyID == "" || ident.AccountID() == "" {
		http.Error(w, "missing key identity", 403)
		return
	}
	base := b.prefix + "{" + digest(ident.AccountID(), ident.APIKeyID) + "}:"
	product := strings.HasPrefix(r.URL.Path, "/v1/turn-runs")
	prefix, p := "/v1/turns", base+"agent:"
	if product {
		prefix, p = "/v1/turn-runs", base+"product:"
	}
	c := r.Context()
	q := r.URL.Query()
	path := strings.TrimPrefix(r.URL.Path, prefix)
	if product && path == "/pending" && r.Method == "GET" {
		ids, e := b.db.ZRangeByScore(c, p+"due", &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(time.Now().Unix(), 10), Count: 64}).Result()
		if e != nil {
			unavailable(w)
			return
		}
		pending := []string{}
		for _, id := range ids {
			n, err := b.db.Exists(c, p+id+":input").Result()
			if err != nil {
				unavailable(w)
				return
			}
			if n == 1 {
				pending = append(pending, id)
			} else {
				b.db.ZRem(c, p+"due", id)
			}
		}
		respond(w, pending)
		return
	}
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
		if drain.Draining() {
			unavailable(w)
			return
		}
		state := "queued"
		if !product {
			if !validCompletion(j) {
				http.Error(w, "invalid completion", 400)
				return
			}
			if j.Parent != "" {
				meta, e := b.db.HMGet(c, base+"product:"+j.Parent, "state", "cancel").Result()
				if e != nil {
					unavailable(w)
					return
				}
				if meta[0] != "running" || meta[1] != nil {
					http.Error(w, "inactive parent", 409)
					return
				}
			}
			state = "running"
			raw = nil
		}
		id := rand.Text()
		k := p + id
		now := time.Now()
		keys := []string{
			p + "nonce:" + digest(j.User, j.Session, j.Nonce),
			p + "active:" + digest(j.User, j.Session),
			k + ":input", k, p + "due", p + "user:" + digest(j.User),
		}
		args := []any{id, raw, now.Add(10 * time.Second).Unix(),
			int(retention.Seconds()), int(lifetime.Seconds()) + 60,
			j.Kind, j.User, j.Session, now.Add(lifetime).Unix(), state}
		if j.NotifyURL != "" {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if product || !ok || token == "" || !validNotifyURL(c, j.NotifyURL) {
				http.Error(w, "invalid notify_url", 400)
				return
			}
			keys = append(keys, b.notifyQueue(), k+":notify")
			args = append(args, j.NotifyURL, notifySecret(token, id))
			j.NotifyURL = "" // only the outbox needs the destination
		}
		result, err := submit.Run(c, b.db, keys, args...).Text()
		if err != nil {
			unavailable(w)
			return
		}
		if result == "busy" {
			http.Error(w, "busy", 409)
			return
		}
		if result == id && !product {
			done := drain.Track()
			go func() { defer done(); b.run(ident, base, p, id, j) }()
		}
		respond(w, map[string]any{"id": result, "created": result == id})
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
	if !product && op != "" && op != "stream" && op != "result" {
		http.NotFound(w, r)
		return
	}
	if product && r.Method == "POST" && op == "output" {
		b.output(w, r, k)
		return
	}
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
	if expired(info["state"], info["deadline"]) {
		if err := b.complete(p, id, "failed"); err != nil {
			unavailable(w)
			return
		}
		info["state"] = "failed"
	}
	switch r.Method + " " + op {
	case "POST finish":
		state := q.Get("state")
		if state != "completed" && state != "failed" {
			http.Error(w, "invalid state", 400)
			return
		}
		if err := b.complete(p, id, state); err != nil {
			unavailable(w)
			return
		}
		respond(w, true)
	case "POST claim":
		v, e := claim.Run(c, b.db, []string{k + ":input", k, p + "due"}, id).Text()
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
		info["result_path"] = prefix + "/" + id + "/result"
		respond(w, info)
	case "DELETE ":
		if cancelTurn.Run(c, b.db, []string{k, k + ":input"}).Err() != nil {
			unavailable(w)
			return
		}
		if info["state"] == "queued" {
			_ = b.complete(p, id, "cancelled")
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
	case "GET result":
		if info["state"] == "running" || info["state"] == "queued" {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		b.stream(w, r, p, id)
	case "GET stream":
		b.stream(w, r, p, id)
	default:
		http.NotFound(w, r)
	}
}

func (b *Broker) stream(w http.ResponseWriter, r *http.Request, p, id string) {
	k := p + id
	cursor := r.URL.Query().Get("offset")
	if cursor == "" {
		cursor = "0"
	}
	pos, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || pos < 0 || pos > maxStream {
		http.Error(w, "invalid cursor", 400)
		return
	}
	started := false
	for {
		c := r.Context()
		fields, e := b.db.HMGet(c, k, "state", "code", "mime", "deadline").Result()
		if e != nil {
			if !started {
				unavailable(w)
			}
			return
		}
		if expired(fmt.Sprint(fields[0]), fmt.Sprint(fields[3])) {
			b.complete(p, id, "failed")
			fields[0] = "failed"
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

package turns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/redis/go-redis/v9"
)

func validCompletion(j job) bool {
	if j.Kind != "chat" && j.Kind != "group" || j.Parent != "" && !name.MatchString(j.Parent) {
		return false
	}
	var fields struct{ User string }
	return len(j.Payload) > 0 && j.Payload[0] == '{' && json.Unmarshal(j.Payload, &fields) == nil &&
		(fields.User == "" || fields.User == j.User) && len(j.Agent)+len(j.Channel)+len(j.SessionKey) < 4096
}

func expired(state, deadline string) bool {
	t, _ := strconv.ParseInt(deadline, 10, 64)
	return (state == "running" || state == "queued") && t > 0 && time.Now().Unix() >= t
}

func (b *Broker) complete(p, id, state string) error {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	k := p + id
	pair, err := b.db.HMGet(ctx, k, "user", "session", "notify_state").Result()
	if err != nil {
		return err
	}
	if pair[0] == nil || pair[1] == nil {
		return redis.Nil
	}
	user, session := pair[0].(string), pair[1].(string)
	keys := []string{p + "active:" + digest(user, session), p + "user:" + digest(user), p + "due", k, k + ":input"}
	if pair[2] == "pending" {
		keys = append(keys, b.notifyQueue())
	}
	err = finish.Run(ctx, b.db, keys, id, state).Err()
	if err == nil && pair[2] == "pending" {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
	return err
}

// No token, browser cookie, original request context or caller-selected URL
// reaches the runner. Only the authenticated identity and completion fields do.
func (b *Broker) run(ident auth.Identity, base, p, id string, j job) {
	state := "failed"
	ctx, cancel := context.WithTimeout(auth.WithIdentity(context.Background(), ident), lifetime)
	defer func() {
		if recover() != nil {
			slog.Error("native turn panicked", "id", id)
		}
		cancel()
		if err := b.complete(p, id, state); err != nil {
			slog.Warn("cannot finish native turn", "id", id)
		}
	}()
	k := p + id
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				stopped, e := b.db.HExists(ctx, k, "cancel").Result()
				if e == nil && stopped {
					cancel()
					return
				}
				if j.Parent != "" {
					status, e := b.db.HMGet(ctx, base+"product:"+j.Parent, "state", "cancel").Result()
					if e == nil && (status[0] != "running" || status[1] != nil) {
						cancel()
						return
					}
				}
			}
		}
	}()
	path := "/v1/chat/completions"
	if j.Kind == "group" {
		path = "/v1/group-chat/completions"
	}
	req, err := http.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(j.Payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fastclaw-End-User", j.User)
	req.Header.Set("X-Fastclaw-Agent-Id", j.Agent)
	req.Header.Set("X-Fastclaw-Session-Key", j.SessionKey)
	req.Header.Set("X-Fastclaw-Channel", j.Channel)
	w := &completionWriter{ctx: ctx, b: b, k: k, h: make(http.Header)}
	b.execute(w, req)
	if w.err == nil && w.code >= 200 && w.code < 300 && ctx.Err() == nil {
		state = "completed"
	}
}

// Append exactly once across a dropped HTTP acknowledgement. An offset
// conflict never replaces previously published frames.
var appendOutput = redis.NewScript(`
if redis.call('HGET',KEYS[1],'state')~='running' then return 0 end
local size=redis.call('STRLEN',KEYS[2])
local offset=tonumber(ARGV[1])
if offset~=size then
 if string.len(ARGV[2])>0 and offset+string.len(ARGV[2])==size and redis.call('GETRANGE',KEYS[2],offset,-1)==ARGV[2] then return 1 end
 return 0
end
redis.call('HSET',KEYS[1],'code',ARGV[3],'mime',ARGV[4])
redis.call('APPEND',KEYS[2],ARGV[2])
redis.call('EXPIRE',KEYS[2],ARGV[5])
return 1`)

func (b *Broker) append(ctx context.Context, k string, pos, code int, mime string, data []byte) error {
	if code < 200 || code > 599 || code/100 == 3 || pos < 0 || pos > maxStream-len(data) {
		return errors.New("invalid output")
	}
	if strings.HasPrefix(mime, "text/event-stream") {
		mime = "text/event-stream"
	} else {
		mime = "application/json"
	}
	n, e := appendOutput.Run(ctx, b.db, []string{k, k + ":out"}, pos, data, code, mime, int(retention.Seconds())).Int()
	if e != nil {
		return e
	}
	if n != 1 {
		return errors.New("invalid output offset or state")
	}
	return nil
}

type completionWriter struct {
	ctx       context.Context
	b         *Broker
	k         string
	h         http.Header
	pos, code int
	err       error
}

func (w *completionWriter) Header() http.Header { return w.h }
func (w *completionWriter) WriteHeader(code int) {
	if w.code != 0 {
		return
	}
	w.code = code
	w.err = w.b.append(w.ctx, w.k, 0, code, w.h.Get("Content-Type"), []byte{})
}
func (w *completionWriter) Flush() { w.WriteHeader(200) }
func (w *completionWriter) Write(data []byte) (int, error) {
	w.WriteHeader(200)
	if w.err == nil {
		w.err = w.b.append(w.ctx, w.k, w.pos, w.code, w.h.Get("Content-Type"), data)
	}
	if w.err != nil {
		return 0, w.err
	}
	w.pos += len(data)
	return len(data), nil
}

func (b *Broker) output(w http.ResponseWriter, r *http.Request, k string) {
	q := r.URL.Query()
	pos, e := strconv.Atoi(q.Get("offset"))
	code, _ := strconv.Atoi(q.Get("code"))
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	mime := "application/json"
	if q.Get("format") == "sse" {
		mime = "text/event-stream"
	}
	if e != nil || err != nil || b.append(r.Context(), k, pos, code, mime, data) != nil {
		http.Error(w, "invalid or conflicting output", 409)
		return
	}
	respond(w, true)
}

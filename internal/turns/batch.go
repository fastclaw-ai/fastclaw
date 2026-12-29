package turns

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
)

// One recipient per burst across Worker isolates. Redis server time avoids
// clock skew between replicas. Keep approvals and account commands out of it.
var collect = redis.NewScript(`
local t=redis.call('TIME')
local now=t[1]*1000+math.floor(t[2]/1000)
local first=redis.call('HGET',KEYS[1],'first') or now
if tonumber(first)+6000<=now then return -1 end
local n=redis.call('HINCRBY',KEYS[1],'bytes',string.len(ARGV[1]))
if n>8388608 then return -1 end
redis.call('HSET',KEYS[1],'first',first,'due',math.min(tonumber(first)+6000,now+2500))
redis.call('RPUSH',KEYS[2],ARGV[1])
redis.call('EXPIRE',KEYS[1],30)
redis.call('EXPIRE',KEYS[2],30)
return 1`)
var take = redis.NewScript(`
local t=redis.call('TIME')
local now=t[1]*1000+math.floor(t[2]/1000)
local due=redis.call('HGET',KEYS[1],'due')
if not due then return {} end
if tonumber(due)>now then return nil end
local items=redis.call('LRANGE',KEYS[2],0,-1)
redis.call('DEL',KEYS[1],KEYS[2])
return items`)

func (b *Broker) batch(w http.ResponseWriter, r *http.Request, p string) {
	var in struct {
		Key     string
		Message json.RawMessage
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&in) != nil || in.Key == "" || len(in.Message) == 0 {
		http.Error(w, "invalid batch", 400)
		return
	}
	k := p + "batch:" + digest(in.Key)
	keys := []string{k, k + ":items"}
	ctx := r.Context()
	n, err := collect.Run(ctx, b.db, keys, []byte(in.Message)).Int()
	if err != nil {
		unavailable(w)
		return
	}
	if n < 0 {
		respond(w, []json.RawMessage{in.Message})
		return
	}
	end := time.Now().Add(6100 * time.Millisecond)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		items, e := take.Run(ctx, b.db, keys).StringSlice()
		if e == redis.Nil && time.Now().Before(end) {
			continue
		}
		if e == redis.Nil {
			respond(w, []string{})
			return
		}
		if e != nil {
			unavailable(w)
			return
		}
		messages := make([]json.RawMessage, len(items))
		for i, v := range items {
			messages[i] = json.RawMessage(v)
		}
		respond(w, messages)
		return
	}
}

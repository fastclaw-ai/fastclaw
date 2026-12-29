package agl

import (
	"context"
	"encoding/json"
	"time"
)

// Preserve the full wire event (including fields not used by tool mode).
// Keep a bounded tail only for live links with a product reader.
type WireEvent struct {
	SessionID string          `json:"session_id"`
	Seq       uint64          `json:"seq"`
	Time      int64           `json:"ts"`
	Event     json.RawMessage `json:"event"`
}

func (c *conn) remember(msg wireMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.notify == nil {
		return
	}
	c.recent = append(c.recent, WireEvent{msg.SessionID, msg.Seq, time.Now().UnixMilli(), msg.Event})
	c.size += len(msg.Event)
	for len(c.recent) > 4096 || c.size > 8<<20 {
		c.size -= len(c.recent[0].Event)
		c.recent[0] = WireEvent{}
		c.recent = c.recent[1:]
	}
	close(c.notify)
	c.notify = make(chan struct{})
}

func (h *Hub) WatchLink(id string) bool {
	h.mu.Lock()
	c := h.conns[id]
	h.mu.Unlock()
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.notify == nil {
		c.notify = make(chan struct{})
	}
	return true
}

func (h *Hub) ReadEvents(ctx context.Context, id, session string, after int64, wait time.Duration) ([]WireEvent, error) {
	h.mu.Lock()
	c := h.conns[id]
	h.mu.Unlock()
	if c == nil {
		return nil, ErrOffline
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		c.mu.Lock()
		if c.notify == nil {
			c.notify = make(chan struct{})
		}
		changed := c.notify
		out := []WireEvent{}
		for _, ev := range c.recent {
			if ev.SessionID == session && int64(ev.Seq) > after {
				out = append(out, ev)
				if len(out) == 200 {
					break
				}
			}
		}
		c.mu.Unlock()
		if len(out) > 0 || wait <= 0 {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return out, nil
		case <-c.closed:
			return nil, ErrOffline
		case <-changed:
		}
	}
}

func (h *Hub) LinkDetails(id string) (string, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.conns[id]; c != nil {
		return c.home, c.startedAt
	}
	return "", 0
}

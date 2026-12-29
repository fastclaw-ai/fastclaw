package agl

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestProductEventCursor(t *testing.T) {
	c := &conn{closed: make(chan struct{})}
	h := &Hub{conns: map[string]*conn{"m": c}}
	if !h.WatchLink("m") {
		t.Fatal("offline")
	}
	for i, s := range []string{"a", "b", "a"} {
		c.remember(wireMsg{SessionID: s, Seq: uint64(i), Event: json.RawMessage(`{"kind":"text_delta","extra":1}`)})
	}
	ev, err := h.ReadEvents(context.Background(), "m", "a", 0, time.Millisecond)
	if err != nil || len(ev) != 1 || ev[0].Seq != 2 || string(ev[0].Event) != `{"kind":"text_delta","extra":1}` {
		t.Fatal(ev, err)
	}
	close(c.closed)
	if _, err := h.ReadEvents(context.Background(), "m", "a", 2, time.Second); err != ErrOffline {
		t.Fatal("disconnect not reported")
	}
}

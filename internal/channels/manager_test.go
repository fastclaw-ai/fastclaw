package channels

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/fastclaw-ai/fastclaw/internal/bus"
)

type stubChannel struct {
	name      string
	accountID string
	started   chan struct{}
	stopped   chan struct{}
}

func (s *stubChannel) Name() string                          { return s.name }
func (s *stubChannel) AccountID() string                     { return s.accountID }
func (s *stubChannel) BotUsername() string                   { return s.accountID }
func (s *stubChannel) Send(string, string) error             { return nil }
func (s *stubChannel) SendMessage(bus.OutboundMessage) error { return nil }
func (s *stubChannel) SendTyping(string) error               { return nil }
func (s *stubChannel) Start(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	close(s.stopped)
	return nil
}

type trackingLeaser struct {
	released chan string
}

func (l *trackingLeaser) Acquire(context.Context, string, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (l *trackingLeaser) Renew(context.Context, string, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (l *trackingLeaser) Release(_ context.Context, channel, accountID, _ string) error {
	l.released <- channelKey(channel, accountID)
	return nil
}

func TestManagerUnregisterCancelsRunningChannelAndReleasesLease(t *testing.T) {
	mb := bus.New()
	leaser := &trackingLeaser{released: make(chan string, 4)}
	mgr := NewManagerWithLeaser(mb, leaser, "holder-1")

	bootCh := &stubChannel{
		name:      "discord",
		accountID: "boot-acc",
		started:   make(chan struct{}),
		stopped:   make(chan struct{}),
	}
	mgr.RegisterSingleton(bootCh)

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	go mgr.Start(rootCtx)

	select {
	case <-bootCh.started:
	case <-time.After(2 * time.Second):
		t.Fatal("boot channel did not start")
	}

	hotCh := &stubChannel{
		name:      "discord",
		accountID: "hot-acc",
		started:   make(chan struct{}),
		stopped:   make(chan struct{}),
	}
	mgr.RegisterSingletonAndStart(hotCh)

	select {
	case <-hotCh.started:
	case <-time.After(2 * time.Second):
		t.Fatal("hot channel did not start")
	}

	// Unregistering hotCh must cancel its goroutine and release its lease
	// while leaving bootCh running.
	mgr.Unregister("discord", "hot-acc")

	select {
	case <-hotCh.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("hot channel was not cancelled on Unregister")
	}

	select {
	case rel := <-leaser.released:
		if rel != "discord:hot-acc" {
			t.Fatalf("unexpected released key %q", rel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lease was not released on Unregister")
	}

	select {
	case <-bootCh.stopped:
		t.Fatal("boot channel should still be running")
	default:
	}

	// Unregistering bootCh must cancel it too.
	mgr.Unregister("discord", "boot-acc")
	select {
	case <-bootCh.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("boot channel was not cancelled on Unregister")
	}
}

func TestTelegramStartAbortsInFlightGetUpdatesOnCancelAndReleasesToken(t *testing.T) {
	pollStarted := make(chan struct{}, 1)
	pollAborted := make(chan struct{}, 1)
	var getUpdatesCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"Test","username":"test_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"),
			strings.HasSuffix(r.URL.Path, "/deleteWebhook"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			// First call is claimBot (timeout=0); second is the 60s long-poll.
			if getUpdatesCount.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case pollStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case pollAborted <- struct{}{}:
			default:
			}
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		}
	}))
	defer srv.Close()

	const tok = "123456:TEST_TOKEN"
	endpoint := srv.URL + "/bot%s/%s"
	bot, err := tgbotapi.NewBotAPIWithClient(tok, endpoint, srv.Client())
	if err != nil {
		t.Fatalf("NewBotAPIWithClient: %v", err)
	}
	tg := &Telegram{
		bot:         bot,
		bus:         bus.New(),
		accountID:   "test_bot",
		botUsername: "test_bot",
		apiEndpoint: endpoint,
		pollClient:  srv.Client(),
	}

	leaser := &trackingLeaser{released: make(chan string, 2)}
	mgr := NewManagerWithLeaser(tg.bus, leaser, "holder-tg")
	if !mgr.ClaimTelegramToken(tok) {
		t.Fatal("initial ClaimTelegramToken should succeed")
	}
	if mgr.ClaimTelegramToken(tok) {
		t.Fatal("duplicate ClaimTelegramToken should be rejected while active")
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	go mgr.Start(rootCtx)
	// Wait briefly until Start captures rootCtx.
	for i := 0; i < 50; i++ {
		mgr.mu.Lock()
		ready := mgr.rootCtx != nil
		mgr.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mgr.RegisterSingletonAndStart(tg)

	select {
	case <-pollStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("telegram long-poll getUpdates did not start")
	}

	// Unregister must abort the in-flight getUpdates HTTP request immediately
	// and release the claimed token.
	mgr.Unregister("telegram", "test_bot")

	select {
	case <-pollAborted:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight getUpdates HTTP request was not aborted on Unregister")
	}

	select {
	case rel := <-leaser.released:
		if rel != "telegram:test_bot" {
			t.Fatalf("unexpected released key %q", rel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("telegram lease was not released after Unregister")
	}

	if !mgr.ClaimTelegramToken(tok) {
		t.Fatal("ClaimTelegramToken should succeed again after Unregister")
	}
}

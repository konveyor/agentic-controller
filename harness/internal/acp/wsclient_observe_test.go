package acp

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// The recorder accounts for every notification by sequence number: its
// baseline must be the sequence before it subscribed, and Seq must count
// every notification the connection read, delivered or not.
func TestSubscribeRawNotificationsFromBaselineAndSeq(t *testing.T) {
	s := newDemuxServer(t)
	c := s.dial(t)

	early, cancelEarly := c.SubscribeRawNotifications(8)
	defer cancelEarly()
	s.push(`{"jsonrpc":"2.0","method":"session/update","params":{"n":1}}`)
	s.push(`{"jsonrpc":"2.0","method":"session/update","params":{"n":2}}`)
	<-early
	<-early

	ch, base, cancel := c.SubscribeRawNotificationsFrom(8)
	defer cancel()
	if base != 2 {
		t.Fatalf("baseline = %d; want 2", base)
	}
	s.push(`{"jsonrpc":"2.0","method":"session/update","params":{"n":3}}`)
	select {
	case n := <-ch:
		if n.Seq != base+1 {
			t.Fatalf("first seq after baseline = %d; want %d", n.Seq, base+1)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	if c.Seq() != 3 {
		t.Fatalf("Seq() = %d; want 3", c.Seq())
	}
}

// The observer sees the run's human-and-harness turns — prompts and
// cancellation going out, asks coming in and their answers — and not the
// handshake.
func TestFrameObserverSeesPromptsAsksAndOutcomes(t *testing.T) {
	s := newDemuxServer(t)
	c := s.dial(t)

	var mu sync.Mutex
	var seen []string
	c.SetFrameObserver(func(frame []byte) {
		mu.Lock()
		seen = append(seen, string(frame))
		mu.Unlock()
	})
	answered := make(chan struct{})
	c.SetAgentRequestHandler(func(r *RPCResponse) {
		_ = c.SendResponse(r.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
		close(answered)
	})

	_ = c.Send(newRequest("initialize", map[string]any{}))
	_ = c.Send(newRequest("session/prompt", map[string]any{"sessionId": "s"}))
	_ = c.Notify("session/cancel", map[string]any{"sessionId": "s"})
	s.push(`{"jsonrpc":"2.0","id":"perm-1","method":"session/request_permission","params":{"toolCall":{"title":"rm"}}}`)
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("ask not dispatched")
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(seen, "\n")
	for _, want := range []string{`"session/prompt"`, `"session/cancel"`, `"session/request_permission"`, `"id":"perm-1","result"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("observer missed %s; saw:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, `"initialize"`) {
		t.Errorf("observer recorded the handshake:\n%s", joined)
	}
}

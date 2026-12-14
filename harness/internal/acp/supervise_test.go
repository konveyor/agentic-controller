package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type wireMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// fakeRuntime serves one websocket connection with script, which reads and
// writes frames in order.
func fakeRuntime(t *testing.T, script func(read func() wireMsg, write func(string))) *WSClient {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		read := func() wireMsg {
			_, data, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read: %v", err)
				return wireMsg{}
			}
			var m wireMsg
			if err := json.Unmarshal(data, &m); err != nil {
				t.Errorf("parse %s: %v", data, err)
			}
			return m
		}
		write := func(frame string) {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				t.Errorf("write: %v", err)
			}
		}
		script(read, write)
		// Hold the connection until the client is done with it.
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	ws, err := NewWSClient(u.Hostname(), port, "test-secret")
	if err != nil {
		t.Fatalf("NewWSClient: %v", err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

// A supervisor reacting to tool calls mid-turn: it sees each call's title
// and input, steers with the run id the runtime announced, and stops the
// turn; the stop is recorded as the harness's own.
func TestSupervisorHooksDuringPrompt(t *testing.T) {
	var steerParams struct {
		SessionID     string         `json:"sessionId"`
		ExpectedRunID string         `json:"expectedRunId"`
		Prompt        []ContentBlock `json:"prompt"`
	}
	var cancelSeen bool
	ws := fakeRuntime(t, func(read func() wireMsg, write func(string)) {
		prompt := read()
		write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{` +
			`"sessionUpdate":"session_info_update","_meta":{"goose":{"runId":"run-1","activeRunId":"run-1"}}}}}`)
		write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{` +
			`"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read ` + "`a.json`" + `","status":"pending",` +
			`"rawInput":{"file_path":"/workspace/repo/a.json"}}}}`)
		steer := read()
		if steer.Method != steerMethod {
			t.Errorf("got %s, want a steer", steer.Method)
		}
		_ = json.Unmarshal(steer.Params, &steerParams)
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"runId":"run-1","messageId":"m1"}}`, steer.ID))
		write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{` +
			`"sessionUpdate":"tool_call","toolCallId":"t2","title":"javap -v X.class","status":"pending",` +
			`"rawInput":{"command":"javap -v X.class"}}}}`)
		cancel := read()
		cancelSeen = cancel.Method == "session/cancel"
		write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}`, prompt.ID))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := NewSessionClient(ws)
	client.sessionID.Store("s1")

	var mu sync.Mutex
	var calls []ToolCall
	steered := make(chan error, 1)
	client.SetToolCallHandler(func(tc ToolCall) {
		mu.Lock()
		calls = append(calls, tc)
		n := len(calls)
		mu.Unlock()
		switch n {
		case 1:
			go func() { steered <- client.Steer(ctx, "read it once") }()
		case 2:
			client.StopTurn("dead-end: jar inspection")
		}
	})

	result, err := client.SendPrompt(ctx, "s1", []ContentBlock{{Type: "text", Text: "go"}}, 0)
	if err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if err := <-steered; err != nil {
		t.Errorf("Steer: %v", err)
	}
	if result.StopReason != "cancelled" || result.TurnsUsed != 2 {
		t.Errorf("result = %q after %d turns, want cancelled after 2", result.StopReason, result.TurnsUsed)
	}
	if len(calls) != 2 || calls[0].Title != "Read `a.json`" || string(calls[1].RawInput) != `{"command":"javap -v X.class"}` {
		t.Errorf("tool calls = %+v", calls)
	}
	if steerParams.SessionID != "s1" || steerParams.ExpectedRunID != "run-1" ||
		len(steerParams.Prompt) != 1 || steerParams.Prompt[0].Text != "read it once" {
		t.Errorf("steer params = %+v", steerParams)
	}
	if !cancelSeen {
		t.Error("StopTurn did not send session/cancel")
	}
	if got := client.StoppedBy(); got != "dead-end: jar inspection" {
		t.Errorf("StoppedBy() = %q", got)
	}
}

// A steer sent before the run id was seen is retried with the id the
// runtime names in its mismatch error (the Lightspeed runtime's
// `-32602 active run does not match`, data.actualRunId).
func TestSteerRetriesWithActualRunID(t *testing.T) {
	var ids []string
	ws := fakeRuntime(t, func(read func() wireMsg, write func(string)) {
		for i := range 2 {
			m := read()
			var p struct {
				ExpectedRunID string `json:"expectedRunId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			ids = append(ids, p.ExpectedRunID)
			if i == 0 {
				write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"active run does not match",`+
					`"data":{"actualRunId":"run-9"}}}`, m.ID))
			} else {
				write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"runId":"run-9","messageId":"m1"}}`, m.ID))
			}
		}
	})
	client := NewSessionClient(ws)
	client.sessionID.Store("s1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Steer(ctx, "x"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if len(ids) != 2 || ids[0] != "" || ids[1] != "run-9" {
		t.Errorf("expectedRunId per attempt = %q, want [\"\" \"run-9\"]", ids)
	}
	if got, _ := client.runID.Load().(string); got != "run-9" {
		t.Errorf("runID = %q, want run-9 kept for the next steer", got)
	}
}

// Only the first stop reason is kept, and only one cancel is sent.
func TestStopTurnOnce(t *testing.T) {
	cancels := make(chan string, 2)
	ws := fakeRuntime(t, func(read func() wireMsg, write func(string)) {
		m := read()
		cancels <- m.Method
	})
	client := NewSessionClient(ws)
	client.sessionID.Store("s1")
	client.StopTurn("first")
	client.StopTurn("second")
	if got := client.StoppedBy(); got != "first" {
		t.Errorf("StoppedBy() = %q, want first", got)
	}
	select {
	case m := <-cancels:
		if m != "session/cancel" {
			t.Errorf("sent %s, want session/cancel", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no session/cancel sent")
	}
}

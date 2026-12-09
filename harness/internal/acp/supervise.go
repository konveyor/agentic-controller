package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/konveyor/migration-harness/internal/logging"
)

// steerMethod injects guidance into the session's active turn (goose's
// extension, also implemented by the Lightspeed runtime). The tee relays
// viewers' steers with the same method; Steer below is the harness's own.
const steerMethod = "_goose/unstable/session/steer"

// ToolCall is what a tool_call notification says about a call: the title
// the runtime gave it and the input the agent passed.
type ToolCall struct {
	Title    string
	RawInput json.RawMessage
}

// SetToolCallHandler registers a callback invoked from SendPrompt for each
// tool_call notification, after the turn handler. Like the turn handler it
// runs on SendPrompt's goroutine between notifications, so it must return
// promptly: anything that waits on the runtime (Steer) belongs on its own
// goroutine. nil clears it.
func (c *SessionClient) SetToolCallHandler(fn func(ToolCall)) {
	c.turnMu.Lock()
	c.toolHandler = fn
	c.turnMu.Unlock()
}

func (c *SessionClient) toolCalled(tc ToolCall) {
	c.turnMu.Lock()
	fn := c.toolHandler
	c.turnMu.Unlock()
	if fn != nil {
		fn(tc)
	}
}

// parseToolCall reads a session/update tool_call notification.
func parseToolCall(msg *RPCResponse) (ToolCall, bool) {
	if !isToolCall(msg) {
		return ToolCall{}, false
	}
	var params struct {
		Update struct {
			Title    string          `json:"title"`
			RawInput json.RawMessage `json:"rawInput"`
		} `json:"update"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return ToolCall{}, false
	}
	return ToolCall{Title: params.Update.Title, RawInput: params.Update.RawInput}, true
}

// noteRunID records the active run id the runtime announces in a
// session_info_update (`_meta.goose.runId`) when a prompt starts. Steer
// must name it as expectedRunId.
func (c *SessionClient) noteRunID(msg *RPCResponse) {
	if msg.Method != "session/update" {
		return
	}
	var params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Meta          struct {
				Goose struct {
					RunID *string `json:"runId"`
				} `json:"goose"`
			} `json:"_meta"`
		} `json:"update"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil ||
		params.Update.SessionUpdate != "session_info_update" || params.Update.Meta.Goose.RunID == nil {
		return
	}
	c.runID.Store(*params.Update.Meta.Goose.RunID)
}

// Steer injects text into the run session's active turn, as a viewer's
// steer would. It waits for the runtime's answer, so call it off
// SendPrompt's goroutine. If the run id was not seen, the runtime's
// mismatch error names the active one (`data.actualRunId`) and the steer
// is retried once with it.
func (c *SessionClient) Steer(ctx context.Context, text string) error {
	sid, _ := c.sessionID.Load().(string)
	if sid == "" {
		return errors.New("steer: no session")
	}
	call := func(runID string) (*RPCError, error) {
		params := map[string]any{
			"sessionId": sid,
			"prompt":    []ContentBlock{{Type: "text", Text: text}},
		}
		if runID != "" {
			params["expectedRunId"] = runID
		}
		_, rpcErr, err := c.ws.CallRPC(ctx, steerMethod, params)
		return rpcErr, err
	}
	runID, _ := c.runID.Load().(string)
	rpcErr, err := call(runID)
	if err != nil {
		return fmt.Errorf("steer: %w", err)
	}
	if rpcErr != nil {
		var data struct {
			ActualRunID string `json:"actualRunId"`
		}
		if json.Unmarshal(rpcErr.Data, &data) == nil && data.ActualRunID != "" && data.ActualRunID != runID {
			c.runID.Store(data.ActualRunID)
			if rpcErr, err = call(data.ActualRunID); err != nil {
				return fmt.Errorf("steer: %w", err)
			}
		}
	}
	if rpcErr != nil {
		return fmt.Errorf("steer: %d %s", rpcErr.Code, rpcErr.Message)
	}
	return nil
}

// StopTurn cancels the active run turn on the harness's own decision and
// records why, so the caller can tell this stop from a viewer's cancel
// once SendPrompt returns (both end the turn with stopReason cancelled).
// Only the first reason is kept.
func (c *SessionClient) StopTurn(reason string) {
	c.stopMu.Lock()
	first := c.stopReason == ""
	if first {
		c.stopReason = reason
	}
	c.stopMu.Unlock()
	if !first {
		return
	}
	sid, _ := c.sessionID.Load().(string)
	if sid == "" {
		return
	}
	if err := c.ws.Notify("session/cancel", map[string]any{"sessionId": sid}); err != nil {
		logging.Warn("stop turn (%s): %v", reason, err)
	}
}

// StoppedBy reports the reason given to StopTurn, or "" if the harness
// did not stop the turn.
func (c *SessionClient) StoppedBy() string {
	c.stopMu.Lock()
	defer c.stopMu.Unlock()
	return c.stopReason
}

// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type agentTool struct {
	name, description string
	schema            map[string]any
	call              func(d *Daemon, ctx context.Context, sessionID string, args json.RawMessage) map[string]any
}

var agentTools = []agentTool{
	{"session_send", sessionSendDescription, sessionSendSchema, (*Daemon).callSessionSend},
	{"inbox_rerun", inboxRerunDescription, inboxRerunSchema, (*Daemon).callInboxRerun},
}

const sessionSendDescription = `Send a message to another of your conversations. A new one is created when the name is new.
It does not see this conversation, so put everything it needs in text.
To get an answer back, include the value of $PADDOCK_SESSION_ID and ask it to send with this tool.
Returns the conversation's id. Follow it in ~/.paddock/status/sessions/<id>.json.`

var sessionSendSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"name": map[string]any{"type": "string", "description": "The conversation's name, or its id, which begins with ses_"},
		"text": map[string]any{"type": "string", "description": "The message"},
	},
	"required":             []string{"name", "text"},
	"additionalProperties": false,
}

const inboxRerunDescription = `Run the failed events of the inbox entry name again. With event, only that one, also when it is done.
After you fix a function you do not need this: its failed events run again when the commit is live.
Use it when the code was right and the other side was down.`

var inboxRerunSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"name":  map[string]any{"type": "string", "description": "The inbox entry's name"},
		"event": map[string]any{"type": "integer", "minimum": 1, "description": "The number of one event, such as 3 for 000003.json"},
	},
	"required":             []string{"name"},
	"additionalProperties": false,
}

func (d *Daemon) callSessionSend(ctx context.Context, sessionID string, raw json.RawMessage) map[string]any {
	var args struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := toolArguments(raw, &args); err != nil || args.Name == "" || args.Text == "" {
		return toolRefusal("session_send takes name, the name or the id of a conversation, and text, the message")
	}
	turn, err := d.openTurn(sessionID)
	if err != nil {
		return toolRefusal(err.Error())
	}
	req := &linkv1.SendToSessionRequest{EventId: ids.New("evt"), SessionId: sessionID, TurnId: turn, Target: args.Name, Text: args.Text}
	var res *linkv1.SendToSessionResponse
	why := d.ask(ctx, "session_send", func(ctx context.Context) (err error) {
		res, err = d.cfg.Gateway.SendToSession(ctx, req)
		return err
	})
	if why := cmp.Or(why, res.GetError()); why != "" {
		return toolRefusal(why)
	}
	return toolText(res.GetSessionId())
}

func (d *Daemon) callInboxRerun(ctx context.Context, sessionID string, raw json.RawMessage) map[string]any {
	var args struct {
		Name  string `json:"name"`
		Event *int64 `json:"event"`
	}
	if err := toolArguments(raw, &args); err != nil || args.Name == "" || args.Event != nil && *args.Event < 1 {
		return toolRefusal("inbox_rerun takes name, the name of an inbox entry, and, to run only one of its events, event, the event's number, such as 3")
	}
	req := &linkv1.RerunInboxRequest{RequestId: ids.New("req"), SessionId: sessionID, Name: args.Name}
	if args.Event != nil {
		req.Number = *args.Event
	}
	var res *linkv1.RerunInboxResponse
	why := d.ask(ctx, "inbox_rerun", func(ctx context.Context) (err error) {
		res, err = d.cfg.Gateway.RerunInbox(ctx, req)
		return err
	})
	if why := cmp.Or(why, res.GetError()); why != "" {
		return toolRefusal(why)
	}
	return toolText(strings.Join(d.cfg.Functions.Outcomes(ctx, res.GetReruns()), "\n"))
}

func (d *Daemon) ask(ctx context.Context, tool string, call func(context.Context) error) string {
	ctx, cancel := clock.WithTimeout(ctx, d.cfg.Clock, SendWait)
	defer cancel()
	err := link.Call(ctx, d.cfg.Clock, call)
	if err == nil {
		return ""
	}
	d.log.Warn("daemon: a tool's call to the gateway failed", "tool", tool, "err", err)
	if ctx.Err() == nil {
		return "Paddock refused the call: " + err.Error()
	}
	return "Paddock did not answer in time, and may have done it all the same. Look in ~/.paddock/status/ before you try again"
}

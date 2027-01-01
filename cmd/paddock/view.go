// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"go.paddockai.dev/paddock"
)

func clip(s string, width int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > width {
		return string(r[:width-3]) + "..."
	}
	return s
}

func oneLine(s string) string { return clip(s, 120) }

func metadataCell(md map[string]any) string {
	if len(md) == 0 {
		return "-"
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(md); err != nil {
		return "-"
	}
	return clip(b.String(), 48)
}

func (a *app) eventLine(e paddock.Event) string {
	seq := "-"
	if e.Seq > 0 {
		seq = fmt.Sprint(e.Seq)
	}
	return strings.TrimSpace(fmt.Sprintf("%s  %s  %s  %s  %s", seq, a.time(e.OccurredAt), e.Type, orDash(e.SessionID), eventText(e)))
}

func eventText(e paddock.Event) string {
	d, err := e.Decode()
	if err != nil {
		return ""
	}
	var msg paddock.Message
	cut := ""
	switch v := d.(type) {
	case *paddock.MessageCreatedData:
		if msg = v.Message; v.State != paddock.MessageCreatedDataStateComplete {
			cut = "  [" + string(v.State) + "]"
		}
	case *paddock.MessageQueuedData:
		msg = v.Message
	case *paddock.SessionTurnEndedData:
		return string(v.Outcome)
	case *paddock.SessionQuestionAnsweredData:
		return string(v.By)
	case *paddock.SessionErrorRaisedData:
		return v.Message
	default:
		return ""
	}
	switch msg.Kind {
	case paddock.MessageKindUserText, paddock.MessageKindAssistantText, paddock.MessageKindAssistantReason:
		return string(msg.Kind) + ": " + oneLine(msg.Text) + cut
	case paddock.MessageKindAssistantToolCall:
		return string(msg.Kind) + ": " + msg.Tool
	}
	return string(msg.Kind)
}

func inputLine(it paddock.Item) string {
	switch it.Message.Kind {
	case paddock.MessageKindUserText, paddock.MessageKindSystem:
		return oneLine(it.Message.Text)
	}
	return string(it.Message.Kind)
}

func itemLine(it paddock.Item) string {
	switch m := it.Message; {
	case m == nil:
		return eventItemLine(it)
	case it.Actor != nil:
		line := fmt.Sprintf("> %s  [%s]", inputLine(it), it.State)
		for _, a := range m.Attachments {
			line += "  +" + a.Name
		}
		return line
	case m.Kind == paddock.MessageKindAssistantText:
		return fmt.Sprintf("%s  [%s]", oneLine(m.Text), it.State)
	case m.Kind == paddock.MessageKindAssistantReason:
		return fmt.Sprintf("(reasoning) %s  [%s]", oneLine(m.Text), it.State)
	case m.Kind == paddock.MessageKindAssistantToolCall:
		return fmt.Sprintf("tool %s  [%s]", m.Tool, it.State)
	case m.Kind == paddock.MessageKindAssistantPlan:
		return fmt.Sprintf("plan of %d entries", len(m.Items))
	default:
		return string(m.Kind)
	}
}

func eventItemLine(it paddock.Item) string {
	data, _ := it.DecodeData()
	switch d := data.(type) {
	case *paddock.SessionQuestionAskedData:
		return fmt.Sprintf("question %s  [%s]", it.ID, it.State)
	case *paddock.SessionErrorRaisedData:
		return fmt.Sprintf("error %s: %s", d.Type, oneLine(d.Message))
	case *paddock.SessionContextCompactedData:
		return fmt.Sprintf("compaction (%s)", d.Trigger)
	case *paddock.SessionTaskStartedData:
		return "task " + d.TaskID
	case *paddock.SessionThreadStartedData:
		return "thread " + orDash(it.SpawnedThreadID)
	case *paddock.SessionHarnessEmittedData:
		return "harness " + d.RawType
	}
	return string(it.Type)
}

func turnLine(t paddock.Turn) string {
	line := fmt.Sprintf("turn %d %s  [%s]", t.Index, t.ID, t.State)
	if t.Reason != nil {
		line += " " + *t.Reason
	}
	if t.Origin != nil {
		line += " " + string(*t.Origin)
	}
	if t.ThreadID != "main" {
		line += " thread " + t.ThreadID
	}
	return line
}

func (a *app) printTimeline(turns []paddock.Turn, items []paddock.Item) {
	i := 0
	for _, t := range turns {
		for ; i < len(items) && items[i].Position < t.Position; i++ {
			fmt.Fprintln(a.stdout, itemLine(items[i]))
		}
		fmt.Fprintln(a.stdout, turnLine(t))
		for _, it := range t.Items {
			fmt.Fprintf(a.stdout, "  %s\n", itemLine(it))
		}
	}
	for ; i < len(items); i++ {
		fmt.Fprintln(a.stdout, itemLine(items[i]))
	}
}

func showSnapshot(c *call, s *paddock.SessionSnapshot) {
	c.fields(append(sessionFields(c, &paddock.Session{ID: s.ID, AgentID: s.AgentID, ExternalID: s.ExternalID, Harness: s.Harness, Cwd: s.Cwd,
		Deleted: s.Deleted, Config: s.Config, Metadata: s.Metadata, CreatedAt: s.CreatedAt}),
		[2]string{"state", stateOf(s.Summary)}, [2]string{"queued", fmt.Sprint(s.Summary.Queued)},
		[2]string{"questions", fmt.Sprint(len(s.Summary.PendingQuestions))}, [2]string{"last activity", c.time(s.Summary.LastActivityAt)}))
	if len(s.Queue) > 0 {
		fmt.Fprintln(c.stdout, "\nqueue:")
		for _, in := range s.Queue {
			fmt.Fprintf(c.stdout, "  %s %s\n", in.ID, inputLine(in))
		}
	}
	if len(s.Turns) > 0 || len(s.Items) > 0 {
		fmt.Fprintln(c.stdout)
		c.printTimeline(s.Turns, s.Items)
	}
	if s.NextCursor != nil {
		fmt.Fprintf(c.stdout, "\nnext cursor: %s\n", *s.NextCursor)
	}
	fmt.Fprintf(c.stdout, "cursor: %s\n", s.Cursor)
}

func stateOf(s paddock.SessionSummary) string {
	if s.Running {
		return "running"
	}
	return "idle"
}

func (a *app) lifecycleLine(kind paddock.UpdateKind, connection *paddock.Connection, end paddock.EndReason) string {
	switch {
	case connection != nil && connection.Err != nil:
		fmt.Fprintf(a.stderr, "[%s: %s]\n", connection.State, strings.TrimPrefix(connection.Err.Error(), "paddock: "))
	case connection != nil:
		fmt.Fprintf(a.stderr, "[%s]\n", connection.State)
	case kind == paddock.UpdateEnd:
		fmt.Fprintf(a.stderr, "[the watch ended: %s]\n", end)
	default:
		return string(kind)
	}
	return ""
}

func watchSession(c *call, since paddock.Cursor) error {
	return follow(c, c.Session(c.args[0]).Watch(c.ctx, paddock.WatchOptions{Since: since}), func(u paddock.ViewUpdate) string {
		switch {
		case u.Snapshot != nil:
			c.printTimeline(u.Snapshot.Session.Turns, u.Snapshot.Session.Items)
			return "cursor " + string(u.Snapshot.Cursor)
		case u.Synced != nil:
			return "synced " + string(u.Synced.Cursor)
		case u.Thread != nil:
			return fmt.Sprintf("thread %s %s  [%s]", u.Thread.Thread.ID, u.Thread.Thread.Kind, u.Thread.Thread.State)
		case u.Turn != nil:
			return fmt.Sprintf("turn %d %s  [%s]", u.Turn.Turn.Index, u.Turn.Turn.ID, u.Turn.Turn.State)
		case u.Item != nil:
			return "  " + itemLine(u.Item.Item)
		case u.Task != nil:
			return fmt.Sprintf("task %s  [%s]", u.Task.Task.ID, u.Task.Task.State)
		case u.Marker != nil:
			return "marker " + string(u.Marker.Marker.Type)
		case u.Session != nil:
			return fmt.Sprintf("session %s updated", u.Session.Session.ID)
		}
		return c.lifecycleLine(u.Kind, u.Connection, u.EndReason)
	})
}

func watchAgent(c *call) error {
	return follow(c, c.Agent(c.args[0]).Watch(c.ctx, paddock.AgentWatchOptions{Since: paddock.Cursor(c.value("since"))}), func(u paddock.AgentUpdate) string {
		agentLine := func(a paddock.Agent, at paddock.Cursor) string {
			return fmt.Sprintf("agent %s  sandbox %s  cursor %s", a.ID, a.Sandbox.State, at)
		}
		switch {
		case u.Snapshot != nil:
			return agentLine(u.Snapshot.Agent, u.Snapshot.Cursor)
		case u.Agent != nil:
			return agentLine(u.Agent.Agent, u.Agent.Cursor)
		case u.Marker != nil:
			return fmt.Sprintf("marker %s  cursor %s", u.Marker.Marker.Type, u.Marker.Cursor)
		case u.Synced != nil:
			return "synced " + string(u.Synced.Cursor)
		}
		return c.lifecycleLine(u.Kind, u.Connection, u.EndReason)
	})
}

func watchSessions(c *call, agent string, since paddock.Cursor) error {
	options := paddock.AgentSessionWatchOptions{Since: since, Limit: paddock.Ptr(0)}
	return follow(c, c.Agent(agent).Sessions.Watch(c.ctx, options), func(u paddock.SessionsUpdate) string {
		switch {
		case u.Session != nil:
			s := u.Session.Session
			return fmt.Sprintf("session %s  agent %s  %s  cursor %s", s.ID, s.AgentID, stateOf(s.Summary), u.Session.Cursor)
		case u.SessionDeleted != nil:
			return fmt.Sprintf("session %s  agent %s  deleted  cursor %s", u.SessionDeleted.SessionID, u.SessionDeleted.AgentID, u.SessionDeleted.Cursor)
		case u.Synced != nil:
			return "synced " + string(u.Synced.Cursor)
		}
		return c.lifecycleLine(u.Kind, u.Connection, u.EndReason)
	})
}

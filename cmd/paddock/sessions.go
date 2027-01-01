// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.paddockai.dev/paddock"
)

var sessionCommands = []command{
	cmd("sessions create AGENT [--harness H] [--cwd DIR] [--system-prompt TEXT] [--config FILE] [--external-id ID] [--metadata K=V]... "+
		"[--message TEXT|-] [--message-id ID] [--attach FILE[=TYPE]]... [--json]",
		"An external id a live session of the agent has returns that session, and its other flags are ignored. --message queues\n"+
			"the first message, once even when the create is repeated; - reads it from standard input. --attach sends files\n"+
			"with it, and --message-id names it, so that running the command again sends no second message.", createSession,
		func(c *call, r *paddock.CreateSessionResult) {
			c.fields(sessionFields(c, &r.Session))
			fmt.Fprintf(c.stdout, "created:  %s\n", yesNo(r.Created))
			if r.MessageID != nil {
				fmt.Fprintf(c.stdout, "queued:   %s\n", *r.MessageID)
			}
		}),
	cmd("sessions list [--agent AGENT]... [--order createdAt|lastActivityAt] [--project PROJECT] [--json]",
		"Lists the project's sessions across its agents, or across the agents --agent names, in one order.\n"+
			"METADATA is the session's metadata as stored, as JSON.",
		func(c *call) ([]paddock.Session, error) {
			return collect(c.in.Sessions.List(c.ctx, paddock.SessionListOptions{Agents: c.all("agent"), Order: paddock.SessionOrder(c.value("order"))}))
		}, list("No sessions.", "SESSION\tMETADATA\tAGENT\tEXTERNAL ID\tHARNESS\tSTATE\tLAST ACTIVITY\tCREATED", func(c *call, s paddock.Session) []string {
			return []string{s.ID, metadataCell(s.Metadata), s.AgentID, orDash(s.ExternalID), s.Harness, stateOf(s.Summary), c.time(s.Summary.LastActivityAt), c.time(s.CreatedAt)}
		})),
	cmd("sessions get SESSION [--json]", "",
		func(c *call) (*paddock.Session, error) { return c.Session(c.args[0]).Get(c.ctx) }, card(sessionFields)),
	cmd("sessions snapshot SESSION [--turns N] [--json]",
		"Prints the session with its summary, its queue and the main thread's latest turns, 20 unless --turns, the\n"+
			"cursor history continues from and the cursor a watch continues from.",
		func(c *call) (*paddock.SessionSnapshot, error) {
			return c.Session(c.args[0]).View(c.ctx, paddock.ViewOptions{Turns: int(c.number("turns"))})
		}, showSnapshot),
	cmd("sessions metadata set SESSION K=V... [--json]", "V empty removes K.", func(c *call) (*paddock.Session, error) {
		md, err := metadataPairs(c.args[1:], true)
		if err != nil {
			return nil, err
		}
		return c.Session(c.args[0]).Update(c.ctx, paddock.UpdateMetadataRequest{Metadata: md})
	}, card(sessionFields)),
	cmd("sessions history SESSION [--thread ID] [--cursor CURSOR] [--limit N] [--json]",
		"Prints a page of a thread's turns, the main thread's unless --thread, oldest first and each whole: the latest\n"+
			"page, or with --cursor the page a next cursor printed earlier reads.",
		func(c *call) (*paddock.TurnPage, error) {
			return c.Session(c.args[0]).HistoryPage(c.ctx, paddock.HistoryOptions{ThreadID: c.value("thread"),
				ListOptions: paddock.ListOptions{Cursor: paddock.Cursor(c.value("cursor")), Limit: int(c.number("limit"))}})
		}, func(c *call, p *paddock.TurnPage) {
			c.printTimeline(p.Turns, p.Items)
			if p.NextCursor != nil {
				fmt.Fprintf(c.stdout, "next cursor: %s\n", *p.NextCursor)
			}
		}),
	{"sessions watch SESSION | --agent AGENT [--since CURSOR] [--json]",
		"With SESSION, prints the session's view, then each change, until Ctrl-C or the session's deletion. With --agent,\n" +
			"prints each change of that agent's sessions until Ctrl-C or the agent's deletion.\n" +
			"Both reconnect on their own, and say on standard error why an attempt failed. --since continues after a cursor\n" +
			"printed earlier; --json prints each update as one JSON line.", remote,
		func(c *call) error {
			agent, since := c.value("agent"), paddock.Cursor(c.value("since"))
			switch {
			case (len(c.args) == 0) == (agent == ""):
				return usageError("name either SESSION or --agent")
			case agent != "":
				return watchSessions(c, agent, since)
			}
			return watchSession(c, since)
		}},
	cmd("sessions live SESSION [--json]",
		"Prints the last live facts the session's harness reported, with when they were checked, as JSON, from the\n"+
			"session's snapshot, also while the sandbox sleeps. It never wakes the sandbox.",
		func(c *call) (*paddock.SessionLive, error) {
			s, err := c.Session(c.args[0]).View(c.ctx, paddock.ViewOptions{Turns: 1})
			if err != nil {
				return nil, err
			}
			return s.Live, nil
		}, func(c *call, live *paddock.SessionLive) {
			if live == nil {
				fmt.Fprintln(c.stdout, "No live facts: the session's harness has never reported.")
				return
			}
			_ = c.printJSON(live)
		}),
	deletes("sessions delete SESSION [--json]", "", func(c *call) error { return c.Session(c.args[0]).Delete(c.ctx) }),
	cmd("sessions send SESSION TEXT|- [--attach FILE[=TYPE]]... [--message-id ID] [--json]",
		"Queues a message for the session; - reads the text from standard input. It never creates a session.\n"+
			"--attach sends a file with it, at most 10, written to /home/user/workspace/.paddock/attachments/<message id>/\n"+
			"before the message is queued; TYPE is its media type, by default the one of its extension in a fixed\n"+
			"table (see the attachments guide), else application/octet-stream. --message-id names the message, so that\n"+
			"running the command again sends no second message.",
		func(c *call) (*paddock.SendReceipt, error) {
			msg, err := c.message(c.args[1])
			if err != nil {
				return nil, err
			}
			return c.Session(c.args[0]).Send(c.ctx, *msg)
		}, receipt("queued")),
	{"sessions attachment SESSION MESSAGE NAME [--output FILE]",
		"Prints an attachment of one of the session's messages, or writes it to --output. A file changed\n" +
			"since the send is a conflict (attachment_changed).", remote,
		func(c *call) error {
			b, err := c.Session(c.args[0]).ReadAttachment(c.ctx, c.args[1], c.args[2], paddock.ReadOptions{})
			if err != nil {
				return err
			}
			if file := c.value("output"); file != "" {
				return os.WriteFile(file, b.Data, 0o644)
			}
			_, err = c.stdout.Write(b.Data)
			return err
		}},
	cmd("sessions stop SESSION [--thread ID|--task ID] [--cancel-queued=BOOL] [--message-id ID] [--json]",
		"Without --thread or --task, stop ends the running turn and cancels the queued messages.\n"+
			"With one, it stops that child thread or task only; one that is not running makes the stop a no-op.\n"+
			"--cancel-queued=true or =false chooses whether the queued messages are cancelled. --message-id names the\n"+
			"stop, so that running the command again stops once.",
		func(c *call) (*paddock.SendReceipt, error) {
			req := paddock.StopRequest{MessageID: optional(c.value("message-id"))}
			if c.has("cancel-queued") {
				req.CancelQueued = paddock.Ptr(c.on("cancel-queued"))
			}
			target := paddock.StopTarget{ThreadID: c.given("thread"), TaskID: c.given("task")}
			switch {
			case target.ThreadID != nil && target.TaskID != nil:
				return nil, usageError("name one of --thread and --task")
			case target != paddock.StopTarget{}:
				if c.value("thread")+c.value("task") == "" {
					return nil, usageError("--thread and --task take a non-empty id")
				}
				req.Target = &target
			}
			return c.Session(c.args[0]).Stop(c.ctx, req)
		}, receipt("queued")),
	cmd("sessions compact SESSION [--message-id ID] [--json]", "--message-id names the compact, so that running the command again compacts once.",
		func(c *call) (*paddock.SendReceipt, error) {
			return c.Session(c.args[0]).Compact(c.ctx, paddock.ControlRequest{MessageID: optional(c.value("message-id"))})
		}, receipt("queued")),
}

func createSession(c *call) (*paddock.CreateSessionResult, error) {
	req := paddock.CreateSessionRequest{Harness: optional(c.value("harness")), Cwd: optional(c.value("cwd")),
		SystemPrompt: optional(c.value("system-prompt")), ExternalID: optional(c.value("external-id"))}
	if file := c.value("config"); file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if err := decodeInput(b, &req.Config); err != nil {
			return nil, fmt.Errorf("%s is not a JSON LayerConfigInput: %w", file, err)
		}
	}
	var err error
	if req.Metadata, err = metadataPairs(c.all("metadata"), false); err != nil {
		return nil, err
	}
	if c.has("message") {
		if req.Message, err = c.message(c.value("message")); err != nil {
			return nil, err
		}
	} else if c.has("attach") || c.value("message-id") != "" {
		return nil, usageError("--attach and --message-id go with --message")
	}
	return c.Agent(c.args[0]).Sessions.Create(c.ctx, req)
}

func sessionFields(c *call, s *paddock.Session) [][2]string {
	md, _ := json.Marshal(s.Metadata)
	return [][2]string{{"id", s.ID}, {"agent", s.AgentID}, {"external id", orDash(s.ExternalID)}, {"harness", s.Harness}, {"cwd", orDash(s.Cwd)},
		{"deleted", yesNo(s.Deleted)}, {"model", orDash(s.Config.Model)}, {"metadata", string(md)}, {"created", c.time(s.CreatedAt)}}
}

func receipt(did string) func(c *call, r *paddock.SendReceipt) {
	return func(c *call, r *paddock.SendReceipt) {
		fmt.Fprintf(c.stdout, "%s %s in %s\n", did, r.MessageID, r.SessionID)
	}
}

var mediaTypeSuffix = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*/[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]*$`)

var extensionTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
	".pdf":  "application/pdf",
	".txt":  "text/plain",
	".log":  "text/plain",
	".md":   "text/markdown",
	".csv":  "text/csv",
	".html": "text/html",
	".htm":  "text/html",
	".json": "application/json",
	".xml":  "application/xml",
	".yaml": "application/yaml",
	".yml":  "application/yaml",
	".zip":  "application/zip",
	".gz":   "application/gzip",
	".tar":  "application/x-tar",
}

func (c *call) message(text string) (*paddock.SessionMessage, error) {
	if text == "-" {
		b, err := io.ReadAll(c.stdin)
		if err != nil {
			return nil, fmt.Errorf("read the text: %w", err)
		}
		text = string(b)
	}
	msg := &paddock.SessionMessage{Text: text, MessageID: optional(c.value("message-id"))}
	for _, file := range c.all("attach") {
		mediaType := ""
		if i := strings.LastIndex(file, "="); i > 0 && mediaTypeSuffix.MatchString(file[i+1:]) {
			if _, err := os.Stat(file); err != nil {
				file, mediaType = file[:i], file[i+1:]
			}
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("--attach: %w", err)
		}
		if mediaType == "" {
			mediaType = extensionTypes[strings.ToLower(filepath.Ext(file))]
		}
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		msg.Attachments = append(msg.Attachments, paddock.AttachmentInput{Name: filepath.Base(file), MediaType: mediaType, Data: data})
	}
	return msg, nil
}

var eventCommands = []command{
	{"events list [AGENT] [--session ID] [--types T,...] [--before SEQ|head] [--after SEQ] [--limit N] [--json]",
		"Prints the raw log of the agent, or of one session with --session: from --after to its head, or with --before\n" +
			"the page just below it.", remote,
		func(c *call) error {
			events, err := c.log()
			if err != nil {
				return err
			}
			opts := paddock.EventListOptions{Types: commaList[paddock.EventType](c.value("types")), After: c.number("after"),
				Limit: int(c.number("limit")), Before: c.number("before"), Backward: c.value("before") != ""}
			if !opts.Backward {
				return follow(c, events.List(c.ctx, opts), c.eventLine)
			}
			p, err := events.ListPage(c.ctx, opts)
			if err != nil {
				return err
			}
			return follow(c, each(p.Data), c.eventLine)
		}},
	{"events stream [AGENT] [--session ID] [--types T,...] [--after SEQ] [--json]",
		"Prints the stored events of the agent's log, or of one session's with --session, after --after, then follows\n" +
			"it until Ctrl-C.", remote,
		func(c *call) error {
			events, err := c.log()
			if err != nil {
				return err
			}
			frames := events.Stream(c.ctx, paddock.StreamOptions{Types: commaList[paddock.EventType](c.value("types")), After: c.number("after")})
			return follow(c, func(yield func(paddock.Event, error) bool) {
				for f, err := range frames {
					switch {
					case err != nil:
						yield(paddock.Event{}, err)
						return
					case f.Kind == paddock.StreamFrameEvent && !yield(*f.Event, nil):
						return
					case f.Kind == paddock.StreamFrameEnd && !c.json:
						fmt.Fprintf(c.stderr, "the stream ended: %s\n", f.Reason)
					}
				}
			}, c.eventLine)
		}},
}

func (c *call) log() (*paddock.Events, error) {
	switch agent, session := c.arg(0), c.value("session"); {
	case len(c.args) == 1 && session != "":
		return nil, usageError("name an agent or --session, not both")
	case len(c.args) == 1:
		return c.Agent(agent).Events, nil
	case session != "":
		return c.Session(session).Events, nil
	}
	return nil, usageError("name an agent, or a session with --session")
}

var questionCommands = []command{
	cmd("questions answer SESSION QUESTION --answers ANSWERS [--message-id ID] [--json]",
		"ANSWERS maps each question id to its answer, such as {\"q1\": {\"optionIds\": [\"pg\"], \"text\": null}}.\n"+
			"--message-id names the answer, so that running the command again answers once. The question's new state is on\n"+
			"sessions watch.",
		func(c *call) (*paddock.SendReceipt, error) {
			if c.value("answers") == "" {
				return nil, usageError("--answers ANSWERS is required; questions dismiss answers with none")
			}
			var answers map[string]paddock.QuestionAnswer
			if err := decodeInput([]byte(c.value("answers")), &answers); err != nil {
				return nil, usageError("--answers: " + err.Error())
			}
			return c.answer(paddock.AnswerRequest{Answers: &answers})
		}, receipt("answered with")),
	cmd("questions dismiss SESSION QUESTION [--message-id ID] [--json]", "",
		func(c *call) (*paddock.SendReceipt, error) {
			return c.answer(paddock.AnswerRequest{Dismiss: paddock.Ptr(true)})
		}, receipt("answered with")),
}

func (c *call) answer(req paddock.AnswerRequest) (*paddock.SendReceipt, error) {
	req.MessageID = optional(c.value("message-id"))
	return c.Session(c.args[0]).Answer(c.ctx, c.args[1], req)
}

var tokenCommands = []command{
	cmd("tokens create (--agent AGENT... | --session ID) --author ID[:NAME] [--grant GRANT]... [--ttl DURATION] [--project PROJECT] [--json]",
		"Prints the token, and only it. It covers the agents given with --agent, or the one session given with --session;\n"+
			"one of them is required. Every token may read; each --grant allows more: sessions:send, sessions:manage or\n"+
			"usage:read, and with --agent also files:read, files:write or terminal.", createToken,
		func(c *call, t *paddock.ClientToken) { fmt.Fprintln(c.stdout, t.Token) }),
}

func createToken(c *call) (*paddock.ClientToken, error) {
	ttl := time.Hour
	if c.has("ttl") {
		ttl, _ = time.ParseDuration(c.value("ttl"))
	}
	id, name, _ := strings.Cut(c.value("author"), ":")
	req := paddock.CreateClientTokenRequest{Agents: c.all("agent"), Session: optional(c.value("session")), Grants: []paddock.Grant{},
		Author: paddock.Author{ID: id, Name: optional(name)}, TTLSeconds: paddock.Ptr(int64(ttl / time.Second))}
	if (len(req.Agents) == 0) == (req.Session == nil) {
		return nil, usageError("tokens create takes --agent or --session")
	}
	if c.value("author") == "" {
		return nil, usageError("--author ID[:NAME] is required: the person the token acts for")
	}
	for _, g := range c.all("grant") {
		req.Grants = append(req.Grants, paddock.Grant(g))
	}
	return c.in.Tokens.Create(c.ctx, req)
}

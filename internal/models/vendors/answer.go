// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"bytes"
	"encoding/json"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
)

const maxEvent = 64 << 20

// An Answer is what a vendor's answer says of itself: what it used, how fast
// it ran and whether it came to its end.
type Answer struct {
	Protocol string
	Tokens   usage.Tokens
	Report   string
	Speed    string
	Ended    bool // the vendor has finished its answer
	Closed   bool // all bytes of the answer have come
	Failed   bool

	rest, event []byte
	messages    messagesUsage
}

// Stream reads the next bytes of a stream, and returns the events they complete.
func (a *Answer) Stream(b []byte, end bool) []gjson.Result {
	a.rest = append(a.rest, b...)
	if end {
		a.Closed = true
		a.rest = append(a.rest, "\n\n"...)
	}
	var events []gjson.Result
	for {
		line, rest, ok := bytes.Cut(a.rest, []byte("\n"))
		if !ok {
			break
		}
		a.rest = rest
		if data, is := bytes.CutPrefix(line, []byte("data:")); is {
			a.event = append(append(a.event, bytes.TrimSpace(data)...), '\n')
		} else if len(bytes.TrimSpace(line)) == 0 {
			if gjson.ValidBytes(a.event) {
				event := gjson.ParseBytes(a.event)
				a.read(event, false)
				events = append(events, event)
			}
			a.event = a.event[:0]
		}
	}
	a.rest = bytes.Clone(a.rest)
	if len(a.rest)+len(a.event) > maxEvent {
		a.rest, a.event = nil, nil
	}
	return events
}

// Whole reads an answer that is no stream.
func (a *Answer) Whole(b []byte) {
	if a.Closed = true; gjson.ValidBytes(b) {
		a.read(gjson.ParseBytes(b), true)
	}
}

// Over is true after the ending event of a Responses stream, behind which a
// vendor may keep the connection open.
func (a *Answer) Over() bool { return a.Ended && a.Protocol == OpenAI }

func (a *Answer) read(doc gjson.Result, whole bool) {
	if a.Failed || a.Over() {
		return
	}
	typ := doc.Get("type").Str
	a.Failed = !a.Ended && (typ == "error" || doc.Get("error").IsObject())
	a.Ended = a.Ended || whole || a.Failed
	var tokens usage.Tokens
	var reported bool
	switch a.Protocol {
	case Anthropic:
		a.Ended = a.Ended || typ == "message_delta"
		counts, _ := Single(doc, "usage")
		if message := doc.Get("message"); message.Exists() {
			counts = message.Get("usage")
		}
		if speed, ok := Single(counts, "speed"); speed.Exists() {
			a.Speed = Speed(a.Protocol, speed, ok)
		}
		if numbered(counts) && a.messages.add(counts) {
			tokens, reported = a.messages.tokens(), true
		}
	case OpenAI:
		a.Ended = a.Ended || typ == "response.completed" || typ == "response.failed" || typ == "response.incomplete"
		answer := doc
		if !whole {
			answer, _ = Single(doc, "response")
		}
		a.Failed = a.Failed || answer.Get("status").Str == "failed" || typ == "response.failed"
		if tier, ok := Single(answer, "service_tier"); a.Ended {
			a.Speed = Speed(a.Protocol, tier, ok)
		}
		if counts := answer.Get("usage"); numbered(counts) {
			tokens, reported = responsesUsage(counts)
		}
	}
	if reported {
		a.Tokens, a.Report = tokens, usage.ReportPartial
		if a.Ended {
			a.Report = usage.ReportFinal
		}
	}
}

func numbered(counts gjson.Result) bool {
	return counts.Get("input_tokens").Type == gjson.Number || counts.Get("output_tokens").Type == gjson.Number
}

type messagesCounts struct {
	Input    int64 `json:"input_tokens"`
	Read     int64 `json:"cache_read_input_tokens"`
	Write    int64 `json:"cache_creation_input_tokens"`
	Creation struct {
		Short int64 `json:"ephemeral_5m_input_tokens"`
		Long  int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Output int64 `json:"output_tokens"`
}

func (c messagesCounts) tokens() usage.Tokens {
	t := usage.Tokens{Input: c.Input, CacheRead: c.Read, CacheWrite: c.Write, Output: c.Output}
	if t.CacheWrite == 0 {
		t.CacheWrite = c.Creation.Short + c.Creation.Long
	}
	return t
}

// messagesUsage is the usage of a Messages answer as its events complete it.
type messagesUsage struct {
	messagesCounts
	Iterations []struct {
		Type string `json:"type"`
		messagesCounts
	} `json:"iterations"`
}

// add takes the counters of the next report. One that counts no input leaves
// the input of the reports before it.
func (u *messagesUsage) add(report gjson.Result) bool {
	next, alone := *u, messagesCounts{}
	next.Iterations = nil
	if json.Unmarshal([]byte(report.Raw), &next) != nil || json.Unmarshal([]byte(report.Raw), &alone) != nil {
		return false
	}
	if len(next.Iterations) == 0 {
		next.Iterations = u.Iterations
	}
	if t := alone.tokens(); t.Input+t.CacheRead+t.CacheWrite == 0 {
		output := next.Output
		next.messagesCounts = u.messagesCounts
		next.Output = output
	}
	*u = next
	return u.tokens() != usage.Tokens{}
}

// tokens adds what the vendor spent on compacting the input, which only the
// iterations count.
func (u *messagesUsage) tokens() usage.Tokens {
	t := u.messagesCounts.tokens()
	for _, i := range u.Iterations {
		if i.Type == "compaction" {
			c := i.messagesCounts.tokens()
			t.Input, t.CacheRead, t.CacheWrite, t.Output = t.Input+c.Input, t.CacheRead+c.CacheRead, t.CacheWrite+c.CacheWrite, t.Output+c.Output
		}
	}
	return t
}

func responsesUsage(report gjson.Result) (usage.Tokens, bool) {
	var u struct {
		Input   int64 `json:"input_tokens"`
		Output  int64 `json:"output_tokens"`
		Details struct {
			Read  int64 `json:"cached_tokens"`
			Write int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	}
	err := json.Unmarshal([]byte(report.Raw), &u)
	return usage.Tokens{Input: u.Input - u.Details.Read - u.Details.Write, CacheRead: u.Details.Read, CacheWrite: u.Details.Write, Output: u.Output}, err == nil
}

// Single refuses a second field of the same name: it is open which one counts.
func Single(doc gjson.Result, field string) (value gjson.Result, ok bool) {
	n := 0
	doc.ForEach(func(k, v gjson.Result) bool {
		if k.Str == field {
			if n++; n == 1 {
				value = v
			}
		}
		return n < 2
	})
	return value, n < 2
}

// Speed is the speed that a field of a request or an answer names.
func Speed(protocol string, value gjson.Result, ok bool) string {
	switch name := value.Str; {
	case !ok:
		return ""
	case name == "fast", protocol == OpenAI && name == "priority":
		return "fast"
	case protocol == Anthropic && name == "standard", protocol == OpenAI && name == "default":
		return "standard"
	}
	return ""
}

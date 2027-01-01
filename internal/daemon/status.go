// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/setup"
	"github.com/wenfengwang/paddock/internal/daemon/statusdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	statusPeriod = time.Second
	taskNameMax  = 200
)

type agentStatus struct {
	Live       string          `json:"live"`
	LastGood   *string         `json:"lastGood"`
	SelfEdit   bool            `json:"selfEdit"`
	Template   *templateStatus `json:"template"`
	Models     []string        `json:"models"`
	MCPServers []serverStatus  `json:"mcpServers"`
	Secrets    []secretStatus  `json:"secrets"`
	Setup      *setupStatus    `json:"setup"`
	Usage      *usageStatus    `json:"usage,omitempty"`
}

type templateStatus struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
	Latest  int64  `json:"latest"`
}

type serverStatus struct {
	Name  string  `json:"name"`
	State string  `json:"state"`
	Error *string `json:"error"`
}

type secretStatus struct {
	Name  string   `json:"name"`
	Hosts []string `json:"hosts"`
}

type setupStatus struct {
	State string  `json:"state"`
	Error *string `json:"error"`
}

type usageStatus struct {
	Today tokens `json:"today"`
	Month tokens `json:"month"`
}

type tokens struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	CacheRead  int64 `json:"cacheReadTokens"`
	CacheWrite int64 `json:"cacheWriteTokens"`
}

type sessionStatus struct {
	ID       string       `json:"id"`
	Name     *string      `json:"name"`
	Harness  string       `json:"harness"`
	Model    *string      `json:"model"`
	State    string       `json:"state"`
	WokenBy  *wokenBy     `json:"wokenBy"`
	LastTurn *turnStatus  `json:"lastTurn"`
	Tasks    []taskStatus `json:"tasks"`
}

type wokenBy struct {
	Inbox   string `json:"inbox,omitempty"`
	Event   int64  `json:"event,omitempty"`
	Session string `json:"session,omitempty"`
	User    string `json:"user,omitempty"`
	Notice  string `json:"notice,omitempty"`
}

type turnStatus struct {
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

type taskStatus struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type seenServer struct {
	config *corev1.MCPServerConfig
	status serverStatus
}

type statusWriter struct {
	files     *statusdir.Files
	secretEnv string
	secrets   []secretStatus
	failed    string
	log       *slog.Logger
}

func newStatusWriter(cfg Config) *statusWriter {
	if cfg.UserHome == "" {
		return nil
	}
	return &statusWriter{files: statusdir.NewFiles(cfg.UserHome, cfg.User), secretEnv: cfg.SecretEnv, secrets: []secretStatus{}, log: cfg.Log}
}

// showStatus writes what changed, at most once in a period.
func (d *Daemon) showStatus() {
	if d.status == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for seen := uint64(0); d.until(func() bool { return d.steps > seen && d.announced != nil && d.phase == phaseRunning }); {
		seen = d.steps
		agent, sessions := d.agentStatus(), make(map[string]any, len(d.sessions))
		for id, s := range d.sessions {
			sessions[id] = d.sessionStatus(s)
		}
		d.mu.Unlock()
		d.status.write(agent, sessions)
		d.mu.Lock()
		d.within(statusPeriod, func() bool { return false })
	}
}

func (w *statusWriter) write(agent *agentStatus, sessions map[string]any) {
	secrets, err := secretsWithValue(w.secretEnv)
	if err == nil {
		w.secrets = secrets
	}
	agent.Secrets = w.secrets
	failed := ""
	if err := errors.Join(err, w.files.Write(agent, sessions)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		failed = err.Error()
	}
	if failed != "" && failed != w.failed {
		w.log.Warn("daemon: status/ is incomplete", "err", failed)
	}
	w.failed = failed
}

func secretsWithValue(path string) ([]secretStatus, error) {
	s, err := secretenv.Read(path)
	if err != nil {
		return nil, err
	}
	out := []secretStatus{}
	for _, sec := range s.Secrets {
		if sec.Value == "" {
			continue
		}
		var hosts []string
		for _, h := range sec.Hosts {
			hosts = append(hosts, h.Host)
		}
		slices.Sort(hosts)
		out = append(out, secretStatus{Name: sec.Name, Hosts: slices.Compact(hosts)})
	}
	slices.SortFunc(out, func(a, b secretStatus) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (d *Daemon) agentStatus() *agentStatus {
	al := d.announced
	out := &agentStatus{Live: short(al.GetLive()), SelfEdit: al.GetSelfEdit(), Models: []string{}, MCPServers: []serverStatus{}, Setup: d.setupStatus()}
	if good := al.GetLastGood(); good != nil {
		out.LastGood = proto.String(short(good))
	}
	if t := al.GetTemplate(); t != nil {
		out.Template = &templateStatus{Name: t.GetName(), Version: t.GetVersion(), Latest: t.GetLatest()}
	}
	for _, e := range d.endpoints {
		out.Models = append(out.Models, e.GetProviderModels()...)
	}
	slices.Sort(out.Models)
	out.Models = slices.Compact(out.Models)
	for _, c := range al.GetLive().GetDefinition().GetConfig().GetMcpServers() {
		st := serverStatus{Name: c.GetName(), State: "unknown"}
		if seen, ok := d.servers[c.GetName()]; ok && proto.Equal(seen.config, c) {
			st = seen.status
		}
		out.MCPServers = append(out.MCPServers, st)
	}
	if u := d.usage; u != nil {
		out.Usage = &usageStatus{Today: tokensOf(u.GetToday()), Month: tokensOf(u.GetMonth())}
	}
	return out
}

func short(v *linkv1.Version) string { return fmt.Sprintf("%.7s", v.GetCommit()) }

func tokensOf(u *corev1.Usage) tokens {
	return tokens{Input: u.GetInputTokens(), Output: u.GetOutputTokens(), CacheRead: u.GetCacheReadTokens(), CacheWrite: u.GetCacheWriteTokens()}
}

func (d *Daemon) setupStatus() *setupStatus {
	r := d.setup
	if r.State == "" || r.State == setup.None {
		return nil
	}
	out := &setupStatus{State: string(r.State)}
	if r.Error != "" {
		out.Error = proto.String(d.env.Values().ErrorText(r.Error, nil))
	}
	return out
}

func (d *Daemon) serverSeen(s *session, st serverStatus) {
	for _, c := range s.state.GetLastApplied().GetMcpServers() {
		if c.GetName() == st.Name {
			d.servers[st.Name] = seenServer{config: c, status: st}
		}
	}
}

func (d *Daemon) sessionStatus(s *session) *sessionStatus {
	out := &sessionStatus{ID: s.id, Name: s.state.Name, Harness: s.state.GetHarness(), Model: d.modelOf(s), State: "idle", WokenBy: wokenByOf(s.opener), Tasks: []taskStatus{}}
	switch {
	case len(s.questions) > 0:
		out.State = "waiting"
	case s.running():
		out.State = "running"
	}
	if s.last != nil {
		out.LastTurn = &turnStatus{State: s.last.GetOutcome(), Reason: s.last.Reason}
	}
	for _, x := range s.beside() {
		out.Tasks = append(out.Tasks, taskStatus{Name: x.name, State: "running"})
	}
	slices.SortFunc(out.Tasks, func(a, b taskStatus) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func (d *Daemon) modelOf(s *session) *string {
	model := s.state.GetConfig().GetModel()
	if model == "" && d.inUse != nil {
		model = d.inUse.Live.Config.GetModel()
	}
	if h := cmp.Or(s.h, s.before); model == "" && h != nil {
		model = h.facts.GetModel()
	}
	if model == "" {
		return nil
	}
	return &model
}

func openerOf(q *linkv1.Queued) *linkv1.Opener {
	o := &linkv1.Opener{Actor: q.GetActor(), InboxEvent: q.InboxEvent}
	if n := q.GetMessage().GetSystem(); n != nil {
		o.Notice = &n.Reason
	}
	return o
}

func wokenByOf(o *linkv1.Opener) *wokenBy {
	if o == nil {
		return nil
	}
	a := o.GetActor()
	who := cmp.Or(a.GetId(), a.GetName(), a.GetKind())
	switch a.GetKind() {
	case "external":
		return &wokenBy{Inbox: who, Event: o.GetInboxEvent()}
	case "agent":
		return &wokenBy{Session: who}
	case "system":
		return &wokenBy{Notice: o.GetNotice()}
	}
	return &wokenBy{User: who}
}

func taskName(kind string, said ...*string) string {
	for _, s := range said {
		if s == nil {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimSpace(*s), "\n")
		if r := []rune(line); len(r) > taskNameMax {
			line = string(r[:taskNameMax]) + "…"
		}
		if line != "" {
			return line
		}
	}
	return kind
}

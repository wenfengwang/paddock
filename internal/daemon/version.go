// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (d *Daemon) agentLive(al *linkv1.AgentLive, welcome bool) {
	if al == nil {
		return
	}
	d.announced = al
	if u := d.inUse; d.arriving != nil || u == nil || u.Live.Commit != al.GetLive().GetCommit() || u.Frame.GetSelfEdit() != al.GetSelfEdit() ||
		!maps.Equal(u.Frame.GetTemplate().GetCommits(), al.GetTemplate().GetCommits()) {
		d.arriving = al
	}
	d.dir.Live(al, welcome)
}

func (d *Daemon) use(u *directory.InUse) {
	before, commit := d.inUse, ""
	if before != nil {
		commit = before.Live.Commit
	}
	d.inUse = u
	if d.arriving == u.Frame {
		d.arriving = nil
	}
	if u.Live.Commit != commit {
		d.verdict = verdictOpen
		d.endTrial()
	}
	if u.Good != nil && u.Good.Commit == u.Live.Commit {
		d.verdict = verdictWorks
		d.endTrial()
	}
	if before == nil || !proto.Equal(probeConfig(before), probeConfig(u)) {
		d.probeAll()
	}
	for _, s := range d.inOrder() {
		if u.Live.Commit != commit {
			s.unblock()
		}
		s.rev++
	}
}

func (d *Daemon) unusable(al *linkv1.AgentLive, err error) {
	if d.arriving == al {
		d.arriving = nil
	}
	cause := &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: "Paddock cannot use the agent's live version: " + err.Error()}
	for _, s := range d.inOrder() {
		if d.inUse == nil && d.phase == phaseRunning && len(s.held) > 0 {
			d.staysQueued(s, s.held[0], cause, false)
		}
	}
}

func (d *Daemon) inOrder() []*session {
	var out []*session
	for _, id := range slices.Sorted(maps.Keys(d.sessions)) {
		out = append(out, d.sessions[id])
	}
	return out
}

// ready says whether a harness may start with the live version.
func (d *Daemon) ready() bool {
	return d.phase == phaseRunning && !d.settingUp && d.inUse != nil && d.arriving == nil
}

func (d *Daemon) startable(s *session) bool { return d.ready() && !d.onTrial(s) }

func (d *Daemon) onTrial(s *session) bool { return d.untried() && d.changes(s) }

// version is the one that a session goes by. While the live one is on trial for it, its harness stays on the one it has,
// and once that has failed, the last good one takes its place, also before the gateway goes back to it.
func (d *Daemon) version(s *session) *directory.Version {
	switch waits := d.onTrial(s); {
	case waits && s.h != nil:
		return s.h.version
	case waits, d.verdict == verdictFails && d.changes(s):
		return d.inUse.Good
	}
	return d.inUse.Live
}

func (d *Daemon) due(s *session) bool {
	return s.h != nil && (s.due || s.h.version.Commit != d.version(s).Commit)
}

func (d *Daemon) outdated(s *session) bool {
	h, v := s.h, d.version(s)
	return h.about != d.about(v) || h.loadsMemory != harnesses.LoadsMemory(s.harness(), d.config(s, v).GetEnv())
}

func (d *Daemon) config(s *session, v *directory.Version) *corev1.Config {
	c := configmerge.Merge(cmp.Or(v.Config, &corev1.Config{}), s.state.GetConfig())
	c.AskUserTimeout = nil
	return c
}

func (d *Daemon) about(v *directory.Version) string {
	text := agentdir.Prompt(d.inUse.Frame.GetSelfEdit())
	if own := strings.TrimSpace(v.Instructions); own != "" {
		text = strings.TrimRight(text, "\n") + "\n\n" + own + "\n"
	}
	return text
}

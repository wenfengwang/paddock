// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"path/filepath"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type Paths struct {
	Root   string
	Socket string
}

func (p Paths) join(elem ...string) string {
	root := p.Root
	if root == "" {
		root = "/"
	}
	return filepath.Join(append([]string{root}, elem...)...)
}

func (p Paths) Workspace() string { return p.join(sandboxlayout.Workspace) }

func (p Paths) PaddockHome() string { return p.join(sandboxlayout.PaddockHome) }

func (p Paths) AgentDir() string { return p.join(sandboxlayout.AgentDir) }

func (p Paths) SetupRecord() string { return filepath.Join(p.AgentDir(), "setup.json") }

func (p Paths) Memory() string { return p.join(sandboxlayout.Memory) }

func (p Paths) Sessions() string { return p.join(sandboxlayout.Sessions) }

func (p Paths) BinDir() string { return p.join(sandboxlayout.BinDir) }

func (p Paths) CurrentBinary() string { return p.join(sandboxlayout.CurrentBinary) }

func (p Paths) Functions() string { return p.join(sandboxlayout.Functions) }

func (p Paths) InboxState() string { return p.join(sandboxlayout.InboxState) }

func (p Paths) LogDir() string { return p.join(sandboxlayout.LogDir) }

func (p Paths) DaemonLogFile() string { return filepath.Join(p.LogDir(), "paddockd.log") }

func (p Paths) SandboxLogFile() string { return filepath.Join(p.LogDir(), "sandbox", "sandbox.log") }

func (p Paths) SupervisorLogFile() string { return filepath.Join(p.LogDir(), "supervisor.log") }

func (p Paths) SupervisorOutputFile() string { return filepath.Join(p.LogDir(), "supervisor.out") }

func (p Paths) RunDir() string { return p.join(sandboxlayout.RunDir) }

func (p Paths) UserHome() string { return p.join(sandboxlayout.UserHome) }

func (p Paths) PlatformSocket() string {
	if p.Socket != "" {
		return p.Socket
	}
	return filepath.Join(p.RunDir(), "paddockd.sock")
}

func (p Paths) WakeFile() string { return filepath.Join(p.RunDir(), "wake") }

func (p Paths) FirstBootMarker() string { return p.join(sandboxlayout.FirstBootMarker) }

func (p Paths) ToolKey() string { return filepath.Join(p.RunDir(), "tool-key") }

func (p Paths) Credential(audience string) string {
	return p.join(sandboxlayout.CredentialsDir + audience)
}
func (p Paths) RuntimeKeys() string { return p.join(sandboxlayout.RuntimeKeys) }
func (p Paths) DaemonEnv() string   { return p.join(sandboxlayout.DaemonEnv) }

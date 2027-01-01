// SPDX-License-Identifier: AGPL-3.0-only

package sandboxlayout

const (
	User            = "user"
	ServicePort     = 7780
	ServiceAddrEnv  = "PADDOCK_SANDBOX_ADDR"
	WakeIDEnv       = "PADDOCK_WAKE_ID"
	AgentIDMetadata = "paddock_agent_id"

	UserHome    = "/home/" + User
	Workspace   = UserHome + "/workspace"
	PaddockHome = UserHome + "/.paddock"
	Sessions    = PaddockHome + "/sessions"
	Memory      = PaddockHome + "/memory"

	BinDir        = "/opt/paddock/bin"
	CurrentDir    = BinDir + "/current"
	CurrentBinary = CurrentDir + "/paddockd"

	StateDir        = "/var/lib/paddock"
	LogDir          = StateDir + "/log"
	RunDir          = StateDir + "/run"
	SupervisorLock  = RunDir + "/supervisor.lock"
	DaemonLock      = RunDir + "/daemon.lock"
	SandboxLock     = RunDir + "/sandbox.lock"
	FirstBootMarker = StateDir + "/first-boot"
	Functions       = StateDir + "/functions"
	InboxState      = StateDir + "/inbox"
	AgentDir        = StateDir + "/agent"

	ConfigDir      = "/etc/paddock"
	RuntimeKeys    = ConfigDir + "/runtime-keys"
	DaemonEnv      = ConfigDir + "/daemon.env"
	CredentialsDir = ConfigDir + "/credentials/"
)

var CAVariables = []string{"NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "SSL_CERT_FILE"}

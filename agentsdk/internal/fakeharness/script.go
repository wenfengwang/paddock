// SPDX-License-Identifier: Apache-2.0

package fakeharness

import "encoding/json"

const EnvScript = "AGENTSDK_FAKE_SCRIPT"

const RefHarness = "refharness"

const (
	DirSend = "send"
	DirRecv = "recv"
	DirFile = "file"
)

type TrafficLine struct {
	Dir  string          `json:"dir"`
	Line json.RawMessage `json:"line"`
}

type Script struct {
	StateDir         string              `json:"stateDir"`
	Substitutions    map[string]string   `json:"substitutions,omitempty"`
	ArgSubstitutions map[string][]string `json:"argSubstitutions,omitempty"`
	Invocations      []Invocation        `json:"invocations"`
	ModelCatalog     json.RawMessage     `json:"modelCatalog,omitempty"`
	RuleFaults       map[string]string   `json:"ruleFaults,omitempty"`
}

type Invocation struct {
	Traffic      string `json:"traffic,omitempty"`
	Files        []File `json:"files,omitempty"`
	PaceMs       int    `json:"paceMs,omitempty"`
	ExitAtEnd    bool   `json:"exitAtEnd,omitempty"`
	ExitAtStart  *Exit  `json:"exitAtStart,omitempty"`
	RejectMethod string `json:"rejectMethod,omitempty"`
	CrashAfter   *Crash `json:"crashAfter,omitempty"`
	HangAfter    *Hang  `json:"hangAfter,omitempty"`
	// Answers are the results of the requests that the traffic does not have, by the kind of the request, or for one
	// of Codex's threads by "KIND THREAD".
	Answers map[string]json.RawMessage `json:"answers,omitempty"`
}

type File struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type FileChange struct {
	Path string          `json:"path"`
	Data json.RawMessage `json:"data,omitempty"`
}

type Exit struct {
	Code   int    `json:"code"`
	Stderr string `json:"stderr,omitempty"`
}

type Crash struct {
	Lines    int    `json:"lines"`
	ExitCode int    `json:"exitCode"`
	Stderr   string `json:"stderr,omitempty"`
}

const (
	OnInterruptHonor  = "honor"
	OnInterruptIgnore = "ignore"
)

type Hang struct {
	Lines       int    `json:"lines"`
	OnInterrupt string `json:"onInterrupt"`
	SpawnChild  bool   `json:"spawnChild,omitempty"`
}

type Info struct {
	Args []string          `json:"args"`
	Dir  string            `json:"dir"`
	Env  map[string]string `json:"env"`
}

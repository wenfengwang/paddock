// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"
)

func EncodeWorkDir(dir string) string {
	b := []byte(dir)
	for i, c := range b {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

func resolve(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return r
	}
	return dir
}

const maxProjectName = 200

func projectDirs(home, workDir string) []string {
	var out []string
	for _, dir := range []string{resolve(workDir), workDir} {
		enc := EncodeWorkDir(dir)
		out = append(out, filepath.Join(home, "projects", enc))
		if len(enc) > maxProjectName {
			matches, _ := filepath.Glob(filepath.Join(home, "projects", enc[:maxProjectName]+"-*"))
			out = append(out, matches...)
		}
	}
	return out
}

func ConversationFile(home, workDir, sessionID string) string {
	for _, dir := range projectDirs(home, workDir) {
		path := filepath.Join(dir, sessionID+".jsonl")
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

type tail struct {
	thread string
	path   string
	offset int64
}

const tailPoll = 500 * time.Millisecond

func (a *Adapter) readTails() {
	for {
		select {
		case <-a.Process.Done():
			return
		case <-time.After(tailPoll):
		}
		a.Lock()
		for _, tl := range a.tails {
			a.readTail(tl)
		}
		a.Unlock()
	}
}

func (a *Adapter) agentTranscript(agent string) string {
	for _, dir := range projectDirs(a.launch.Home, a.launch.WorkDir) {
		dir = filepath.Join(dir, a.Conversation, "subagents", "workflows")
		matches, _ := filepath.Glob(filepath.Join(dir, "*", "agent-"+agent+".jsonl"))
		if len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

func (a *Adapter) readTail(tl *tail) {
	if tl.path == "" {
		tl.path = a.agentTranscript(tl.thread)
	}
	f, err := os.Open(tl.path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(tl.offset, io.SeekStart); err != nil {
		return
	}
	data, _ := io.ReadAll(f)
	data = data[:bytes.LastIndexByte(data, '\n')+1]
	tl.offset += int64(len(data))
	for _, raw := range bytes.Split(data, []byte("\n")) {
		a.transcriptLine(tl.thread, raw)
	}
}

func (a *Adapter) transcriptLine(thread string, raw []byte) {
	var l line
	var e struct {
		RequestRef    string          `json:"requestRef"`
		RequestID     string          `json:"requestId"`
		APIBlockIndex *int64          `json:"apiBlockIndex"`
		ToolUseResult json.RawMessage `json:"toolUseResult"`
		IsAPIError    bool            `json:"isApiErrorMessage"`
		APIStatus     *int            `json:"apiErrorStatus"`
	}
	if !decode(raw, &l) || !decode(raw, &e) {
		return
	}
	l.RequestID = cmp.Or(e.RequestRef, e.RequestID)
	l.blockIndex = e.APIBlockIndex
	l.ToolUseResult = e.ToolUseResult
	l.IsAPIError, l.APIStatus = e.IsAPIError, e.APIStatus
	switch l.Type {
	case "assistant":
		a.assistant(thread, l)
	case "user":
		a.say(thread, "", a.userBlocks(l)...)
	}
}

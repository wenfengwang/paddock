// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.paddockai.dev/agentsdk/internal/fakeharness"
)

func main() {
	os.Exit(run())
}

func run() int {
	path := os.Getenv(fakeharness.EnvScript)
	if path == "" {
		return fail("%s is not set", fakeharness.EnvScript)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail("read script: %v", err)
	}
	var s fakeharness.Script
	if err := json.Unmarshal(data, &s); err != nil {
		return fail("parse script: %v", err)
	}
	protocol := filepath.Base(os.Args[0])
	if protocol != "claude" && protocol != "codex" && protocol != "pi" && protocol != fakeharness.RefHarness {
		return fail("unknown protocol %q: the executable must be named claude, codex, pi, or %s", protocol, fakeharness.RefHarness)
	}

	if protocol == "codex" && len(os.Args) > 2 && os.Args[1] == "debug" && os.Args[2] == "models" {
		catalog := s.ModelCatalog
		if len(catalog) == 0 {
			catalog = json.RawMessage(`{"models":[]}`)
		}
		fmt.Println(string(catalog))
		return 0
	}
	if protocol == "codex" && len(os.Args) > 2 && os.Args[1] == "execpolicy" && os.Args[2] == "check" {
		return checkRules(s.RuleFaults, os.Args[3:])
	}

	if protocol == "claude" && len(os.Args) > 3 && os.Args[1] == "plugin" {
		return claudePlugin(s.StateDir, os.Args[2:])
	}

	n, err := record(s.StateDir)
	if err != nil {
		return fail("record state: %v", err)
	}
	if n > len(s.Invocations) {
		return fail("invocation %d is not scripted", n)
	}
	inv := s.Invocations[n-1]
	if inv.ExitAtStart != nil {
		fmt.Fprintln(os.Stderr, inv.ExitAtStart.Stderr)
		return inv.ExitAtStart.Code
	}
	var lines []fakeharness.TrafficLine
	if inv.Traffic != "" {
		if lines, err = fakeharness.ReadTraffic(inv.Traffic); err != nil {
			return fail("%v", err)
		}
	}

	received, err := os.Create(filepath.Join(s.StateDir, fmt.Sprintf("received-%d.jsonl", n)))
	if err != nil {
		return fail("record state: %v", err)
	}
	defer received.Close()

	r := &replayer{
		stateDir: s.StateDir,
		protocol: protocol,
		inv:      inv,
		subst:    substitutions(s),
		ids:      map[string]json.RawMessage{},
		updates:  map[string][]map[string]any{},
		stdin:    make(chan []byte, 1024),
		signals:  make(chan os.Signal, 4),
	}
	if protocol == "claude" {
		r.claude = newClaude(r.tell)
	}
	signal.Notify(r.signals, syscall.SIGTERM, syscall.SIGINT)
	go readStdin(r.stdin, received)
	return r.replay(lines)
}

func fail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "fakeharness: "+format+"\n", args...)
	return 2
}

func checkRules(faults map[string]string, args []string) int {
	for i, arg := range args {
		if arg != "--rules" || i+1 == len(args) {
			continue
		}
		path := args[i+1]
		if _, err := os.Stat(path); err != nil {
			return fail("%v", err)
		}
		if fault, ok := faults[filepath.Base(path)]; ok {
			fmt.Fprintln(os.Stderr, strings.ReplaceAll(fault, "{path}", path))
			return 1
		}
	}
	fmt.Println(`{"matchedRules":[]}`)
	return 0
}

func record(dir string) (int, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	pids, err := os.OpenFile(filepath.Join(dir, "pids"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	defer pids.Close()
	existing, err := os.ReadFile(pids.Name())
	if err != nil {
		return 0, err
	}
	n := len(strings.Fields(string(existing))) + 1
	if _, err := fmt.Fprintln(pids, os.Getpid()); err != nil {
		return 0, err
	}

	wd, _ := os.Getwd()
	info := fakeharness.Info{Args: os.Args[1:], Dir: wd, Env: map[string]string{}}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR", "PI_CODING_AGENT_SESSION_DIR", "PI_OFFLINE", "PI_SKIP_VERSION_CHECK", "PI_TELEMETRY", "CLAUDE_CODE_ENABLE_TODO_TOOLS", "PADDOCK_MODEL_TOKEN", "ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL", "CLAUDE_CODE_MODEL_CAPABILITIES", "CLAUDE_CODE_SKIP_FAST_MODE_ORG_CHECK"} {
		if v, ok := os.LookupEnv(key); ok {
			info.Env[key] = v
		}
	}
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "PADDOCK_TEST_") {
			info.Env[k] = v
		}
	}
	data, err := json.Marshal(info)
	if err != nil {
		return 0, err
	}
	return n, os.WriteFile(filepath.Join(dir, fmt.Sprintf("info-%d.json", n)), data, 0o644)
}

func substitutions(s fakeharness.Script) map[string]string {
	out := map[string]string{}
	for k, v := range s.Substitutions {
		out[k] = v
	}
	args := os.Args[1:]
	for placeholder, flags := range s.ArgSubstitutions {
	search:
		for _, flag := range flags {
			for i, a := range args {
				if a == flag && i+1 < len(args) {
					out[placeholder] = args[i+1]
					break search
				}
				if v, ok := strings.CutPrefix(a, flag+"="); ok {
					out[placeholder] = v
					break search
				}
			}
		}
	}
	return out
}

func readStdin(ch chan<- []byte, received *os.File) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		received.Write(append(line, '\n'))
		ch <- line
	}
	close(ch)
}

type replayer struct {
	stateDir string
	protocol string
	inv      fakeharness.Invocation
	subst    map[string]string
	ids      map[string]json.RawMessage
	stdin    chan []byte
	pending  [][]byte
	signals  chan os.Signal
	rejected bool
	recvs    int
	updates  map[string][]map[string]any // the settings that Codex's threads were given

	claude       *claude
	filesWritten bool
	children     []*exec.Cmd
}

type exitError int

func (e exitError) Error() string { return "exit " + strconv.Itoa(int(e)) }

func (r *replayer) replay(lines []fakeharness.TrafficLine) int {
	err := r.walk(lines)
	if err == nil {
		err = r.end()
	}
	var code exitError
	if errors.As(err, &code) {
		return int(code)
	}
	return fail("%v", err)
}

func (r *replayer) walk(lines []fakeharness.TrafficLine) error {
	if err := r.afterRecv(); err != nil {
		return err
	}
	for _, tl := range lines {
		if tl.Dir == fakeharness.DirSend {
			if err := r.expect(tl.Line); err != nil {
				return err
			}
			continue
		}
		if tl.Dir == fakeharness.DirFile {
			if err := r.changeFile(tl.Line); err != nil {
				return err
			}
			continue
		}
		if r.inv.PaceMs > 0 {
			if err := r.sleep(time.Duration(r.inv.PaceMs) * time.Millisecond); err != nil {
				return err
			}
		}
		if err := r.emit(tl.Line); err != nil {
			return err
		}
		r.recvs++
		if err := r.afterRecv(); err != nil {
			return err
		}
	}
	return nil
}

func (r *replayer) afterRecv() error {
	if c := r.inv.CrashAfter; c != nil && r.recvs == c.Lines {
		if c.Stderr != "" {
			fmt.Fprintln(os.Stderr, c.Stderr)
		} else {
			fmt.Fprintln(os.Stderr, "fakeharness: scripted crash")
		}
		return exitError(c.ExitCode)
	}
	if h := r.inv.HangAfter; h != nil && r.recvs == h.Lines {
		if h.SpawnChild {
			if err := r.spawnChild(); err != nil {
				return err
			}
		}
		return r.hang(h.OnInterrupt)
	}
	return nil
}

func (r *replayer) changeFile(raw json.RawMessage) error {
	var f fakeharness.FileChange
	if err := json.Unmarshal([]byte(r.apply(string(raw), true)), &f); err != nil {
		return fmt.Errorf("file change: %w", err)
	}
	if f.Data == nil {
		return os.Remove(f.Path)
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return fmt.Errorf("file change: %w", err)
	}
	if err := os.WriteFile(f.Path+".new", f.Data, 0o644); err != nil {
		return fmt.Errorf("file change: %w", err)
	}
	return os.Rename(f.Path+".new", f.Path)
}

func (r *replayer) writeFiles() error {
	if r.filesWritten {
		return nil
	}
	r.filesWritten = true
	for _, f := range r.inv.Files {
		data, err := os.ReadFile(f.From)
		if err != nil {
			return fmt.Errorf("read file %s: %w", f.From, err)
		}
		to := r.apply(f.To, false)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return fmt.Errorf("write file %s: %w", to, err)
		}
		if err := os.WriteFile(to, []byte(r.apply(string(data), true)), 0o644); err != nil {
			return fmt.Errorf("write file %s: %w", to, err)
		}
	}
	return nil
}

func (r *replayer) end() error {
	if err := r.writeFiles(); err != nil {
		return err
	}
	if r.inv.ExitAtEnd {
		return exitError(0)
	}
	for {
		line, err := r.next()
		if err != nil {
			return err
		}
		if !r.answerReject(line) {
			r.answerInitialize(line)
		}
	}
}

func (r *replayer) next() ([]byte, error) {
	if len(r.pending) > 0 {
		line := r.pending[0]
		r.pending = r.pending[1:]
		return line, nil
	}
	select {
	case line, ok := <-r.stdin:
		if !ok {
			return nil, exitError(0)
		}
		if k := kind(r.protocol, line); k == "control_request/interrupt" || k == "thread/backgroundTerminals/terminate" || (r.protocol == "pi" && k == "abort") || (r.protocol == fakeharness.RefHarness && k == "interrupt") {
			r.killChildren()
		}
		return line, nil
	case sig := <-r.signals:
		return nil, signalExit(sig)
	}
}

func signalExit(sig os.Signal) error {
	if sig == syscall.SIGINT {
		return exitError(130)
	}
	return exitError(143)
}

func (r *replayer) expect(recorded json.RawMessage) error {
	want := kind(r.protocol, recorded)
	for {
		line, err := r.next()
		if err != nil {
			return err
		}
		if r.answerReject(line) {
			continue
		}
		if kind(r.protocol, line) != want {
			r.answerInitialize(line)
			continue
		}
		r.answerClaude(line, true)
		r.mapID(recorded, line)
		return nil
	}
}

func (r *replayer) answerReject(line []byte) bool {
	if r.inv.RejectMethod == "" || r.rejected || kind(r.protocol, line) != r.inv.RejectMethod {
		return false
	}
	r.rejected = true
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	json.Unmarshal(line, &req)
	if r.protocol == "claude" {
		r.tell(object{"type": "control_response", "response": object{"subtype": "error", "request_id": requestID(r.protocol, line),
			"error": "fakeharness: scripted rejection of " + r.inv.RejectMethod}})
		return true
	}
	if piFraming(r.protocol) {
		resp, _ := json.Marshal(map[string]any{
			"id": req.ID, "type": "response", "command": r.inv.RejectMethod,
			"success": false, "error": "fakeharness: scripted rejection of " + r.inv.RejectMethod,
		})
		r.write(resp)
		return true
	}
	resp, _ := json.Marshal(map[string]any{
		"id":    req.ID,
		"error": map[string]any{"code": -32600, "message": "fakeharness: scripted rejection of " + r.inv.RejectMethod},
	})
	r.write(resp)
	return true
}

func (r *replayer) answerInitialize(line []byte) bool {
	return r.answerScripted(line) || r.answerClaude(line, false)
}

func (r *replayer) answerScripted(line []byte) bool {
	command, id := kind(r.protocol, line), requestID(r.protocol, line)
	var ask struct{ Params map[string]any }
	json.Unmarshal(line, &ask)
	thread, _ := ask.Params["threadId"].(string)
	result, ok := r.inv.Answers[command+" "+thread]
	if !ok {
		result, ok = r.inv.Answers[command]
	}
	if !ok || len(id) == 0 {
		return false
	}
	if command == "thread/settings/update" {
		r.updates[thread] = append(r.updates[thread], ask.Params)
	}
	answer := map[string]any{"id": id, "result": r.ofThread(thread, result)}
	switch r.protocol {
	case "pi":
		answer = map[string]any{"id": id, "type": "response", "command": command, "success": true, "data": result}
	case "claude":
		answer = map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": result}}
	}
	resp, _ := json.Marshal(answer)
	r.write(resp)
	return true
}

// ofThread puts the thread that was asked for into an answer that has one, with the settings that it was given.
func (r *replayer) ofThread(id string, result json.RawMessage) any {
	var answer map[string]any
	json.Unmarshal(result, &answer)
	thread, is := answer["thread"].(map[string]any)
	if !is || id == "" {
		return result
	}
	thread["id"] = id
	for _, given := range r.updates[id] {
		if model, is := given["model"]; is {
			thread["model"] = model
		}
		if effort, is := given["effort"]; is {
			thread["reasoningEffort"] = effort
		}
	}
	return answer
}

func (r *replayer) spawnChild() error {
	cmd := exec.Command("/bin/sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn child: %w", err)
	}
	r.children = append(r.children, cmd)
	f, err := os.OpenFile(filepath.Join(r.stateDir, "children"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("record child: %w", err)
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, cmd.Process.Pid)
	return err
}

func (r *replayer) killChildren() {
	for _, c := range r.children {
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		c.Wait()
	}
	r.children = nil
}

func (r *replayer) hang(mode string) error {
	if mode == fakeharness.OnInterruptIgnore {
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
		for line := range r.stdin {
			if !r.answerReject(line) {
				r.answerInitialize(line)
			}
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	for {
		line, err := r.next()
		if err != nil {
			return err
		}
		if r.answerReject(line) || r.answerInitialize(line) {
			continue
		}
		if isInterrupt(r.protocol, line) {
			r.pending = append(r.pending, line)
			return nil
		}
	}
}

func (r *replayer) sleep(d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case sig := <-r.signals:
		return signalExit(sig)
	}
}

func (r *replayer) emit(recorded json.RawMessage) error {
	if r.protocol == "claude" && kind(r.protocol, recorded) == "result" {
		r.filesWritten = false
		if err := r.writeFiles(); err != nil {
			return err
		}
	}
	line := []byte(r.apply(string(recorded), true))
	line, err := r.rewriteID(line)
	if err != nil {
		return err
	}
	r.write(line)
	return nil
}

func (r *replayer) write(line []byte) {
	os.Stdout.Write(append(line, '\n'))
}

func (r *replayer) apply(s string, jsonEscaped bool) string {
	for k, v := range r.subst {
		if jsonEscaped {
			b, _ := json.Marshal(v)
			v = string(b[1 : len(b)-1])
		}
		s = strings.ReplaceAll(s, k, v)
	}
	return s
}

func (r *replayer) mapID(recorded, actual []byte) {
	rec, act := requestID(r.protocol, recorded), requestID(r.protocol, actual)
	if rec != nil && act != nil {
		r.ids[string(rec)] = act
	}
	if r.protocol == "claude" {
		var recLine, actLine struct {
			Type string `json:"type"`
			UUID string `json:"uuid"`
		}
		if json.Unmarshal(recorded, &recLine) == nil && json.Unmarshal(actual, &actLine) == nil &&
			recLine.Type == "user" && recLine.UUID != "" && actLine.UUID != "" {
			r.subst[recLine.UUID] = actLine.UUID
		}
	}
}

func requestID(protocol string, line []byte) json.RawMessage {
	var m struct {
		ID        json.RawMessage `json:"id"`
		Method    string          `json:"method"`
		Type      string          `json:"type"`
		RequestID json.RawMessage `json:"request_id"`
	}
	if json.Unmarshal(line, &m) != nil {
		return nil
	}
	if protocol == "codex" && m.Method != "" {
		return m.ID
	}
	if piFraming(protocol) && m.Type != "response" && len(m.ID) > 0 && string(m.ID) != "null" {
		return m.ID
	}
	if protocol == "claude" && m.Type == "control_request" {
		return m.RequestID
	}
	return nil
}

func (r *replayer) rewriteID(line []byte) ([]byte, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(line, &obj) != nil {
		return line, nil
	}
	if piFraming(r.protocol) {
		var typ string
		json.Unmarshal(obj["type"], &typ)
		actual, ok := r.ids[string(obj["id"])]
		if typ != "response" || !ok {
			return line, nil
		}
		obj["id"] = actual
		return json.Marshal(obj)
	}
	if r.protocol == "codex" {
		if _, isRequest := obj["method"]; isRequest || obj["id"] == nil {
			return line, nil
		}
		actual, ok := r.ids[string(obj["id"])]
		if !ok {
			return line, nil
		}
		obj["id"] = actual
		return json.Marshal(obj)
	}
	var typ string
	json.Unmarshal(obj["type"], &typ)
	if typ != "control_response" {
		return line, nil
	}
	var resp map[string]json.RawMessage
	if json.Unmarshal(obj["response"], &resp) != nil {
		return line, nil
	}
	actual, ok := r.ids[string(resp["request_id"])]
	if !ok {
		return line, nil
	}
	resp["request_id"] = actual
	var err error
	if obj["response"], err = json.Marshal(resp); err != nil {
		return nil, err
	}
	return json.Marshal(obj)
}

func kind(protocol string, line []byte) string {
	var m struct {
		ID      json.RawMessage `json:"id"`
		Type    string          `json:"type"`
		Method  string          `json:"method"`
		Request struct {
			Subtype string `json:"subtype"`
		} `json:"request"`
	}
	if json.Unmarshal(line, &m) != nil {
		return ""
	}
	if protocol == "codex" {
		if m.Method != "" {
			return m.Method
		}
		return "response/" + string(m.ID)
	}
	if piFraming(protocol) {
		return m.Type
	}
	if m.Type == "control_request" {
		return m.Type + "/" + m.Request.Subtype
	}
	return m.Type
}

func isInterrupt(protocol string, line []byte) bool {
	k := kind(protocol, line)
	return k == "control_request/interrupt" || (protocol == "codex" && k == "turn/interrupt") || (protocol == "pi" && k == "abort") || (protocol == fakeharness.RefHarness && k == "interrupt")
}

func piFraming(protocol string) bool {
	return protocol == "pi" || protocol == fakeharness.RefHarness
}

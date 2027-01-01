// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestStdioPeer(t *testing.T) {
	if len(os.Args) != 4 || os.Args[2] != "--" {
		return
	}
	defer os.Exit(0)
	switch os.Args[3] {
	case "empty":
		if len(os.Environ()) != 0 {
			return
		}
	case "env":
		if os.Getenv("BASE") != "base" || os.Getenv("EXTRA") != "overridden" || os.Getenv("HOME") != "" {
			return
		}
		if _, err := os.Stat("marker"); err != nil {
			return
		}
	case "asks", "cancel", "reverse":
	default:
		return
	}
	var pending json.RawMessage
	var first string
	dec := json.NewDecoder(os.Stdin)
	for {
		var req wireRequest
		if dec.Decode(&req) != nil {
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = initResult
		case "notifications/initialized":
			continue
		case "tools/list":
			fmt.Println(`{"jsonrpc":"2.0","method":"notifications/message"}`)
			for _, ask := range asked {
				if os.Args[3] != "asks" {
					break
				}
				fmt.Println(ask[0])
				var got json.RawMessage
				if dec.Decode(&got) != nil || string(got) != ask[1] {
					return
				}
			}
			result = listResult
		case "notifications/cancelled":
			if !bytes.Equal(req.Params.RequestID, pending) {
				return
			}
			pending = nil
			continue
		case "tools/call":
			if os.Args[3] == "reverse" {
				reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"structuredContent":%s}}`, req.ID, req.Params.Arguments)
				if first == "" {
					first = reply
					continue
				}
				fmt.Println(reply)
				fmt.Println(first)
				return
			}
			if req.Params.Name != "send" || pending != nil {
				return
			}
			if string(req.Params.Arguments) == `{"wait":true}` {
				pending = req.ID
				if os.WriteFile(os.Getenv("MCP_READY"), nil, 0600) != nil {
					return
				}
				continue
			}
			result = fmt.Sprintf(`{"content":[{"type":"text","text":"%d"}]}`, os.Getpid())
		default:
			return
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n", req.ID, result)
	}
}

func peerArgs(mode string) []string {
	return []string{"-test.run=^TestStdioPeer$", "--", mode}
}

func TestStdioEnvironment(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.Args[0], filepath.Join(bin, "peer")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, command, mode string
		base                []string
		extra               map[string]string
	}{
		{"base path", "peer", "env", []string{"PATH=" + bin, "BASE=base", "EXTRA=base"}, map[string]string{"EXTRA": "overridden"}},
		{"override path", "peer", "env", []string{"PATH=/missing", "BASE=base", "EXTRA=base"}, map[string]string{"PATH": bin, "EXTRA": "overridden"}},
		{"relative command without environment", "./bin/peer", "empty", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := Server{Name: "local", Kind: "stdio", Command: tc.command, Args: peerArgs(tc.mode), Env: tc.extra}
			c := Open(t.Context(), []Server{s}, dir, tc.base)
			defer c.Close()
			if status := c.Servers(); len(status) != 1 || status[0].State != "loaded" {
				t.Fatalf("failed to start peer with explicit environment: %v", status)
			}
		})
	}
}

func TestStdioNoImplicitPath(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "callers-own"), []byte("#!/bin/sh\n: > \"$1\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	s := Server{Name: "local", Kind: "stdio", Command: "callers-own", Args: []string{marker}}
	c := Open(t.Context(), []Server{s}, dir, nil)
	defer c.Close()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("looked up a command on the caller's PATH")
	}
	if status := c.Servers(); len(status) != 1 || status[0].State != "failed" || status[0].Error != "MCP server command not found" {
		t.Fatal("missing or unsafe startup failure")
	}
}

func TestStdioConcurrentCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s := Server{Name: "local", Kind: "stdio", Command: os.Args[0], Args: peerArgs("reverse")}
	c := Open(ctx, []Server{s}, t.TempDir(), nil)
	defer c.Close()
	const name = "mcp__local__send"
	done := make(chan struct{})
	for _, args := range []string{`{"n":1}`, `{"n":2}`} {
		go func() {
			out, err := c.Run(ctx, name, json.RawMessage(args))
			if err != nil || out != args {
				t.Errorf("call %s: %s, %v", args, out, err)
			}
			done <- struct{}{}
		}()
	}
	<-done
	<-done
	if _, err := c.Run(ctx, name, json.RawMessage(`{}`)); err == nil || ctx.Err() != nil {
		t.Fatal("call did not fail promptly on server exit")
	}
}

func TestStdioCancellationAndClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ready := t.TempDir() + "/ready"
	c := Open(ctx, []Server{{Name: "local", Kind: "stdio", Command: os.Args[0],
		Args: peerArgs("cancel"), Env: map[string]string{"MCP_READY": ready}}}, t.TempDir(), nil)
	defer c.Close()
	const name = "mcp__local__send"
	pid := func() int {
		t.Helper()
		out, err := c.Run(ctx, name, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(out)
		if err != nil || n <= 1 {
			t.Fatalf("invalid process id %q", out)
		}
		return n
	}
	started := pid()
	callCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := c.Run(callCtx, name, json.RawMessage(`{"wait":true}`))
		done <- err
	}()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("server did not receive call")
		case <-time.After(10 * time.Millisecond):
		}
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call: %v", err)
	}
	if started != pid() {
		t.Fatal("lost the session after canceling a call")
	}
	c.Close()
	if err := syscall.Kill(started, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("server still running: %v", err)
	}
}

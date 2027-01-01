// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"go.paddockai.dev/paddock"
)

var version = "dev"

type app struct {
	stdin          io.Reader
	stdinTerminal  func() bool
	stdout, stderr io.Writer
	openBrowser    func(url string) error
	headless       func() bool
	sleep          func(ctx context.Context, d time.Duration) error
	hostname       func() (string, error)
	httpClient     *http.Client
	tz             *time.Location
	json           bool
	local          bool
	project        string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &app{stdin: os.Stdin, stdinTerminal: func() bool { return isTerminal(os.Stdin) }, stdout: os.Stdout, stderr: os.Stderr,
		openBrowser: openBrowser, sleep: sleep, headless: func() bool { return noDisplay(runtime.GOOS, os.Getenv) }, hostname: os.Hostname}
	os.Exit(a.run(ctx, os.Args[1:]))
}

func commands() []command {
	return slices.Concat(authCommands, projectCommands, initCommands, templateCommands, agentCommands, modelProviderCommands,
		sandboxProviderCommands, configCommands, sessionCommands, eventCommands, questionCommands, usageCommands, sandboxCommands,
		tokenCommands, serverCommands, modelsCommands)
}

const generalHelp = `paddock <command> --help prints that command's usage and flags. On agents create, secret values
come from --secret, then --secret-from-env; a secret is a plain environment variable, or with
--secret-host bound to those hosts. A template version only names the secrets an agent of it must
have.

The credential is the first of PADDOCK_CREDENTIAL and the client credentials file auth login
writes; the base URL the first of PADDOCK_BASE_URL and that file, and one of them must give it.
A command with --project uses a project: the first of --project, PADDOCK_PROJECT, and the default
project of the credentials file, which auth login sets when the credential reaches one project and
projects use sets. With --local, a command reads the local server's credentials file, which server
start writes with its project, in place of the client's; neither command touches the other's file.
auth login runs the device login a deployment serves at its login URL, the first of --url and
PADDOCK_LOGIN_URL, and needs one; it saves the credential and the base URL the deployment returns. A
deployment with no login URL gives its credential and base URL to put in PADDOCK_CREDENTIAL and
PADDOCK_BASE_URL. It opens no browser with --no-browser, or on Linux with none of DISPLAY,
WAYLAND_DISPLAY, and BROWSER set.
`

type client struct {
	*paddock.Client
	using inUse
}

func (a *app) client() (*client, error) {
	u, err := a.lookup()
	if err != nil {
		return nil, err
	}
	return a.clientOf(u)
}

func (a *app) clientOf(u inUse) (*client, error) {
	c, err := paddock.NewClient(paddock.Options{Credential: u.credential.value, BaseURL: u.baseURL.value, HTTPClient: a.httpClient, Client: "cli/" + version})
	if err != nil {
		return nil, err
	}
	return &client{c, u}, nil
}

type usageError string

func (e usageError) Error() string { return string(e) }

type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

var errNoProject = errors.New("no project: pass --project PROJECT, set PADDOCK_PROJECT, or choose a default with paddock projects use PROJECT; paddock projects list shows them")

func (a *app) printError(err error) {
	var apiErr *paddock.APIError
	body := struct {
		Code      *paddock.ErrorCode `json:"code,omitempty"`
		Details   map[string]any     `json:"details,omitempty"`
		Message   string             `json:"message"`
		Reason    string             `json:"reason,omitempty"`
		RequestID string             `json:"requestId,omitempty"`
	}{Message: err.Error()}
	if errors.As(err, &apiErr) {
		body.Code, body.Message, body.Reason, body.RequestID = &apiErr.Code, apiErr.Message, apiErr.Reason, apiErr.RequestID
		details, _ := json.Marshal(apiErr.Details)
		_ = json.Unmarshal(details, &body.Details)
	}
	if a.json {
		b, _ := json.Marshal(map[string]any{"error": body})
		fmt.Fprintf(a.stderr, "%s\n", b)
		return
	}
	if apiErr == nil {
		fmt.Fprintf(a.stderr, "error: %s\n", strings.TrimPrefix(body.Message, "paddock: "))
		return
	}
	code := string(apiErr.Code)
	if apiErr.Reason != "" {
		code += "(" + apiErr.Reason + ")"
	}
	fmt.Fprintf(a.stderr, "error: %s: %s\n", code, apiErr.Message)
	for _, k := range slices.Sorted(maps.Keys(body.Details)) {
		fmt.Fprintf(a.stderr, "  %s: %v\n", k, body.Details[k])
	}
	if field := apiErr.Details.Field; field != nil && strings.HasPrefix(*field+".", "secrets.") {
		fmt.Fprintln(a.stderr, "  looked in --secret and --secret-from-env")
	}
	if apiErr.RequestID != "" {
		fmt.Fprintf(a.stderr, "  request: %s\n", apiErr.RequestID)
	}
}

func noDisplay(goos string, getenv func(string) string) bool {
	return goos == "linux" && getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == "" && getenv("BROWSER") == ""
}

func openBrowser(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, url)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock/internal/clicreds"
	"github.com/wenfengwang/paddock/internal/localserver"
)

var serverCommands = []command{
	{"server start [--home DIR] [--config FILE] [--json]", "Runs paddock on this machine in the background.", offline, startServer},
	{"server run [--home DIR] [--config FILE] [--install-harnesses]", "Runs it in the foreground.", offline, func(c *call) error {
		return localserver.Run(c.ctx, localserver.Options{Home: c.value("home"), Config: c.value("config"), InstallHarnesses: c.on("install-harnesses"),
			Getenv: os.Getenv, Stdout: c.stdout})
	}},
	{"server stop [--home DIR] [--yes]", "", offline, func(c *call) error {
		_, err := stopServer(c)
		return err
	}},
	{"server restart [--home DIR] [--config FILE] [--yes] [--json]", "Stops it and starts it again, which applies a changed file.", offline,
		func(c *call) error {
			if stopped, err := stopServer(c); err != nil || !stopped {
				return err
			}
			return startServer(c)
		}},
	{"server status [--home DIR] [--config FILE] [--json]", "", offline, serverStatus},
}

func startServer(c *call) error {
	path, err := credentialsPath("server")
	if err != nil {
		return err
	}
	res, err := localserver.Start(c.ctx, localserver.StartOptions{Home: c.value("home"), Config: c.value("config"), Getenv: os.Getenv, CredentialsFile: path,
		SaveCredentials: func(credential, project, baseURL string) error {
			return writeCredentials(path, clicreds.Credentials{Credential: credential, BaseURL: baseURL, Project: project})
		}})
	if err != nil {
		return err
	}
	if c.json {
		return c.printJSON(res)
	}
	w := c.stdout
	if res.AlreadyRunning {
		fmt.Fprintln(w, "Paddock was already running on this home")
	}
	harnesses := "none installed"
	if len(res.Harnesses) > 0 {
		var names []string
		for _, h := range res.Harnesses {
			names = append(names, h.CLI+" "+h.Version)
		}
		harnesses = strings.Join(names, ", ") + " in " + localserver.Home{Dir: res.Home}.Harnesses()
	}
	fmt.Fprintf(w, "PostgreSQL  %s\nHarnesses   %s\n", res.Postgres, harnesses)
	c.printWarnings(res.Warnings, res.ConfigChanged)
	fmt.Fprintf(w, "Paddock is running at %s (%s)\nConfig:  %s\n", res.BaseURL, modeLine(res.Sandbox), res.ConfigFile)
	if res.NewSecret != "" {
		fmt.Fprintf(w, "Deployment secret: %s\n", res.NewSecret)
		fmt.Fprintf(w, "  generated now; give it to a server SDK as its credential. It is keys.deployment_secret in %s\n", res.ConfigFile)
	}
	fmt.Fprintf(w, "Credential: the deployment secret, saved with the base URL to %s\n", res.CredentialsFile)
	fmt.Fprintf(w, "Agents:  %s\nLogs:    %s\n", res.Agents, res.LogFile)
	return nil
}

func (a *app) printWarnings(warnings []string, changed bool) {
	for _, warning := range warnings {
		fmt.Fprintf(a.stdout, "warning: %s\n", warning)
	}
	if changed {
		fmt.Fprintln(a.stdout, "The configuration file has changed since the server started; paddock server restart applies it")
	}
}

func stopServer(c *call) (bool, error) {
	home := c.value("home")
	st, err := localserver.GetStatus(home, "")
	if err != nil {
		return false, err
	}
	agents := 0
	if st.Running {
		if agents, err = localserver.RunningAgents(home); err != nil {
			return false, err
		}
		if !c.on("yes") {
			if c.stdinTerminal == nil || !c.stdinTerminal() {
				return false, errors.New("paddock server stop also stops every running agent, interrupting its turns, and asks first; standard input is not a terminal, so pass --yes to stop without asking")
			}
			fmt.Fprintf(c.stdout, "Stop the paddock server and %d running %s? [y/N] ", agents, plural(agents, "agent", "agents"))
			line, _ := bufio.NewReader(c.stdin).ReadString('\n')
			if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
				fmt.Fprintln(c.stdout, "Not stopped")
				return false, nil
			}
		}
		err = localserver.Stop(c.ctx, home, os.Getenv)
	}
	if !st.Running || errors.Is(err, localserver.ErrNotRunning) {
		fmt.Fprintln(c.stdout, "No paddock server is running")
		return true, nil
	}
	if err != nil {
		return false, err
	}
	fmt.Fprintf(c.stdout, "Paddock server stopped, with %d %s\n", agents, plural(agents, "agent", "agents"))
	return true, nil
}

func serverStatus(c *call) error {
	st, err := localserver.GetStatus(c.value("home"), c.value("config"))
	if err != nil {
		return err
	}
	if c.json {
		return c.printJSON(st)
	}
	w, server, postgres := c.stdout, "not running", "not running"
	if st.Running {
		server = fmt.Sprintf("running, pid %d, at %s", st.PID, st.BaseURL)
	}
	if st.Postgres {
		postgres = "running"
	}
	fmt.Fprintf(w, "Server      %s\nPostgreSQL  %s\n", server, postgres)
	if len(st.Harnesses) == 0 {
		fmt.Fprintln(w, "Harnesses   none installed")
	}
	for _, name := range slices.Sorted(maps.Keys(st.Harnesses)) {
		fmt.Fprintf(w, "Harness     %s %s\n", name, st.Harnesses[name])
	}
	fmt.Fprintf(w, "Home        %s\nConfig      %s\n", st.Home, st.ConfigFile)
	c.printWarnings(st.Warnings, st.ConfigChanged)
	return nil
}

func modeLine(kind string) string {
	if kind == "" || kind == "local" {
		return "local mode: agents run on this machine, not in sandboxes"
	}
	return "agents run in " + kind + " sandboxes"
}

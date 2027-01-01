// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/clicreds"
	"go.paddockai.dev/paddock"
)

var authCommands = []command{
	{"auth login --url URL [--no-browser]", "Logs in at a deployment's login URL and saves the credential and base URL it issues.", offline, login},
	{"auth status [--json]", "Shows the credential, base URL and project in use and checks them.", account, status},
	{"auth logout", "Removes the saved client credentials.", offline, logout},
}

var errNoBaseURL = errors.New("no base URL: run paddock auth login --url URL, or set PADDOCK_BASE_URL and PADDOCK_CREDENTIAL")

type setting struct {
	value, source string
}

func from(source, value string) setting {
	if value == "" {
		return setting{}
	}
	return setting{value, source}
}

type inUse struct {
	credential, baseURL, project setting
	path, fileProject            string
}

func credentialsPath(of string) (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find the credentials directory: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "paddock", of, "credentials"), nil
}

func readCredentials(path string, local bool) (c clicreds.Credentials, err error) {
	fix := "run paddock auth login to replace it or paddock auth logout to remove it"
	if local {
		fix = "run paddock server start to replace it"
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if local {
			return c, fmt.Errorf("--local needs the local server's credentials in %s; run paddock server start", path)
		}
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("read %s: %w; %s", path, err, fix)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return clicreds.Credentials{}, fmt.Errorf("%s is not a credentials file: %w; %s", path, err, fix)
	}
	return c, nil
}

func writeCredentials(path string, c clicreds.Credentials) error {
	data, _ := json.MarshalIndent(c, "", "  ")
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = atomicfile.Write(path, bytes.NewReader(append(data, '\n')), 0o600)
	}
	if err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	return nil
}

func (a *app) lookup() (u inUse, err error) {
	of := "client"
	if a.local {
		of = "server"
	}
	if u.path, err = credentialsPath(of); err != nil {
		return u, err
	}
	u.baseURL, u.project = from("env", os.Getenv("PADDOCK_BASE_URL")), from("option", a.project)
	if !a.local || u.baseURL.value != "" {
		u.credential = from("env", os.Getenv("PADDOCK_CREDENTIAL"))
		u.project = cmp.Or(u.project, from("env", os.Getenv("PADDOCK_PROJECT")))
	}
	if u.credential.value == "" {
		var saved clicreds.Credentials
		saved, err = readCredentials(u.path, a.local && u.baseURL.value == "")
		credential, baseURL, project := saved.For(u.baseURL.value)
		u.credential, u.fileProject = from("file", credential), project
		u.baseURL, u.project = cmp.Or(u.baseURL, from("file", baseURL)), cmp.Or(u.project, from("file", project))
	}
	switch {
	case err != nil:
	case a.local && u.credential.value == "":
		err = fmt.Errorf("--local needs the local server's credential, and %s has none for this base URL; run paddock server start", u.path)
	case u.baseURL.value == "" && u.credential.source == "env":
		err = errors.New("PADDOCK_CREDENTIAL is set; also set PADDOCK_BASE_URL")
	case u.baseURL.value == "":
		err = errNoBaseURL
	}
	u.baseURL.value = strings.TrimRight(u.baseURL.value, "/")
	return u, err
}

func openable(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return false
	}
	here := p.Hostname() == "localhost" || p.Hostname() == "127.0.0.1" || p.Hostname() == "::1"
	return p.Scheme == "https" || p.Scheme == "http" && here
}

type issuedCredential struct {
	Credential string `json:"credential"`
	BaseURL    string `json:"baseUrl"`
}

func (c *call) authorize(at string) (issued issuedCredential, err error) {
	host, err := c.hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	if r := []rune(host); len(r) > 190 {
		host = string(r[:190])
	}
	var code struct {
		DeviceCode string `json:"deviceCode"`
		UserCode   string `json:"userCode"`
		URL        string `json:"verificationUriComplete"`
		ExpiresIn  int    `json:"expiresIn"`
		Interval   int    `json:"interval"`
	}
	if err := c.post(at+"/device/code", map[string]string{"hostname": host}, &code); err != nil {
		return issued, err
	}
	where := "in your browser."
	switch {
	case c.on("no-browser") || c.headless != nil && c.headless():
		where = "in a browser."
	case openable(code.URL) && c.openBrowser(code.URL) == nil:
		where = "in your browser (opened for you)."
	}
	fmt.Fprintf(c.stdout, "Open %s %s\nCheck that the page shows the code %s, then confirm.\nWaiting for approval…\n", code.URL, where, code.UserCode)

	interval := time.Duration(max(code.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(code.ExpiresIn) * time.Second)
	for {
		if err := c.sleep(c.ctx, interval); err != nil {
			return issued, fmt.Errorf("login: %w", err)
		}
		err := c.post(at+"/device/token", map[string]string{"deviceCode": code.DeviceCode}, &issued)
		var refused *paddock.APIError
		if !errors.As(err, &refused) {
			return issued, err
		}
		switch refused.Reason {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "expired_token":
			return issued, errors.New("the login code expired or was already used; run paddock auth login again")
		default:
			return issued, err
		}
		if time.Now().After(deadline) {
			return issued, errors.New("the login code expired; run paddock auth login again")
		}
	}
}

func login(c *call) error {
	at := cmp.Or(c.value("url"), os.Getenv("PADDOCK_LOGIN_URL"))
	if at == "" {
		return usageError("auth login needs the deployment's login URL: pass --url or set PADDOCK_LOGIN_URL; a deployment without one gives its credential in PADDOCK_CREDENTIAL")
	}
	at = strings.TrimRight(at, "/")
	path, err := credentialsPath("client")
	if err != nil {
		return err
	}
	issued, err := c.authorize(at)
	if err != nil {
		return err
	}
	if issued.Credential == "" || issued.BaseURL == "" {
		return fmt.Errorf("%s/device/token returned no credential or no baseUrl, so %s is unchanged", at, path)
	}
	baseURL := strings.TrimRight(issued.BaseURL, "/")
	if c.client, err = c.clientOf(inUse{credential: setting{value: issued.Credential}, baseURL: setting{value: baseURL}}); err != nil {
		return fmt.Errorf("%s/device/token returned baseUrl %q, so %s is unchanged: %w", at, issued.BaseURL, path, err)
	}
	projects, err := c.reached()
	if err != nil {
		return fmt.Errorf("the new credential was not accepted, so %s is unchanged: %w", path, err)
	}
	creds := clicreds.Credentials{Credential: issued.Credential, BaseURL: baseURL}
	if len(projects) == 1 {
		creds.Project = projects[0].ID
	}
	if err := writeCredentials(path, creds); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Logged in to %s.\n", baseURL)
	switch len(projects) {
	case 0:
		fmt.Fprintln(c.stdout, "The credential reaches no project, so no default project is set.")
	case 1:
		fmt.Fprintf(c.stdout, "Default project: %s (%s).\n", projects[0].ID, projects[0].Name)
	default:
		fmt.Fprintf(c.stdout, "The credential reaches %d projects, so no default project is set; choose one with paddock projects use PROJECT:\n", len(projects))
		showProjects(c, listed(projects, ""))
	}
	fmt.Fprintf(c.stdout, "Credentials saved to %s.\n", path)
	return nil
}

func (c *call) post(url string, in map[string]string, out any) error {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Paddock-Client", "cli/"+version)
	hc := c.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("reach %s: %w", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read %s: %w", url, err)
	}
	if resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s: %w", url, err)
		}
		return nil
	}
	var refused paddock.ErrorResponse
	_ = json.Unmarshal(data, &refused)
	e := &paddock.APIError{Status: resp.StatusCode, Code: refused.Error.Code, Message: refused.Error.Message, Retryable: refused.Error.Retryable,
		Details: refused.Error.Details, RequestID: resp.Header.Get("Request-Id")}
	if refused.Error.Reason != nil {
		e.Reason = *refused.Error.Reason
	}
	if e.Code == "" {
		e.Code, e.Message = paddock.ErrorCodeInternal, fmt.Sprintf("HTTP %d from %s", resp.StatusCode, url)
	}
	return e
}

func status(c *call) error {
	u, err := c.lookup()
	if errors.Is(err, errNoBaseURL) {
		if c.json {
			return c.printJSON(map[string]any{"loggedIn": false})
		}
		fmt.Fprintln(c.stdout, "Not logged in: run paddock auth login --url URL, or set PADDOCK_BASE_URL and PADDOCK_CREDENTIAL.")
		return nil
	}
	if err != nil {
		return err
	}
	if c.client, err = c.clientOf(u); err != nil {
		return err
	}
	_, checkErr := c.Projects.ListPage(c.ctx, paddock.ListOptions{Limit: 1})
	u.credential.value = maskCredential(u.credential.value)
	if c.json {
		return cmp.Or(c.printJSON(map[string]any{
			"baseUrl": u.baseURL.value, "baseUrlSource": u.baseURL.source,
			"credential": u.credential.value, "credentialSource": u.credential.source,
			"project": u.project.value, "projectSource": u.project.source, "valid": checkErr == nil, "loggedIn": true,
		}), checkErr)
	}
	field := func(name, env string, s setting) {
		text := "none"
		if s.source == "env" {
			text = fmt.Sprintf("%s  (%s)", s.value, env)
		} else if s.source == "file" {
			text = fmt.Sprintf("%s  (credentials file %s)", s.value, u.path)
		}
		fmt.Fprintf(c.stdout, "%-12s%s\n", name, text)
	}
	field("Base URL", "PADDOCK_BASE_URL", u.baseURL)
	field("Credential", "PADDOCK_CREDENTIAL", u.credential)
	field("Project", "PADDOCK_PROJECT", u.project)
	state := "valid"
	if checkErr != nil {
		state = "not accepted"
	}
	fmt.Fprintf(c.stdout, "Status      %s\n", state)
	return checkErr
}

func logout(c *call) error {
	path, err := credentialsPath("client")
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(c.stdout, "Not logged in: %s does not exist.\n", path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	fmt.Fprintf(c.stdout, "Removed %s.\n", path)
	return nil
}

func maskCredential(c string) string {
	switch {
	case c == "":
		return ""
	case len(c) < 20:
		return "****"
	}
	return c[:4] + "…" + c[len(c)-4:]
}

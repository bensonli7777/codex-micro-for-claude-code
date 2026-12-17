// Package claude asks Claude's servers about the Claude Code sessions of the
// Claude login on this computer, the one Claude Code keeps in the macOS
// Keychain or in its credentials file, and answers their questions. Claude
// Code renews that login, when this package asks it to as well; this package
// only reads it, and sends it nowhere but to Claude's servers.
//
// The servers' session list is what claude.ai and the Claude app show. It is
// not a published API, so it may change under this package.
package claude

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Session is a Claude Code session as the servers list it.
type Session struct {
	ID               string   `json:"id"`
	Title            string   `json:"title"`
	Status           string   `json:"status"`            // active, archived
	ConnectionStatus string   `json:"connection_status"` // connected, disconnected
	WorkerStatus     string   `json:"worker_status"`     // running, idle, requires_action
	ForegroundActive *bool    `json:"foreground_active"` // whether a turn runs, as opposed to background work alone
	StatusBucket     string   `json:"status_bucket"`     // working, blocked, review_ready, completed, failed
	Unread           bool     `json:"unread"`            // finished, with an answer not yet looked at
	EnvironmentKind  string   `json:"environment_kind"`  // bridge for Remote Control
	EnvironmentID    string   `json:"environment_id"`    // the computer and folder it runs in
	LastEventAt      string   `json:"last_event_at"`     // moves as it asks you something new, not as it works
	Tags             []string `json:"tags"`
}

// Ask is an AskUserQuestion call a session waits on you to answer.
type Ask struct {
	RequestID string          // the control_request asking it, which an answer names
	ToolUseID string          // the call's
	Input     json.RawMessage // the call's input, which an answer carries back as it came
	Questions []Question
}

// Question is one question of an AskUserQuestion call, with its options.
type Question struct {
	Text    string
	Options []string // the options' labels, in order
	Multi   bool     // several may be picked
}

// IsLive reports whether a session is open somewhere now.
func (s Session) IsLive() bool {
	return s.Status == "active" && s.ConnectionStatus == "connected"
}

var (
	// ErrNoLogin is returned when this computer has no Claude login to read.
	ErrNoLogin = errors.New("no Claude login found on this computer")
	// ErrExpired is returned once the login has expired and Claude Code has
	// not renewed it.
	ErrExpired = errors.New("the Claude login on this computer has expired; Claude Code renews it")
	// ErrNotFound is returned for a session the servers do not know.
	ErrNotFound = errors.New("no such session")
	// errConflict is the servers' 409: what was asked is done already.
	errConflict = errors.New("conflict")
)

// Client asks Claude's servers. Its zero value is not ready: use New.
type Client struct {
	HTTP      *http.Client
	BaseURL   string                 // Claude's API
	UserAgent string                 // sent with each request
	ReadLogin func() ([]byte, error) // Claude Code's stored login, as JSON
	ConfigDir string                 // where Claude Code keeps .claude.json, if not in home
	Home      string
	AppDir    string // the Claude app's own folder, with remote-control-state.json

	ClaudePath string // Claude Code's command, if not found where it usually is
	// RunClaude, if set, runs Claude Code for a renewal in place of the
	// command itself.
	RunClaude func(ctx context.Context, path string, args []string, stdin string) error

	mu      sync.Mutex
	token   string
	expires time.Time
	account account
	stamp   time.Time // .claude.json's modification time when account was read
	served  []string  // Remote Control environments this computer's Claude app serves
}

// account is what .claude.json says of the login and this computer.
type account struct {
	Org     string
	Machine string // this computer's Remote Control id
}

// New makes a client for the login of the user running this program.
func New(version string) *Client {
	home, _ := os.UserHomeDir()
	app, _ := os.UserConfigDir()
	return &Client{
		HTTP:      &http.Client{Timeout: 15 * time.Second},
		BaseURL:   "https://api.anthropic.com",
		UserAgent: "codex-micro/" + version,
		ReadLogin: readLogin,
		ConfigDir: os.Getenv("CLAUDE_CONFIG_DIR"),
		Home:      home,
		AppDir:    filepath.Join(app, "Claude"),
	}
}

// List lists the login's active sessions, the most recently active first.
func (c *Client) List(ctx context.Context, limit int) ([]Session, error) {
	var page struct {
		Data []Session `json:"data"`
	}
	q := url.Values{"limit": {fmt.Sprint(limit)}, "statuses": {"active"}}
	if err := c.get(ctx, "/v1/code/sessions?"+q.Encode(), &page); err != nil {
		return nil, err
	}
	return page.Data, nil
}

// Get fetches one session.
func (c *Client) Get(ctx context.Context, id string) (Session, error) {
	var one struct {
		Session Session `json:"response_shape"`
	}
	err := c.get(ctx, "/v1/code/sessions/"+url.PathEscape(id), &one)
	return one.Session, err
}

// askEvents is how far back Asking looks in a session's events.
const askEvents = 50

// Asking fetches what a session waiting on you asks: its AskUserQuestion
// call still open, or nil when what it waits on is something else. A
// session asks by a control_request event; an answer (control_response) or
// a withdrawal (control_cancel_request) settles it.
func (c *Client) Asking(ctx context.Context, id string) (*Ask, error) {
	q := url.Values{"limit": {fmt.Sprint(askEvents)}, "sort_order": {"desc"}}
	// Only the control events: the conversation's own would crowd them out.
	for _, kind := range []string{"user", "assistant", "system", "result", "stream_event", "rate_limit_event"} {
		q.Add("exclude_types", kind)
	}
	var page struct {
		Data []struct {
			Type    string          `json:"event_type"`
			Payload json.RawMessage `json:"payload"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/v1/code/sessions/"+url.PathEscape(id)+"/events?"+q.Encode(), &page); err != nil {
		return nil, err
	}
	settled := map[string]bool{}
	for _, e := range page.Data { // the newest first
		var p struct {
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype   string          `json:"subtype"`
				ToolName  string          `json:"tool_name"`
				ToolUseID string          `json:"tool_use_id"`
				Input     json.RawMessage `json:"input"`
			} `json:"request"`
			Response struct {
				RequestID string `json:"request_id"`
			} `json:"response"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		switch e.Type {
		case "control_response":
			settled[p.Response.RequestID] = true
		case "control_cancel_request":
			settled[p.RequestID] = true
		case "control_request":
			if p.Request.Subtype != "can_use_tool" || settled[p.RequestID] {
				continue
			}
			questions := askedIn(p.Request.Input)
			if p.Request.ToolName != "AskUserQuestion" || p.RequestID == "" || questions == nil {
				return nil, nil
			}
			return &Ask{RequestID: p.RequestID, ToolUseID: p.Request.ToolUseID, Input: p.Request.Input, Questions: questions}, nil
		}
	}
	return nil, nil
}

// askedIn reads the questions of an AskUserQuestion call's input.
func askedIn(input json.RawMessage) []Question {
	var in struct {
		Questions []struct {
			Question    string `json:"question"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label string `json:"label"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(input, &in) != nil {
		return nil
	}
	var questions []Question
	for _, q := range in.Questions {
		asked := Question{Text: q.Question, Multi: q.MultiSelect}
		for _, o := range q.Options {
			asked.Options = append(asked.Options, o.Label)
		}
		questions = append(questions, asked)
	}
	return questions
}

// Answer answers a session's AskUserQuestion call: answers has the label
// picked for each question, by its text, several labels of a multi-select
// joined by ", ". It is sent as the Claude app sends one, unsigned: a
// session whose policy wants answers from a verified device may drop it.
func (c *Client) Answer(ctx context.Context, id string, ask *Ask, answers map[string]string) error {
	input := map[string]json.RawMessage{}
	if err := json.Unmarshal(ask.Input, &input); err != nil {
		return fmt.Errorf("the question's input: %w", err)
	}
	given, err := json.Marshal(answers)
	if err != nil {
		return err
	}
	input["answers"] = given // the rest as it came, questions included
	return c.respond(ctx, id, ask, map[string]any{"behavior": "allow", "updatedInput": input})
}

// Archive archives a session, as the Claude app does: it stops, and the
// app lists it under Archived, to reopen. One archived already counts.
func (c *Client) Archive(ctx context.Context, id string) error {
	err := c.call(ctx, http.MethodPost, "/v1/code/sessions/"+url.PathEscape(id)+"/archive", []byte("{}"), nil)
	if errors.Is(err, errConflict) {
		return nil // archived already
	}
	return err
}

// Dismiss dismisses a session's AskUserQuestion call, telling Claude why,
// and stops its turn, as dismissing a question here does.
func (c *Client) Dismiss(ctx context.Context, id string, ask *Ask, message string) error {
	return c.respond(ctx, id, ask, map[string]any{"behavior": "deny", "message": message, "interrupt": true})
}

// respond sends a session the control_response to its AskUserQuestion
// call's control_request, with the decision given.
func (c *Client) respond(ctx context.Context, id string, ask *Ask, decision map[string]any) error {
	decision["toolName"], decision["tool_name"], decision["toolUseID"] = "AskUserQuestion", "AskUserQuestion", ask.ToolUseID
	event := map[string]any{"payload": map[string]any{
		"type": "control_response",
		"uuid": newUUID(),
		"response": map[string]any{
			"subtype":    "success",
			"request_id": ask.RequestID,
			"response":   decision,
		},
	}}
	body, err := json.Marshal(map[string]any{"events": []any{event}})
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPost, "/v1/code/sessions/"+url.PathEscape(id)+"/events", body, nil)
}

// newUUID is a random (version 4) UUID, as each event carries.
func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Mine reports whether a session runs on this computer: Claude Code's own
// Remote Control marks it with this computer's id, and the Claude app's runs
// in a folder the app here serves.
func (c *Client) Mine(s Session) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.account.Machine != "" && slices.Contains(s.Tags, "machine-id:"+c.account.Machine) {
		return true
	}
	return s.EnvironmentID != "" && slices.Contains(c.served, s.EnvironmentID)
}

func (c *Client) get(ctx context.Context, path string, v any) error {
	return c.call(ctx, http.MethodGet, path, nil, v)
}

// call sends a request with the login and decodes the answer into v, if
// given. A refusal comes back as an error with the servers' reason.
func (c *Client) call(ctx context.Context, method, path string, body []byte, v any) error {
	for attempt := 0; ; attempt++ {
		token, org, err := c.login(attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "ccr-byoc-2025-07-29")
		req.Header.Set("User-Agent", c.UserAgent)
		if org != "" {
			req.Header.Set("x-organization-uuid", org)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			// Perhaps renewed meanwhile: read the login again.
			resp.Body.Close()
			continue
		case resp.StatusCode == http.StatusNotFound:
			resp.Body.Close()
			return ErrNotFound
		case resp.StatusCode == http.StatusConflict:
			defer resp.Body.Close()
			return fmt.Errorf("%w: %w", errConflict, refusal(resp))
		case resp.StatusCode < 200 || resp.StatusCode > 299:
			defer resp.Body.Close()
			return refusal(resp)
		}
		defer resp.Body.Close()
		if v == nil {
			return nil
		}
		return json.NewDecoder(resp.Body).Decode(v)
	}
}

// refusal is the error for a request the servers refused, with the reason
// they give, such as untrusted_device.
func refusal(resp *http.Response) error {
	var answer struct {
		Error struct {
			Message  string `json:"message"`
			Resource string `json:"resource"`
			Details  struct {
				Code string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer)
	reason := ""
	if m := answer.Error.Message; m != "" {
		reason += ": " + m
	}
	if code := cmp.Or(answer.Error.Details.Code, answer.Error.Resource); code != "" {
		reason += " (" + code + ")"
	}
	return fmt.Errorf("Claude's servers answered %s%s", resp.Status, reason)
}

// login is the login's token and organization, read again when asked to or
// when the token has run out.
func (c *Client) login(fresh bool) (token, org string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readAccount()
	if fresh || c.token == "" || time.Until(c.expires) < time.Minute {
		raw, err := c.ReadLogin()
		if err != nil {
			return "", "", ErrNoLogin
		}
		var stored struct {
			OAuth struct {
				AccessToken string `json:"accessToken"`
				ExpiresAt   int64  `json:"expiresAt"` // milliseconds
			} `json:"claudeAiOauth"`
		}
		if json.Unmarshal(raw, &stored) != nil || stored.OAuth.AccessToken == "" {
			return "", "", ErrNoLogin
		}
		c.token, c.expires = stored.OAuth.AccessToken, time.UnixMilli(stored.OAuth.ExpiresAt)
	}
	if !c.expires.IsZero() && time.Now().After(c.expires) {
		return "", "", ErrExpired
	}
	return c.token, c.account.Org, nil
}

// readAccount rereads .claude.json, a large file, only once it has changed,
// and the folders the Claude app serves each time. The caller holds c.mu.
func (c *Client) readAccount() {
	path := filepath.Join(c.Home, ".claude.json")
	if c.ConfigDir != "" {
		path = filepath.Join(c.ConfigDir, ".claude.json")
	}
	if info, err := os.Stat(path); err == nil && !info.ModTime().Equal(c.stamp) {
		var file struct {
			OAuth struct {
				Org string `json:"organizationUuid"`
			} `json:"oauthAccount"`
			Machine string `json:"remoteControlMachineId"`
		}
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &file) == nil {
			c.account, c.stamp = account{Org: file.OAuth.Org, Machine: file.Machine}, info.ModTime()
		}
	}

	c.served = nil
	var state struct {
		Identities map[string]struct {
			Folders map[string]struct {
				Environment string `json:"environmentId"`
			} `json:"folders"`
		} `json:"identities"`
	}
	data, err := os.ReadFile(filepath.Join(c.AppDir, "remote-control-state.json"))
	if err == nil && json.Unmarshal(data, &state) == nil {
		for _, identity := range state.Identities {
			for _, folder := range identity.Folders {
				if folder.Environment != "" {
					c.served = append(c.served, folder.Environment)
				}
			}
		}
	}
}

// A renewal is a way to have Claude Code renew an expired login, the
// cheapest first.
type renewal struct {
	name  string
	args  []string
	stdin string
	wait  time.Duration
}

var renewals = []renewal{
	// Sends nothing to a model. Whether it renews the login is not known.
	{name: "claude auth status", args: []string{"auth", "status", "--json"}, wait: 30 * time.Second},
	// Claude Code renews the login before each request it sends: this sends
	// one word to its smallest model, with no hooks, MCP servers, tools or
	// skills, and keeps nothing of it.
	{name: "claude -p", args: []string{"-p", "--model", "haiku", "--no-session-persistence",
		"--strict-mcp-config", "--disable-slash-commands", "--settings", `{"disableAllHooks":true}`,
		"--tools", ""}, stdin: "ok", wait: 90 * time.Second},
}

// Renew has Claude Code renew the login once it has expired, as this package
// leaves to it: first by the renewal that sends nothing to a model, and if
// that leaves it expired, by one short prompt. It reports which renewed it,
// or nothing if it needed no renewal.
func (c *Client) Renew(ctx context.Context) (string, error) {
	if _, _, err := c.login(true); !errors.Is(err, ErrExpired) {
		return "", err
	}
	path, err := c.claudePath()
	if err != nil {
		return "", err
	}
	var failed []string
	for _, r := range renewals {
		if err := c.run(ctx, path, r); err != nil {
			failed = append(failed, r.name+": "+err.Error())
		}
		if _, _, err := c.login(true); !errors.Is(err, ErrExpired) {
			return r.name, err
		}
		if ctx.Err() != nil {
			break
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("the login is still expired (%s)", strings.Join(failed, "; "))
	}
	return "", errors.New("the login is still expired")
}

// run runs Claude Code for a renewal, in a plain environment: the daemon's
// own comes from a Claude Code session, whose settings would have it use
// that session's login, or none it can renew.
func (c *Client) run(ctx context.Context, path string, r renewal) error {
	if c.RunClaude != nil {
		return c.RunClaude(ctx, path, r.args, r.stdin)
	}
	ctx, cancel := context.WithTimeout(ctx, r.wait)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, r.args...)
	cmd.Env = plainEnv(os.Environ(), c.ConfigDir)
	cmd.Dir = os.TempDir() // no project's settings or CLAUDE.md
	cmd.Stdin = strings.NewReader(r.stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr // the answer, on stdout, is not kept
	if err := cmd.Run(); err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			return fmt.Errorf("%w: %.200s", err, line)
		}
		return err
	}
	return nil
}

// plainEnv keeps of env what any program needs and the proxy settings,
// dropping Claude Code's own settings and any key or token in them, and
// names Claude Code's folder if it is not the usual one.
func plainEnv(env []string, configDir string) []string {
	keep := map[string]bool{
		"HOME": true, "USER": true, "LOGNAME": true, "PATH": true, "SHELL": true, "TMPDIR": true,
		"LANG": true, "__CF_USER_TEXT_ENCODING": true,
		"HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
		"https_proxy": true, "http_proxy": true, "no_proxy": true, "all_proxy": true,
		"NODE_EXTRA_CA_CERTS": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
		// Windows
		"USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true, "PROGRAMDATA": true,
		"SYSTEMROOT": true, "SystemRoot": true, "WINDIR": true, "windir": true, "COMSPEC": true,
		"ComSpec": true, "PATHEXT": true, "TEMP": true, "TMP": true, "Path": true,
	}
	var plain []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if keep[name] || strings.HasPrefix(name, "LC_") {
			plain = append(plain, kv)
		}
	}
	if configDir != "" {
		plain = append(plain, "CLAUDE_CONFIG_DIR="+configDir)
	}
	return plain
}

// claudePath finds Claude Code's command: on the PATH, else where its
// installers put it.
func (c *Client) claudePath() (string, error) {
	if c.ClaudePath != "" {
		return c.ClaudePath, nil
	}
	if path, err := exec.LookPath("claude"); err == nil {
		return path, nil
	}
	name := "claude"
	if runtime.GOOS == "windows" {
		name = "claude.exe"
	}
	for _, dir := range []string{
		filepath.Join(c.Home, ".local", "bin"),
		filepath.Join(c.Home, ".claude", "local"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
	} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return "", errors.New("Claude Code's claude command was not found")
}

// readLogin reads the login Claude Code stores: in the macOS Keychain, else
// in its credentials file.
func readLogin() ([]byte, error) {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
		if err == nil {
			return []byte(strings.TrimSpace(string(out))), nil
		}
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	return os.ReadFile(filepath.Join(dir, ".credentials.json"))
}

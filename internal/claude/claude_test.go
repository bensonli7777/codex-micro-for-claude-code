package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fake is Claude's servers, answering for one token.
func fake(t *testing.T, token string) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/code/sessions", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("x-organization-uuid") != "org-1" || r.URL.Query().Get("statuses") != "active" {
			t.Errorf("request lacks the organization or filter: %v %v", r.Header, r.URL)
		}
		fmt.Fprint(w, `{"data":[
			{"id":"cse_a","title":"A","status":"active","connection_status":"connected","worker_status":"running","foreground_active":false,"status_bucket":"working","environment_kind":"bridge","environment_id":"env_win","tags":["remote-control-app"]},
			{"id":"cse_b","title":"B","status":"active","connection_status":"connected","worker_status":"idle","unread":true,"environment_kind":"bridge","environment_id":"","tags":["machine-id:mac-1"]}
		],"next_cursor":"x"}`)
	})
	mux.HandleFunc("GET /v1/code/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.PathValue("id") != "cse_a" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"response_shape":{"id":"cse_a","status":"active","connection_status":"connected","worker_status":"requires_action"}}`)
	})
	// Each session's control events, the newest first, as the servers keep
	// them for a Remote Control session.
	events := map[string]string{
		"cse_ask": `[
			{"event_type":"control_response","source":"worker","payload":{"type":"control_response","response":{"subtype":"success","request_id":"ctx-1","response":{}}}},
			{"event_type":"control_request","source":"client","payload":{"type":"control_request","request_id":"ctx-1","request":{"subtype":"get_context_usage"}}},
			{"event_type":"control_request","source":"worker","payload":{"type":"control_request","request_id":"q-2","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","requires_user_interaction":true,"tool_use_id":"toolu_2","input":{"questions":[
				{"question":"Which?","header":"Pick","multiSelect":true,"options":[{"label":"A","description":""},{"label":"B","description":""},{"label":"C","description":""}]},
				{"question":"And?","header":"Then","multiSelect":false,"options":[{"label":"Yes","description":""},{"label":"No","description":""}]}]}}}},
			{"event_type":"control_response","source":"client","payload":{"type":"control_response","response":{"subtype":"success","request_id":"q-1","response":{"behavior":"allow"}}}},
			{"event_type":"control_request","source":"worker","payload":{"type":"control_request","request_id":"q-1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[
				{"question":"Old?","multiSelect":false,"options":[{"label":"1"},{"label":"2"},{"label":"3"},{"label":"4"}]}]}}}}]`,
		"cse_bash": `[
			{"event_type":"control_request","source":"worker","payload":{"type":"control_request","request_id":"b-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls","questions":"none"}}}},
			{"event_type":"control_request","source":"worker","payload":{"type":"control_request","request_id":"q-0","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[
				{"question":"Older?","options":[{"label":"A"},{"label":"B"}]}]}}}}]`,
		"cse_withdrawn": `[
			{"event_type":"control_cancel_request","source":"worker","payload":{"type":"control_cancel_request","request_id":"q-3"}},
			{"event_type":"control_request","source":"worker","payload":{"type":"control_request","request_id":"q-3","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[
				{"question":"Gone?","options":[{"label":"A"},{"label":"B"}]}]}}}}]`,
	}
	mux.HandleFunc("GET /v1/code/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("sort_order") != "desc" || !slices.Contains(q["exclude_types"], "assistant") {
			t.Errorf("events asked for oldest first, or with the conversation: %v", r.URL)
		}
		page, ok := events[r.PathValue("id")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":%s,"resume_cursor":"9"}`, page)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &calls
}

func newClient(t *testing.T, server *httptest.Server, login *string) *Client {
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, ".claude.json"),
		[]byte(`{"oauthAccount":{"organizationUuid":"org-1"},"remoteControlMachineId":"mac-1"}`), 0o600)
	app := t.TempDir()
	os.WriteFile(filepath.Join(app, "remote-control-state.json"),
		[]byte(`{"identities":{"x":{"folders":{"/src":{"environmentId":"env_mac"}}}}}`), 0o600)
	c := New("1.0.0")
	c.BaseURL, c.Home, c.ConfigDir, c.AppDir = server.URL, home, "", app
	c.ReadLogin = func() ([]byte, error) {
		if *login == "" {
			return nil, os.ErrNotExist
		}
		return []byte(*login), nil
	}
	return c
}

func login(token string, expires time.Time) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, token, expires.UnixMilli())
}

func TestListReadsTheSessionsAndTellsWhichAreThisComputers(t *testing.T) {
	server, _ := fake(t, "tok")
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)

	sessions, err := c.List(context.Background(), 20)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("List = %v, %v", sessions, err)
	}
	a, b := sessions[0], sessions[1]
	if a.ID != "cse_a" || a.WorkerStatus != "running" || !a.IsLive() || c.Mine(a) {
		t.Errorf("first: %+v, mine %v", a, c.Mine(a))
	}
	if !b.Unread || !c.Mine(b) {
		t.Errorf("second should be this computer's and unread: %+v", b)
	}
	// Running with no turn in the foreground: busy in the background.
	if a.ForegroundActive == nil || *a.ForegroundActive || a.StatusBucket != "working" || b.ForegroundActive != nil {
		t.Errorf("foreground: first %v %q, second %v", a.ForegroundActive, a.StatusBucket, b.ForegroundActive)
	}
	if !c.Mine(Session{EnvironmentID: "env_mac"}) {
		t.Error("a session in a folder the Claude app here serves is this computer's")
	}
}

func TestGetUnwrapsOneSession(t *testing.T) {
	server, _ := fake(t, "tok")
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)

	s, err := c.Get(context.Background(), "cse_a")
	if err != nil || s.ID != "cse_a" || s.WorkerStatus != "requires_action" {
		t.Fatalf("Get = %+v, %v", s, err)
	}
	if _, err := c.Get(context.Background(), "cse_gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get of an unknown session = %v", err)
	}
}

func TestAskingReadsTheQuestionStillOpen(t *testing.T) {
	server, _ := fake(t, "tok")
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)
	ctx := context.Background()

	ask, err := c.Asking(ctx, "cse_ask")
	if err != nil || ask == nil || len(ask.Questions) != 2 {
		t.Fatalf("Asking = %+v, %v", ask, err)
	}
	if ask.RequestID != "q-2" || ask.ToolUseID != "toolu_2" || !strings.HasPrefix(string(ask.Input), `{"questions":[`) {
		t.Errorf("the call: %q %q %s", ask.RequestID, ask.ToolUseID, ask.Input)
	}
	if q := ask.Questions[0]; q.Text != "Which?" || !q.Multi || !slices.Equal(q.Options, []string{"A", "B", "C"}) {
		t.Errorf("first question: %+v", q)
	}
	if q := ask.Questions[1]; q.Multi || len(q.Options) != 2 {
		t.Errorf("second question: %+v", q)
	}

	// Waiting on another kind of prompt, or on a question withdrawn: none.
	for _, id := range []string{"cse_bash", "cse_withdrawn"} {
		if ask, err := c.Asking(ctx, id); err != nil || ask != nil {
			t.Errorf("%s: Asking = %+v, %v", id, ask, err)
		}
	}
	if _, err := c.Asking(ctx, "cse_gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Asking of an unknown session = %v", err)
	}
}

// posted is Claude's servers taking events: what each POST carried, and its
// headers. refuse, when set, is the answer to send instead.
type posted struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
	refuse  string
}

func poster(t *testing.T) (*httptest.Server, *posted) {
	got := &posted{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/code/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		got.mu.Lock()
		defer got.mu.Unlock()
		if got.refuse != "" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, got.refuse)
			return
		}
		if r.PathValue("id") != "cse_ask" {
			t.Errorf("posted to %s", r.URL)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		got.bodies, got.headers = append(got.bodies, body), append(got.headers, r.Header.Clone())
		fmt.Fprint(w, `{"results":[{"event_id":"e1","sequence_num":"7"}]}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, got
}

// theAsk is an AskUserQuestion call as Asking reads it.
var theAsk = &Ask{
	RequestID: "req-1",
	ToolUseID: "toolu_1",
	Input:     json.RawMessage(`{"questions":[{"question":"Which?","header":"Pick","multiSelect":true,"options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}],"metadata":{"source":"x"}}`),
	Questions: []Question{{Text: "Which?", Options: []string{"A", "B"}, Multi: true}},
}

var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// payload is the one event a POST carried.
func payload(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	events, _ := body["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events = %v", body)
	}
	p, _ := events[0].(map[string]any)["payload"].(map[string]any)
	return p
}

func TestAnswerSendsTheControlResponseTheAppSends(t *testing.T) {
	server, got := poster(t)
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)
	if err := c.Answer(context.Background(), "cse_ask", theAsk, map[string]string{"Which?": "A, B"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Answer(context.Background(), "cse_ask", theAsk, map[string]string{"Which?": "B"}); err != nil {
		t.Fatal(err)
	}

	got.mu.Lock()
	defer got.mu.Unlock()
	h := got.headers[0]
	if h.Get("Authorization") != "Bearer tok" || h.Get("x-organization-uuid") != "org-1" ||
		h.Get("anthropic-beta") != "ccr-byoc-2025-07-29" || h.Get("Content-Type") != "application/json" {
		t.Errorf("headers: %v", h)
	}
	p := payload(t, got.bodies[0])
	if p["type"] != "control_response" || !uuidShape.MatchString(fmt.Sprint(p["uuid"])) {
		t.Errorf("payload: %v", p)
	}
	if again := payload(t, got.bodies[1]); again["uuid"] == p["uuid"] {
		t.Error("two events share a uuid")
	}
	outer := p["response"].(map[string]any)
	if outer["subtype"] != "success" || outer["request_id"] != "req-1" {
		t.Errorf("response: %v", outer)
	}
	inner := outer["response"].(map[string]any)
	if inner["behavior"] != "allow" || inner["toolName"] != "AskUserQuestion" || inner["tool_name"] != "AskUserQuestion" ||
		inner["toolUseID"] != "toolu_1" {
		t.Errorf("decision: %v", inner)
	}
	// The input as it came, with the answers.
	updated, _ := json.Marshal(inner["updatedInput"])
	want := `{"answers":{"Which?":"A, B"},"metadata":{"source":"x"},"questions":[{"header":"Pick","multiSelect":true,"options":[{"description":"a","label":"A"},{"description":"b","label":"B"}],"question":"Which?"}]}`
	if string(updated) != want {
		t.Errorf("updatedInput = %s\nwant %s", updated, want)
	}
}

func TestDismissDeniesTheCallAndStopsTheTurn(t *testing.T) {
	server, got := poster(t)
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)
	if err := c.Dismiss(context.Background(), "cse_ask", theAsk, "Dismissed"); err != nil {
		t.Fatal(err)
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	outer := payload(t, got.bodies[0])["response"].(map[string]any)
	inner := outer["response"].(map[string]any)
	if outer["request_id"] != "req-1" || inner["behavior"] != "deny" || inner["message"] != "Dismissed" ||
		inner["interrupt"] != true || inner["toolUseID"] != "toolu_1" || inner["updatedInput"] != nil {
		t.Errorf("dismissal: %v", outer)
	}
}

func TestARefusedAnswerSaysWhy(t *testing.T) {
	server, got := poster(t)
	got.refuse = `{"type":"error","error":{"type":"permission_error","message":"Device not trusted","details":{"error_code":"untrusted_device"}}}`
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)
	err := c.Answer(context.Background(), "cse_ask", theAsk, map[string]string{"Which?": "A"})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "Device not trusted (untrusted_device)") {
		t.Errorf("refused answer: %v", err)
	}
}

func TestARefusedTokenIsReadAgainOnce(t *testing.T) {
	server, calls := fake(t, "new")
	stored := login("old", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)
	if _, err := c.List(context.Background(), 20); err == nil {
		t.Fatal("an old token should fail")
	}
	if calls.Load() != 2 {
		t.Errorf("asked %d times, want 2 (once more with the login read again)", calls.Load())
	}

	stored = login("new", time.Now().Add(time.Hour)) // Claude Code renewed it
	if _, err := c.List(context.Background(), 20); err != nil {
		t.Errorf("after renewal: %v", err)
	}
}

func TestAnExpiredOrMissingLoginSaysSo(t *testing.T) {
	server, calls := fake(t, "tok")
	stored := login("tok", time.Now().Add(-time.Minute))
	c := newClient(t, server, &stored)
	if _, err := c.List(context.Background(), 20); !errors.Is(err, ErrExpired) {
		t.Errorf("expired: %v", err)
	}
	stored = ""
	if _, err := c.List(context.Background(), 20); !errors.Is(err, ErrNoLogin) {
		t.Errorf("missing: %v", err)
	}
	if calls.Load() != 0 {
		t.Errorf("asked the servers %d times without a good login", calls.Load())
	}
}

func TestArchivePostsToTheSessionAndTakesOneArchivedAlready(t *testing.T) {
	var paths []string
	answers := []int{http.StatusOK, http.StatusConflict, http.StatusForbidden}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/code/sessions/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "{}" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("body %q, content type %q", body, r.Header.Get("Content-Type"))
		}
		paths = append(paths, r.PathValue("id"))
		w.WriteHeader(answers[0])
		answers = answers[1:]
		fmt.Fprint(w, `{"type":"error","error":{"message":"nope"}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	stored := login("tok", time.Now().Add(time.Hour))
	c := newClient(t, server, &stored)

	if err := c.Archive(context.Background(), "cse_a"); err != nil {
		t.Errorf("archived: %v", err)
	}
	if err := c.Archive(context.Background(), "cse_a"); err != nil {
		t.Errorf("archived already (409): %v", err)
	}
	if err := c.Archive(context.Background(), "cse_a"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("refused: %v", err)
	}
	if !slices.Equal(paths, []string{"cse_a", "cse_a", "cse_a"}) {
		t.Errorf("posted for %v", paths)
	}
}

func TestRenewTriesAuthStatusFirstThenOnePrompt(t *testing.T) {
	server, _ := fake(t, "tok")
	stored := login("old", time.Now().Add(-time.Minute))
	c := newClient(t, server, &stored)
	c.ClaudePath = "/x/claude"
	var ran [][]string
	var stdin []string
	renewOn := 1 // the run that renews the login, counting from 0
	c.RunClaude = func(_ context.Context, path string, args []string, in string) error {
		if path != "/x/claude" {
			t.Errorf("ran %q", path)
		}
		ran, stdin = append(ran, args), append(stdin, in)
		if len(ran)-1 == renewOn {
			stored = login("tok", time.Now().Add(8*time.Hour))
		}
		return nil
	}

	how, err := c.Renew(context.Background())
	if err != nil || how != "claude -p" {
		t.Fatalf("Renew = %q, %v", how, err)
	}
	if len(ran) != 2 || !slices.Equal(ran[0], []string{"auth", "status", "--json"}) || ran[1][0] != "-p" || stdin[1] != "ok" {
		t.Fatalf("ran %q with %q", ran, stdin)
	}
	for _, want := range []string{"--no-session-persistence", "--strict-mcp-config", `{"disableAllHooks":true}`} {
		if !slices.Contains(ran[1], want) {
			t.Errorf("the prompt lacks %s: %q", want, ran[1])
		}
	}
	if _, err := c.List(context.Background(), 20); err != nil {
		t.Errorf("after renewal: %v", err)
	}

	// auth status renews it: no prompt is sent.
	stored, ran, renewOn = login("old", time.Now().Add(-time.Minute)), nil, 0
	if how, err := c.Renew(context.Background()); err != nil || how != "claude auth status" || len(ran) != 1 {
		t.Errorf("Renew = %q, %v after %q", how, err, ran)
	}

	// Not expired: nothing runs.
	ran = nil
	if how, err := c.Renew(context.Background()); err != nil || how != "" || len(ran) != 0 {
		t.Errorf("Renew = %q, %v after %q", how, err, ran)
	}
}

func TestRenewSaysWhyTheLoginIsStillExpired(t *testing.T) {
	server, _ := fake(t, "tok")
	stored := login("old", time.Now().Add(-time.Minute))
	c := newClient(t, server, &stored)
	c.ClaudePath = "/x/claude"
	c.RunClaude = func(_ context.Context, _ string, args []string, _ string) error {
		if args[0] == "-p" {
			return errors.New("exit status 1: Not logged in")
		}
		return nil
	}
	_, err := c.Renew(context.Background())
	if err == nil || !strings.Contains(err.Error(), "claude -p: exit status 1: Not logged in") {
		t.Errorf("Renew = %v", err)
	}
}

func TestPlainEnvDropsClaudeCodesOwnSettings(t *testing.T) {
	env := plainEnv([]string{
		"HOME=/h", "PATH=/bin", "LC_ALL=C", "HTTPS_PROXY=http://p",
		"CLAUDE_CODE_SIMPLE=1", "ANTHROPIC_BASE_URL=http://x", "ANTHROPIC_API_KEY=k",
		"CLAUDE_CODE_OAUTH_TOKEN=t", "CLAUDE_CONFIG_DIR=/session", "CODEX_MICRO_APP=1",
	}, "/claude")
	want := []string{"HOME=/h", "PATH=/bin", "LC_ALL=C", "HTTPS_PROXY=http://p", "CLAUDE_CONFIG_DIR=/claude"}
	if !slices.Equal(env, want) {
		t.Errorf("plainEnv = %q", env)
	}
}

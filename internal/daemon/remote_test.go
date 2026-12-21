package daemon

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dustinwdev/codex-micro-for-claude-code/internal/claude"
	"github.com/dustinwdev/codex-micro-for-claude-code/internal/pad"
)

// fakeServers is Claude's servers, listing what a test sets.
type fakeServers struct {
	mu       sync.Mutex
	sessions []claude.Session // listed, most recent first
	more     []claude.Session // known, but past the page
	err      error
	asked    int

	asks     map[string]*claude.Ask // what each session waits on you to answer
	askErr   error
	askedFor int           // how often what a session waits on was asked after
	sent     []sent        // answers and dismissals, as sent
	sendErr  error         // the servers' answer to them
	hold     chan struct{} // when set, a send waits for it to close
	archived []string      // the sessions archived

	renewals int           // how often the login was to be renewed
	renewErr error         // and how that went
	renewing chan struct{} // when set, a renewal waits for it to close
}

// sent is an answer or a dismissal sent to a session.
type sent struct {
	id, requestID string
	answers       map[string]string // nil for a dismissal
}

func (f *fakeServers) List(context.Context, int) ([]claude.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	return slices.Clone(f.sessions), f.err
}

func (f *fakeServers) Get(_ context.Context, id string) (claude.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range append(slices.Clone(f.sessions), f.more...) {
		if s.ID == id {
			return s, nil
		}
	}
	return claude.Session{}, claude.ErrNotFound
}

func (f *fakeServers) Asking(_ context.Context, id string) (*claude.Ask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.askedFor++
	return f.asks[id], f.askErr
}

func (f *fakeServers) Answer(_ context.Context, id string, ask *claude.Ask, answers map[string]string) error {
	return f.send(sent{id, ask.RequestID, answers})
}

func (f *fakeServers) Dismiss(_ context.Context, id string, ask *claude.Ask, _ string) error {
	return f.send(sent{id: id, requestID: ask.RequestID})
}

func (f *fakeServers) send(s sent) error {
	f.mu.Lock()
	f.sent = append(f.sent, s)
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendErr
}

func (f *fakeServers) Archive(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archived = append(f.archived, id)
	return nil
}

func (f *fakeServers) archives() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.archived)
}

func (f *fakeServers) Mine(s claude.Session) bool { return slices.Contains(s.Tags, "mine") }

func (f *fakeServers) Renew(context.Context) (string, error) {
	f.mu.Lock()
	f.renewals++
	hold := f.renewing
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renewErr != nil {
		return "", f.renewErr
	}
	return "claude auth status", nil
}

func (f *fakeServers) renewed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewals
}

// ask has a session wait on you for questions, asked at news; with none,
// on a prompt of another kind.
func (f *fakeServers) ask(id, news string, questions ...claude.Question) claude.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.asks == nil {
		f.asks = map[string]*claude.Ask{}
	}
	f.asks[id] = nil
	if len(questions) > 0 {
		f.asks[id] = &claude.Ask{RequestID: "req-" + news, ToolUseID: "toolu-" + news, Questions: questions}
	}
	s := live(id, "requires_action", false)
	s.LastEventAt = news
	return s
}

func (f *fakeServers) asksMade() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.askedFor
}

func (f *fakeServers) sends() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// choice is a question with n options, A first.
func choice(text string, n int, multi bool) claude.Question {
	q := claude.Question{Text: text, Multi: multi}
	for i := range n {
		q.Options = append(q.Options, string(rune('A'+i)))
	}
	return q
}

func (f *fakeServers) set(sessions ...claude.Session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = sessions
}

func live(id, worker string, unread bool, tags ...string) claude.Session {
	return claude.Session{ID: id, Title: "title " + id, Status: "active", ConnectionStatus: "connected",
		WorkerStatus: worker, Unread: unread, EnvironmentKind: "bridge", Tags: tags}
}

// remoteHarness is a daemon with a pad, asking fake servers about sessions
// on other computers.
func remoteHarness(t *testing.T, configText string) (*harness, *fakeServers) {
	h := newHarness(t, configText)
	servers := &fakeServers{}
	h.daemon.mu.Lock()
	h.daemon.remoteAPI = servers
	h.daemon.device = &pad.Device{}
	h.daemon.mu.Unlock()
	return h, servers
}

func (h *harness) poll() time.Duration {
	failures := 0
	return h.daemon.pollRemote(context.Background(), &failures)
}

func TestSessionsElsewhereTakeFreeKeysAndShowHowTheyStand(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.attach(101, nil) // key 1
	gone := live("cse_gone", "idle", false)
	gone.ConnectionStatus = "disconnected"
	servers.set(
		live("cse_run", "running", false),
		live("cse_here", "running", false, "mine"), // this computer's: the plugin shows it
		live("cse_read", "idle", true),
		gone,
		live("cse_ask", "requires_action", false),
	)

	if wait := h.poll(); wait != remoteBusy {
		t.Errorf("waits %v while sessions show, want %v", wait, remoteBusy)
	}
	keys := h.keys()
	want := map[int]look{0: looks[Idle], 1: looks[Working], 2: looks[Unread], 3: looks[Awaiting], 4: {0, effectOff}, 5: {0, effectOff}}
	for slot, l := range want {
		if keys[slot] != l {
			t.Errorf("key %d shows %v, want %v", slot+1, keys[slot], l)
		}
	}

	// The running one finishes; the asking one is closed.
	servers.set(live("cse_run", "idle", true), live("cse_read", "idle", false))
	if wait := h.poll(); wait != remoteBusy {
		t.Errorf("wait = %v", wait)
	}
	keys = h.keys()
	if keys[1] != looks[Unread] || keys[2] != looks[Idle] || keys[3] != (look{0, effectOff}) {
		t.Errorf("after the news: %v", keys)
	}
}

func TestOneShownThatDropsOffThePageIsAskedAfterAlone(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	quiet := live("cse_quiet", "idle", true)
	servers.set(quiet)
	h.poll()

	servers.mu.Lock()
	servers.sessions, servers.more = nil, []claude.Session{quiet}
	servers.mu.Unlock()
	h.poll()
	if h.keys()[0] != looks[Unread] {
		t.Fatalf("a quiet session lost its key: %v", h.keys())
	}

	servers.mu.Lock()
	servers.more = nil // deleted
	servers.mu.Unlock()
	if wait := h.poll(); wait != remoteQuiet || h.keys()[0] != (look{0, effectOff}) {
		t.Errorf("a deleted session keeps its key: wait %v, %v", wait, h.keys())
	}
}

func TestAnAttachedSessionTakesAKeyFromOneElsewhere(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	var all []claude.Session
	for _, id := range []string{"cse_1", "cse_2", "cse_3", "cse_4", "cse_5", "cse_6"} {
		all = append(all, live(id, "running", false))
	}
	servers.set(all...)
	h.poll()

	three := 2
	c := h.attach(101, &three) // back from a restart, to its key
	if slot := c.next("status")["slot"]; slot != 2.0 {
		t.Fatalf("got slot %v, want its own, 2", slot)
	}
	d := h.attach(102, nil)
	if slot := d.next("status")["slot"]; slot != 0.0 {
		t.Fatalf("got slot %v, want the first, 0", slot)
	}
	h.poll()
	h.daemon.mu.Lock()
	defer h.daemon.mu.Unlock()
	seated := 0
	for _, r := range h.daemon.remotes {
		if r.slot == 0 || r.slot == 2 {
			t.Errorf("%s still on key %d", r.id, r.slot+1)
		}
		if r.slot >= 0 {
			seated++
		}
	}
	if seated != 4 {
		t.Errorf("%d sessions elsewhere keep keys, want 4", seated)
	}
}

func TestTheCodexKeyMovesASessionOntoOneElsewheres(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	a := h.attach(101, nil) // key 1
	h.setState(a, Working)
	servers.set(live("cse_x", "running", false)) // key 2
	h.poll()

	h.daemon.onKey("ACT12", 1)
	h.daemon.onKey("AG01", 1)
	h.daemon.onKey("ACT12", 0)
	h.waitFor(func() bool {
		h.daemon.mu.Lock()
		defer h.daemon.mu.Unlock()
		return h.daemon.remotes["cse_x"].slot == 0
	})
	if keys := h.keys(); keys[0] != looks[Working] || keys[1] != looks[Working] {
		t.Errorf("after swapping: %v", keys)
	}
}

func TestSessionsElsewhereShowOnlyWhenSwitchedOn(t *testing.T) {
	h, servers := remoteHarness(t, "")
	servers.set(live("cse_x", "running", false))
	if wait := h.poll(); wait != remoteOff || servers.asked != 0 || h.keys()[0] != (look{0, effectOff}) {
		t.Errorf("switched off: wait %v, asked %d, %v", wait, servers.asked, h.keys())
	}
}

func TestFailuresKeepTheLastNewsAWhile(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "running", false))
	h.poll()

	servers.mu.Lock()
	servers.err = errors.New("offline")
	servers.mu.Unlock()
	failures := 0
	if wait := h.daemon.pollRemote(context.Background(), &failures); wait != remoteBusy || failures != 1 {
		t.Errorf("wait %v, failures %d", wait, failures)
	}
	if h.keys()[0] != looks[Working] {
		t.Fatalf("one failure cleared the key: %v", h.keys())
	}

	h.daemon.mu.Lock()
	h.daemon.remoteSeen = time.Now().Add(-remoteStale - time.Second)
	h.daemon.mu.Unlock()
	h.daemon.pollRemote(context.Background(), &failures)
	lost := look{looks[Working].color, effectBreath}
	if h.keys()[0] != lost {
		t.Errorf("stale news not breathing: %v", h.keys())
	}

	// Answered again: steady once more, on the same key.
	servers.mu.Lock()
	servers.err = nil
	servers.mu.Unlock()
	h.daemon.pollRemote(context.Background(), &failures)
	if h.keys()[0] != looks[Working] {
		t.Errorf("answered again, still breathing: %v", h.keys())
	}
}

func TestAnExpiredLoginBreathesTheLastNewsUntilRenewed(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "running", false))
	h.poll()

	servers.mu.Lock()
	servers.err = claude.ErrExpired
	servers.mu.Unlock()
	h.daemon.mu.Lock()
	h.daemon.remoteSeen = time.Now().Add(-10 * time.Minute)
	h.daemon.mu.Unlock()
	failures := 0
	if wait := h.daemon.pollRemote(context.Background(), &failures); wait != remoteRenew {
		t.Errorf("wait %v, want %v", wait, remoteRenew)
	}
	if h.keys()[0] != (look{looks[Working].color, effectBreath}) {
		t.Errorf("an expired login, old news: %v", h.keys())
	}
}

// renewDone waits for the renewal under way to end.
func (h *harness) renewDone(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.daemon.mu.Lock()
		renewing := h.daemon.renewing
		h.daemon.mu.Unlock()
		if !renewing {
			return
		}
	}
	t.Fatal("the renewal never ended")
}

func TestAnExpiredLoginIsRenewedOnceTheKeysBreathe(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "running", false))
	h.poll()

	servers.mu.Lock()
	servers.err = claude.ErrExpired
	servers.renewing = make(chan struct{})
	servers.mu.Unlock()
	failures := 0
	h.daemon.pollRemote(context.Background(), &failures)
	if n := servers.renewed(); n != 0 {
		t.Fatalf("renewed %d times before the keys breathe", n)
	}

	h.daemon.mu.Lock()
	h.daemon.remoteSeen = time.Now().Add(-remoteStale - time.Second)
	h.daemon.mu.Unlock()
	h.daemon.pollRemote(context.Background(), &failures)
	h.daemon.pollRemote(context.Background(), &failures) // while it renews
	for deadline := time.Now().Add(2 * time.Second); servers.renewed() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := servers.renewed(); n != 1 {
		t.Fatalf("renewed %d times, want 1", n)
	}
	close(servers.renewing)
	h.renewDone(t)

	// Renewed: the servers answer, and the keys are steady again.
	servers.mu.Lock()
	servers.err = nil
	servers.mu.Unlock()
	h.daemon.pollRemote(context.Background(), &failures)
	if h.keys()[0] != looks[Working] {
		t.Errorf("renewed, still breathing: %v", h.keys())
	}
}

func TestAFailedRenewalIsTriedAgainOnlyLater(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "running", false))
	h.poll()

	servers.mu.Lock()
	servers.err = claude.ErrExpired
	servers.renewErr = errors.New("still expired")
	servers.mu.Unlock()
	h.daemon.mu.Lock()
	h.daemon.remoteSeen = time.Now().Add(-remoteStale - time.Second)
	h.daemon.mu.Unlock()
	failures := 0
	h.daemon.pollRemote(context.Background(), &failures)
	h.renewDone(t)
	h.daemon.pollRemote(context.Background(), &failures)
	h.renewDone(t)
	if n := servers.renewed(); n != 1 {
		t.Fatalf("renewed %d times right after a failure, want 1", n)
	}

	h.daemon.mu.Lock()
	h.daemon.renewTried = time.Now().Add(-renewAgain - time.Second)
	h.daemon.mu.Unlock()
	h.daemon.pollRemote(context.Background(), &failures)
	h.renewDone(t)
	if n := servers.renewed(); n != 2 {
		t.Errorf("renewed %d times once renewAgain passed, want 2", n)
	}
}

func TestOtherFailuresAskNoRenewal(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "running", false))
	h.poll()

	servers.mu.Lock()
	servers.err = errors.New("offline")
	servers.mu.Unlock()
	h.daemon.mu.Lock()
	h.daemon.remoteSeen = time.Now().Add(-10 * time.Minute)
	h.daemon.mu.Unlock()
	h.poll()
	h.renewDone(t)
	if n := servers.renewed(); n != 0 {
		t.Errorf("renewed %d times while offline", n)
	}
}

func TestWithNoPadNothingIsAskedYet(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.daemon.mu.Lock()
	h.daemon.device = nil
	h.daemon.mu.Unlock()
	if wait := h.poll(); wait != remotePad || servers.asked != 0 {
		t.Errorf("no pad: wait %v, asked %d", wait, servers.asked)
	}
}

func TestTheKeyOfASessionElsewhereOpensItInTheClaudeApp(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.attach(101, nil)                           // key 1
	servers.set(live("cse_x", "running", false)) // key 2
	h.poll()

	h.daemon.onKey("AG01", 1)
	h.desktop.await(t, "show cse_x")
}

func TestAnAnswerElsewhereLookedAtInTheAppIsRead(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_x", "idle", true))
	h.poll()
	if k := h.keys()[0]; k != looks[Unread] {
		t.Fatalf("unread elsewhere shows %v", k)
	}

	// The app shows it: read, and it stays so though the servers say unread.
	h.daemon.onAppFocus("session_x")
	if k := h.keys()[0]; k != looks[Idle] {
		t.Fatalf("after the app showed it: %v, want idle", k)
	}
	h.daemon.onAppFocus("")
	h.poll()
	if k := h.keys()[0]; k != looks[Idle] {
		t.Fatalf("read, the servers still saying unread: %v, want idle", k)
	}

	// It moves on and finishes again out of sight: unread anew.
	servers.set(live("cse_x", "running", false))
	h.poll()
	servers.set(live("cse_x", "idle", true))
	h.poll()
	if k := h.keys()[0]; k != looks[Unread] {
		t.Fatalf("a new answer shows %v, want unread", k)
	}

	// One finishing while the app shows it is read as it comes.
	h.daemon.onAppFocus("session_x")
	servers.set(live("cse_x", "running", false))
	h.poll()
	servers.set(live("cse_x", "idle", true))
	h.poll()
	if k := h.keys()[0]; k != looks[Idle] {
		t.Fatalf("finished in front shows %v, want idle", k)
	}
}

func TestAQuestionElsewhereShowsOnTheRowWhileTheAppShowsIt(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(
		servers.ask("cse_x", "t1", choice("Which?", 3, true), choice("And?", 2, false)), // key 1
		live("cse_y", "running", false), // key 2
		live("cse_z", "running", false), // key 3, in the row
	)
	h.poll()
	if k := h.keys()[0]; k != looks[Awaiting] {
		t.Fatalf("asking elsewhere shows %v, want awaiting", k)
	}
	if n, asks := h.options(), servers.asksMade(); n != 0 || asks != 0 {
		t.Fatalf("out of sight: %d options shown, asked %d times; want none", n, asks)
	}

	// The app turns to it: the options of its first question, asked once.
	h.daemon.onAppFocus("session_x")
	h.waitFor(func() bool { return h.options() == 3 })
	h.poll()
	h.poll()
	if asks := servers.asksMade(); asks != 1 {
		t.Errorf("asked after its question %d times, want once", asks)
	}

	// A key of the row takes the question: it opens no session, and its
	// tick is pressed in the app's dialog. The top two still open theirs.
	h.daemon.onKey("AG02", 1)
	h.desktop.await(t, "app pick A of 3")
	h.daemon.onKey("AG00", 1)
	h.desktop.await(t, "app pick A of 3", "show cse_x")
	if k := h.keys()[2]; k != questionTicked {
		t.Errorf("A shows %v, want ticked", k)
	}

	// Another session in front, here or elsewhere: the keys show sessions.
	h.daemon.onAppFocus("session_y")
	if n := h.options(); n != 0 || h.picks(2) {
		t.Fatalf("with another in front: %d options shown, picks %v", n, h.picks(2))
	}
	a := h.attach(101, nil)
	h.daemon.onAppFocus("session_x")
	if n := h.options(); n != 3 {
		t.Fatalf("back on it: %d options, want 3", n)
	}
	h.daemon.mu.Lock()
	h.daemon.focused = h.daemon.sessions[a.id] // a terminal here in front of the app
	h.daemon.mu.Unlock()
	if n := h.options(); n != 0 {
		t.Fatalf("with a terminal in front: %d options shown, want 0", n)
	}
	h.daemon.mu.Lock()
	h.daemon.focused = nil
	h.daemon.mu.Unlock()
	if asks := servers.asksMade(); asks != 1 {
		t.Errorf("turning back asked again: %d times", asks)
	}

	// Answered in the app: it works on, and the row goes back to sessions.
	servers.set(live("cse_x", "running", false), live("cse_y", "running", false), live("cse_z", "running", false))
	h.poll()
	if n := h.options(); n != 0 || h.keys()[0] != looks[Working] {
		t.Fatalf("answered: %d options shown, key 1 %v", n, h.keys()[0])
	}
	if sends := servers.sends(); len(sends) != 0 {
		t.Errorf("sent %v", sends)
	}
}

func TestEachNewThingASessionElsewhereAsksIsAskedAfter(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.daemon.onAppFocus("session_x")
	servers.set(servers.ask("cse_x", "t1", choice("Which?", 2, false)))
	h.poll()
	if n := h.options(); n != 2 {
		t.Fatalf("first question: %d options, want 2", n)
	}

	// A second question straight after, before a look saw it work.
	servers.set(servers.ask("cse_x", "t2", choice("Which?", 4, false)))
	h.poll()
	if n := h.options(); n != 4 {
		t.Fatalf("second question: %d options, want 4", n)
	}

	// Then a prompt of another kind: no options, and asked after once.
	servers.set(servers.ask("cse_x", "t3"))
	h.poll()
	h.poll()
	if n, asks := h.options(), servers.asksMade(); n != 0 || asks != 3 {
		t.Errorf("another prompt: %d options shown, asked %d times; want none, 3", n, asks)
	}

	// One the keys couldn't answer here, with too many options, is left to
	// the app: none shows, and the row's keys open sessions.
	servers.set(servers.ask("cse_x", "t4", choice("Which?", 2, false), choice("And?", 5, false)))
	h.poll()
	if n := h.options(); n != 0 || h.picks(2) {
		t.Errorf("a question of 5 options: %d shown, picks %v; want none", n, h.picks(2))
	}
}

func TestAFailedAskAfterAQuestionElsewhereIsTriedAgain(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.daemon.onAppFocus("session_x")
	servers.mu.Lock()
	servers.askErr = errors.New("offline")
	servers.mu.Unlock()
	servers.set(servers.ask("cse_x", "t1", choice("Which?", 2, false)))
	h.poll()
	if n := h.options(); n != 0 {
		t.Fatalf("failed: %d options shown", n)
	}

	servers.mu.Lock()
	servers.askErr = nil
	servers.mu.Unlock()
	h.poll()
	if n, asks := h.options(), servers.asksMade(); n != 2 || asks != 2 {
		t.Errorf("once answering: %d options, asked %d times; want 2, 2", n, asks)
	}
}

// remoteAsks has the Claude app show a session elsewhere that asks the
// questions given, at t1.
func remoteAsks(t *testing.T, questions ...claude.Question) (*harness, *fakeServers) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	h.daemon.onAppFocus("session_x")
	servers.set(servers.ask("cse_x", "t1", questions...))
	h.poll()
	if n := h.options(); n != len(questions[0].Options) {
		t.Fatalf("the question shows %d options, want %d", n, len(questions[0].Options))
	}
	return h, servers
}

// sentOnce waits for the one answer or dismissal sent, and for the row to
// go back to the sessions.
func (h *harness) sentOnce(servers *fakeServers) sent {
	h.t.Helper()
	h.waitFor(func() bool { return len(servers.sends()) > 0 && h.options() == 0 })
	sends := servers.sends()
	if len(sends) != 1 {
		h.t.Fatalf("sent %d times: %v", len(sends), sends)
	}
	return sends[0]
}

func TestAKeyOfTheRowAnswersAQuestionElsewhere(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 3, false))
	h.daemon.onKey("AG05", 1) // dark: the question has three options
	h.daemon.onKey("AG03", 1)
	got := h.sentOnce(servers)
	if got.id != "cse_x" || got.requestID != "req-t1" || !maps.Equal(got.answers, map[string]string{"Which?": "B"}) {
		t.Errorf("sent %+v", got)
	}

	// Still waiting by the next look, as the session takes it: not asked
	// after again, and the row stays with the sessions.
	h.poll()
	if n, asks := h.options(), servers.asksMade(); n != 0 || asks != 1 {
		t.Errorf("after answering: %d options, asked %d times", n, asks)
	}
}

func TestTheRowStepsThroughSeveralQuestionsElsewhere(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, false), choice("And?", 3, false))
	h.daemon.onKey("AG02", 1)
	if n := h.options(); n != 3 || len(servers.sends()) != 0 {
		t.Fatalf("after the first: %d options, sent %v; want the second's 3, nothing", n, servers.sends())
	}
	h.daemon.onKey("AG04", 1)
	got := h.sentOnce(servers)
	if !maps.Equal(got.answers, map[string]string{"Which?": "A", "And?": "C"}) {
		t.Errorf("sent %+v", got.answers)
	}
}

// The app's viewer shows the question's dialog too, and follows the row the
// same way: see TestTheAppsDialogFollowsTheRowThroughSeveralQuestions.
func TestTheAppsDialogFollowsTheRowThroughQuestionsElsewhere(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, false), choice("These?", 3, true), choice("And?", 3, false))
	h.daemon.onKey("AG03", 1) // B, and on to the multi-select
	h.daemon.onKey("AG02", 1) // tick A
	h.daemon.onKey("AG04", 1) // tick C
	h.daemon.answer(true)     // on to the last
	h.desktop.await(t, "app pick B of 2", "app pick A of 3", "app pick C of 3", "app next of 3")
	h.daemon.onKey("AG02", 1) // the last answer: sent, not typed
	got := h.sentOnce(servers)
	if !maps.Equal(got.answers, map[string]string{"Which?": "B", "These?": "A, C", "And?": "A"}) {
		t.Errorf("sent %+v", got.answers)
	}
	h.desktop.await(t, "app pick B of 2", "app pick A of 3", "app pick C of 3", "app next of 3")
}

func TestOnAMultiSelectElsewhereKeysTickAndTheCheckKeyAnswers(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 3, true))
	h.daemon.answer(true) // nothing ticked yet: waits
	h.daemon.onKey("AG02", 1)
	h.daemon.onKey("AG04", 1)
	h.daemon.onKey("AG03", 1)
	h.daemon.onKey("AG03", 1) // untick
	keys := h.keys()
	if keys[2] != questionTicked || keys[3] != questionOption || keys[4] != questionTicked {
		t.Fatalf("ticks show %v", keys)
	}
	if sends := servers.sends(); len(sends) != 0 {
		t.Fatalf("sent before the check key: %v", sends)
	}
	h.daemon.answer(true)
	got := h.sentOnce(servers)
	if !maps.Equal(got.answers, map[string]string{"Which?": "A, C"}) {
		t.Errorf("sent %+v", got.answers)
	}
}

func TestTheCrossDismissesAQuestionElsewhere(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, false), choice("And?", 2, false))
	h.daemon.onKey("AG02", 1)
	h.daemon.answer(false)
	if got := h.sentOnce(servers); got.requestID != "req-t1" || got.answers != nil {
		t.Errorf("sent %+v, want a dismissal", got)
	}
}

func TestARefusedAnswerElsewhereKeepsThePicks(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, false), choice("And?", 3, true))
	servers.mu.Lock()
	servers.sendErr = errors.New("Claude's servers answered 403 Forbidden (untrusted_device)")
	servers.mu.Unlock()
	h.daemon.onKey("AG02", 1)
	h.daemon.onKey("AG03", 1)
	h.daemon.answer(true)
	h.waitFor(func() bool {
		h.daemon.mu.Lock()
		defer h.daemon.mu.Unlock()
		return len(servers.sends()) == 1 && !h.daemon.remotes["cse_x"].answering.sending
	})
	if n, k := h.options(), h.keys()[3]; n != 3 || k != questionTicked {
		t.Fatalf("after a refusal: %d options, B shows %v; want the second question, B ticked", n, k)
	}

	servers.mu.Lock()
	servers.sendErr = nil
	servers.mu.Unlock()
	h.daemon.answer(true)
	h.waitFor(func() bool { return h.options() == 0 })
	sends := servers.sends()
	if len(sends) != 2 || !maps.Equal(sends[1].answers, map[string]string{"Which?": "A", "And?": "B"}) {
		t.Errorf("sent %+v", sends)
	}
}

func TestASecondPressWhileAnAnswerIsSentSendsNothingMore(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, false))
	hold := make(chan struct{})
	servers.mu.Lock()
	servers.hold = hold
	servers.mu.Unlock()
	h.daemon.onKey("AG02", 1)
	h.waitFor(func() bool { return len(servers.sends()) == 1 })
	h.daemon.onKey("AG03", 1)
	h.daemon.answer(false)
	if n := h.options(); n != 2 {
		t.Errorf("while sending: %d options, want the question still shown", n)
	}
	close(hold)
	got := h.sentOnce(servers)
	if !maps.Equal(got.answers, map[string]string{"Which?": "A"}) {
		t.Errorf("sent %+v", got.answers)
	}
}

func TestAPromptHereComesBeforeAQuestionElsewhere(t *testing.T) {
	h, servers := remoteAsks(t, choice("Which?", 2, true))
	a := h.attach(101, nil)
	h.setState(a, Awaiting)
	if n := h.options(); n != 2 {
		t.Fatalf("with a prompt here out of sight: %d options, want the question in front", n)
	}
	h.daemon.onKey("AG02", 1) // the row answers the question in front
	h.desktop.await(t, "app pick A of 2")

	// The check key answers the prompt here.
	h.daemon.answer(true)
	h.desktop.await(t, "app pick A of 2", "approve w101")
	if sends := servers.sends(); len(sends) != 0 {
		t.Fatalf("the check key sent %v elsewhere", sends)
	}

	// Answered: the check key answers the question elsewhere.
	h.setState(a, Working)
	h.daemon.answer(true)
	if got := h.sentOnce(servers); !maps.Equal(got.answers, map[string]string{"Which?": "A"}) {
		t.Errorf("sent %+v", got.answers)
	}
}

func TestTheArchiveKeyArchivesTheSessionElsewhereTheAppShows(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	servers.set(live("cse_done", "idle", true), live("cse_busy", "running", false), live("cse_other", "idle", false))
	h.poll()

	// Working: left alone, as the app leaves it.
	h.daemon.onAppFocus("session_busy")
	h.daemon.archive()
	// Finished: archived, and only it.
	h.daemon.onAppFocus("session_done")
	h.daemon.archive()
	h.waitFor(func() bool { return len(servers.archives()) == 1 })
	if got := servers.archives(); !slices.Equal(got, []string{"cse_done"}) {
		t.Fatalf("archived %v, want only cse_done", got)
	}

	// With the app showing no session, nothing is archived.
	h.daemon.onAppFocus("")
	h.daemon.archive()
	time.Sleep(50 * time.Millisecond)
	if got := servers.archives(); len(got) != 1 {
		t.Fatalf("archived %v with no session shown", got)
	}
}

func TestASessionElsewhereBusyInTheBackgroundShowsSo(t *testing.T) {
	h, servers := remoteHarness(t, "[remote]\nsessions = true\n")
	no, yes := false, true
	turn := live("cse_turn", "running", false)
	turn.ForegroundActive = &yes
	agents := live("cse_agents", "running", true) // its turn over, subagents running
	agents.ForegroundActive = &no
	shell := live("cse_shell", "idle", false) // a command running, which leaves the worker idle
	shell.StatusBucket = "working"
	done := live("cse_done", "idle", true)
	done.StatusBucket = "review_ready"
	servers.set(turn, agents, shell, done)
	h.poll()
	keys := h.keys()
	if keys[0] != looks[Working] || keys[1] != looks[Background] || keys[2] != looks[Background] || keys[3] != looks[Unread] {
		t.Fatalf("keys show %v", keys)
	}

	// Looked at in the app: still busy, its answer read once the work ends.
	h.daemon.onAppFocus("session_agents")
	h.daemon.onAppFocus("")
	h.poll()
	if k := h.keys()[1]; k != looks[Background] {
		t.Fatalf("looked at, it shows %v, want background", k)
	}
	agents.WorkerStatus = "idle"
	servers.set(turn, agents, shell, done)
	h.poll()
	if k := h.keys()[1]; k != looks[Idle] {
		t.Fatalf("its work over, the answer read, it shows %v, want idle", k)
	}
}

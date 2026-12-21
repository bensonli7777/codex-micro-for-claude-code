package daemon

import "testing"

// inApp has the Claude app run sessions under ids of its own.
func (h *harness) inApp(ids map[*client]string) {
	h.daemon.mu.Lock()
	app := map[string]string{}
	for c, id := range ids {
		s := h.daemon.sessions[c.id]
		s.claude = "claude-" + id
		app[s.claude] = id
	}
	h.daemon.appSessions = func() map[string]string { return app }
	h.daemon.mu.Unlock()
}

// options is how many of the row of four show a question's options.
func (h *harness) options() int {
	n := 0
	for _, l := range h.keys() {
		if l == questionOption || l == questionTicked {
			n++
		}
	}
	return n
}

func (h *harness) picks(slot int) bool {
	h.daemon.mu.Lock()
	defer h.daemon.mu.Unlock()
	return h.daemon.pick(slot)
}

func TestAQuestionTakesTheKeysOnlyWhileItsSessionIsInFront(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	b := h.attach(102, nil)
	h.inApp(map[*client]string{a: "local_a", b: "local_b"})
	h.setState(a, Awaiting)
	h.question(a, `{"count":3}`)

	// Before the app says which session it shows, the question shows.
	if n := h.options(); n != 3 {
		t.Fatalf("options shown before the app said = %d, want 3", n)
	}

	// Looking at another session, here or elsewhere, or at none: the keys
	// show the sessions, and the row switches to them.
	for _, front := range []string{"local_b", "session_0114elsewhere", ""} {
		h.daemon.onAppFocus(front)
		if n := h.options(); n != 0 {
			t.Fatalf("with %q in front, options shown = %d, want 0", front, n)
		}
		if h.picks(2) {
			t.Fatalf("with %q in front, a key of the row picked an option", front)
		}
	}

	// Back on the asking session: its options again, and the row picks.
	h.daemon.onAppFocus("local_a")
	if n := h.options(); n != 3 {
		t.Fatalf("options shown in front = %d, want 3", n)
	}
	h.daemon.onKey("AG03", 1)
	if m := a.next("action"); m["action"] != "pick" || m["option"] != float64(1) {
		t.Fatalf("action = %v, want pick of option 1", m)
	}
}

func TestOfTwoQuestionsTheKeysShowTheOneInFront(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	b := h.attach(102, nil)
	h.inApp(map[*client]string{a: "local_a", b: "local_b"})
	h.question(a, `{"count":3}`)
	h.question(b, `{"count":2}`)

	h.daemon.onAppFocus("local_a")
	if n := h.options(); n != 3 {
		t.Fatalf("a in front: options = %d, want 3", n)
	}
	h.daemon.onAppFocus("local_b")
	if n := h.options(); n != 2 {
		t.Fatalf("b in front: options = %d, want 2", n)
	}

	// A terminal in front is in front of the app.
	h.daemon.mu.Lock()
	h.daemon.focused = h.daemon.sessions[a.id]
	h.daemon.mu.Unlock()
	if n := h.options(); n != 3 {
		t.Fatalf("a's terminal in front: options = %d, want 3", n)
	}
}

func TestASessionTheAppMatchesLateShowsItsQuestion(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.attach(102, nil)
	h.daemon.mu.Lock()
	h.daemon.sessions[a.id].claude = "claude-a"
	h.daemon.mu.Unlock()
	h.daemon.onAppFocus("local_a") // the app has no record of it yet
	h.question(a, `{"count":2}`)
	if n := h.options(); n != 0 {
		t.Fatalf("options before the app's record = %d, want 0", n)
	}

	// Its record turns up; the question's next change finds it.
	h.daemon.mu.Lock()
	h.daemon.appSessions = func() map[string]string { return map[string]string{"claude-a": "local_a"} }
	h.daemon.mu.Unlock()
	h.question(a, `{"count":2,"ticked":[1]}`)
	if n := h.options(); n != 2 {
		t.Fatalf("options once found = %d, want 2", n)
	}
}

func TestASessionAttachingAfterTheAppSaidIsMatched(t *testing.T) {
	h := newHarness(t, "")
	h.daemon.mu.Lock()
	h.daemon.appSessions = func() map[string]string { return map[string]string{"claude-a": "local_a"} }
	h.daemon.mu.Unlock()
	h.daemon.onAppFocus("local_a") // before it attaches, as a new daemon reads the log

	a := h.attachAs(101, "claude-a")
	h.waitFor(func() bool {
		h.daemon.mu.Lock()
		defer h.daemon.mu.Unlock()
		front, _ := h.daemon.viewing()
		return front != nil && front.id == a.id
	})
}

// shows is what a session's key shows now.
func (h *harness) shows(c *client) look {
	h.daemon.mu.Lock()
	slot := h.daemon.sessions[c.id].slot
	h.daemon.mu.Unlock()
	return h.keys()[slot]
}

func TestTurningToAFinishedAnswerInTheAppReadsIt(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	b := h.attach(102, nil)
	h.inApp(map[*client]string{a: "local_a", b: "local_b"})
	h.daemon.onAppFocus("local_b")

	// It finishes while the app shows another: unread.
	h.setState(a, Working)
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Unread] {
		t.Fatalf("finished out of sight shows %v, want unread", l)
	}

	// The app turns to it: read, and the session hears so.
	h.daemon.onAppFocus("local_a")
	if l := h.shows(a); l != looks[Idle] {
		t.Fatalf("after the app turned to it, shows %v, want idle", l)
	}
	if m := a.next("state"); m["state"] != Idle {
		t.Fatalf("session heard %v, want idle", m)
	}
}

func TestAnAnswerFinishingWhileTheAppShowsItIsRead(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.inApp(map[*client]string{a: "local_a"})
	h.daemon.onAppFocus("local_a")

	h.setState(a, Working)
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Idle] {
		t.Fatalf("finished in front shows %v, want idle", l)
	}
	if m := a.next("state"); m["state"] != Idle {
		t.Fatalf("session heard %v, want idle", m)
	}

	// The app's window loses focus: the next answer waits to be read.
	h.daemon.onAppFocus("")
	h.setState(a, Working)
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Unread] {
		t.Fatalf("finished with the app away shows %v, want unread", l)
	}
}

func TestArchiveGoesOnlyToTheSessionTheAppShows(t *testing.T) {
	h := newHarness(t, "[keys]\nfast = \"archive\"\n")
	a := h.attach(101, nil)
	b := h.attach(102, nil)
	h.inApp(map[*client]string{a: "local_a", b: "local_b"})

	// A control last went to a, but the app shows b: b is archived.
	h.daemon.mu.Lock()
	h.daemon.last = h.daemon.sessions[a.id]
	h.daemon.mu.Unlock()
	h.daemon.onAppFocus("local_b")
	h.daemon.control("keys", "fast")
	if m := b.next("action"); m["action"] != "archive" {
		t.Fatalf("b got %v, want archive", m)
	}

	// With the app showing none, nothing is archived: the session the key
	// last went to hears why.
	h.daemon.onAppFocus("")
	h.daemon.control("keys", "fast")
	if m := b.next("notice"); m["text"] == "" {
		t.Fatalf("b got %v, want a notice", m)
	}
}

func TestLookingAtASessionBusyInTheBackgroundReadsOnlyItsAnswer(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	b := h.attach(102, nil)
	h.inApp(map[*client]string{a: "local_a", b: "local_b"})
	h.daemon.onAppFocus("local_b")

	// Its turn ends out of sight, with work left running in the background.
	h.setState(a, Working)
	h.setState(a, Background)
	if l := h.shows(a); l != looks[Background] {
		t.Fatalf("busy in the background shows %v", l)
	}

	// The app turns to it: still busy, its answer read.
	h.daemon.onAppFocus("local_a")
	if l := h.shows(a); l != looks[Background] {
		t.Fatalf("looked at, it shows %v, want background", l)
	}
	h.daemon.onAppFocus("local_b")

	// The work ends with no turn after it: the answer was read.
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Idle] {
		t.Fatalf("its answer read, it shows %v, want idle", l)
	}
	if m := a.next("state"); m["state"] != Idle {
		t.Fatalf("session heard %v, want idle", m)
	}

	// Not looked at this time: the answer waits.
	h.setState(a, Working)
	h.setState(a, Background)
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Unread] {
		t.Fatalf("unseen, it shows %v, want unread", l)
	}
}

func TestATurnEndingInTheBackgroundWhileTheAppShowsItIsRead(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.inApp(map[*client]string{a: "local_a"})
	h.daemon.onAppFocus("local_a")

	h.setState(a, Working)
	h.setState(a, Background)
	if l := h.shows(a); l != looks[Background] {
		t.Fatalf("in front, busy in the background shows %v", l)
	}
	h.daemon.onAppFocus("")
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Idle] {
		t.Fatalf("its answer read as it came, it shows %v, want idle", l)
	}
}

func TestAFocusedTerminalReadsTheAnswerBehindBackgroundWork(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.setState(a, Working)
	h.setState(a, Background)
	h.daemon.mu.Lock()
	s := h.daemon.sessions[a.id]
	h.daemon.mu.Unlock()
	h.daemon.windowOf(s)

	h.daemon.onFocus("w101")
	if l := h.shows(a); l != looks[Background] {
		t.Fatalf("focused, it shows %v, want background", l)
	}
	h.setState(a, Unread)
	if l := h.shows(a); l != looks[Idle] {
		t.Fatalf("its answer read, it shows %v, want idle", l)
	}
}

// The Claude app's dialog stays on its first question unless it is told:
// what the row does short of the last answer is done to it too, once the
// session's plugin shows what came of it.
func TestTheAppsDialogFollowsTheRowThroughSeveralQuestions(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.inApp(map[*client]string{a: "local_a"})
	h.setState(a, Awaiting)
	h.daemon.onAppFocus("local_a")

	// A single choice with another after it: it is picked in the dialog
	// too, which moves on. Not before the next one is up.
	h.question(a, `{"count":3}`)
	h.daemon.onKey("AG03", 1)
	a.next("action")
	h.desktop.await(t)
	h.question(a, `{"count":3}`)
	h.desktop.await(t, "app pick B of 3")

	// That one a multi-select: a tick is pressed, and the check key moves on.
	h.daemon.onKey("AG02", 1)
	a.next("action")
	h.question(a, `{"count":3,"ticked":[0]}`)
	answer := h.ask(a)
	h.waitForAsk(a)
	h.daemon.onKey("ACT07", 1)
	if got := <-answer; got != "allow" {
		t.Fatalf("answer = %v, want allow", got)
	}
	h.question(a, `{"count":2}`)
	h.desktop.await(t, "app pick B of 3", "app pick A of 3", "app next of 3")

	// The last answer goes to the session alone: pressed as well, the dialog
	// would send the answers a second time.
	h.daemon.onKey("AG02", 1)
	a.next("action")
	h.question(a, `{"count":0}`)
	h.question(a, `{"count":2}`) // a new dialog: nothing left over to press
	h.desktop.await(t, "app pick B of 3", "app pick A of 3", "app next of 3")
}

// The check key does nothing to a single choice, or a multi-select with no
// ticks: neither does the dialog hear of it.
func TestACheckKeyThatAnswersNothingIsNotPassedOn(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil)
	h.inApp(map[*client]string{a: "local_a"})
	h.setState(a, Awaiting)
	h.daemon.onAppFocus("local_a")
	h.question(a, `{"count":3}`)
	answer := h.ask(a)
	h.waitForAsk(a)
	h.daemon.onKey("ACT07", 1)
	<-answer
	h.question(a, `{"count":3}`)
	h.desktop.await(t)
}

func TestNothingIsPressedForAQuestionOutsideTheApp(t *testing.T) {
	h := newHarness(t, "")
	a := h.attach(101, nil) // in a terminal
	h.setState(a, Awaiting)
	h.question(a, `{"count":3}`)
	h.daemon.onKey("AG03", 1)
	a.next("action")
	h.question(a, `{"count":3,"ticked":[1]}`)
	answer := h.ask(a)
	h.waitForAsk(a)
	h.daemon.onKey("ACT07", 1)
	<-answer
	h.question(a, `{"count":2}`)
	h.desktop.await(t)
}

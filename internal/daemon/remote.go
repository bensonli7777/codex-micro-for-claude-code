package daemon

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/dustinwdev/codex-micro-for-claude-code/internal/claude"
)

// Sessions of this computer's Claude login that run on another computer, by
// Remote Control or in the cloud, light keys too once config.toml says
// [remote] sessions = true. Nothing of theirs attaches here: Claude's
// servers say how each one stands, and the daemon asks them. Such a session
// only takes a key no attached session holds, gives it up to one that needs
// it, and the pad acts on it only to open it in the Claude app, and to
// answer a question it asks while the app shows it, as for one here.

// remoteAPI is Claude's servers, as far as the daemon asks them.
type remoteAPI interface {
	List(ctx context.Context, limit int) ([]claude.Session, error)
	Get(ctx context.Context, id string) (claude.Session, error)
	Asking(ctx context.Context, id string) (*claude.Ask, error)
	Answer(ctx context.Context, id string, ask *claude.Ask, answers map[string]string) error
	Dismiss(ctx context.Context, id string, ask *claude.Ask, message string) error
	Archive(ctx context.Context, id string) error
	Mine(claude.Session) bool
	// Renew has Claude Code renew the expired login, and reports how.
	Renew(ctx context.Context) (string, error)
}

// remoteSession is a session elsewhere that the daemon shows.
type remoteSession struct {
	id    string // Claude's id for it, cse_…
	title string
	state string
	slot  int // -1 for none
	since time.Time
	read  bool // its answer was looked at in the Claude app, though the servers still say unread

	// What it waits on you for, asked after only while the Claude app shows
	// it, and once for each new thing it asks (news).
	news      string        // the servers' last_event_at, which moves as it asks something new
	answering *remoteAnswer // the question it waits on, while the row answers it; nil for none
	asked     bool          // what it waits on is known, for this news
	asking    bool          // an ask after it is under way
	misses    int           // asks after it that failed in a row
	archiving bool          // the archive key's request is on its way
}

// remoteAnswer is the question dialog of a session elsewhere that the row
// answers, and where it stands, as register.ts keeps one here.
type remoteAnswer struct {
	ask     *claude.Ask
	index   int               // the question at hand
	ticked  map[int]bool      // its options ticked, on a multi-select
	answers map[string]string // the label picked, by question, for those before it
	sending bool              // the answers or a dismissal are on their way
}

const (
	remotePage  = 20               // the most recently active sessions asked for each time
	remoteBusy  = 3 * time.Second  // between asks while one is shown
	remoteQuiet = 10 * time.Second // and while none is
	remoteOff   = 30 * time.Second // switched off: when to look at config.toml again
	remotePad   = 2 * time.Second  // no pad: when to look for it again
	remoteStale = 30 * time.Second // how long keys show their last news steady through failures
	remoteRenew = 5 * time.Second  // between looks at an expired login, for its renewal
	remoteWait  = 15 * time.Second // the longest one ask may take
	renewWait   = 3 * time.Minute  // the longest Claude Code may take to renew the login
	renewAgain  = 30 * time.Minute // after a renewal that failed, when to ask Claude Code again
)

// remoteLoop asks Claude's servers how the sessions elsewhere stand, for as
// long as the daemon runs.
func (d *Daemon) remoteLoop(ctx context.Context) {
	failures := 0
	for {
		wait := d.pollRemote(ctx, &failures)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pollRemote asks once and shows the answer. It returns how long to wait
// before asking again.
func (d *Daemon) pollRemote(ctx context.Context, failures *int) time.Duration {
	loop := ctx
	d.mu.Lock()
	d.reload()
	on, hasPad := d.config.Remote, d.device != nil
	var shown []string
	for id := range d.remotes {
		shown = append(shown, id)
	}
	d.mu.Unlock()
	switch {
	case !on || d.remoteAPI == nil:
		d.showRemotes(nil)
		return remoteOff
	case !hasPad:
		// Nothing to light yet: the pad is often a moment behind the
		// daemon, and a dropped link back soon after.
		return remotePad
	}

	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	sessions, err := d.remoteAPI.List(ctx, remotePage)
	if err == nil {
		// One shown that has dropped off the page has been quiet a while:
		// ask after it alone.
		listed := map[string]bool{}
		for _, s := range sessions {
			listed[s.ID] = true
		}
		for _, id := range shown {
			if listed[id] {
				continue
			}
			s, gerr := d.remoteAPI.Get(ctx, id)
			if gerr == nil {
				sessions = append(sessions, s)
			} else if !errors.Is(gerr, claude.ErrNotFound) {
				err = gerr
				break
			}
		}
	}
	if err != nil {
		if *failures++; *failures <= 3 || *failures%20 == 0 {
			d.log.Printf("remote sessions failed (%d): %v", *failures, err)
		}
		// The keys keep their last news, and once it is old, breathe in its
		// colors, so you know they no longer follow their sessions, until
		// the servers answer again.
		d.mu.Lock()
		if !d.remoteLost && time.Since(d.remoteSeen) > remoteStale {
			d.remoteLost = true
			if len(d.remotes) > 0 {
				d.log.Println("remote sessions: lost; their keys breathe until the servers answer")
			}
			d.relight()
		}
		d.mu.Unlock()
		if errors.Is(err, claude.ErrExpired) {
			// Claude Code renews the login the next time it reaches Claude's
			// servers: it is looked at again often until then, and once the
			// keys breathe, Claude Code is asked to.
			d.renew(loop)
			return remoteRenew
		}
		return min(remoteBusy*time.Duration(*failures), time.Minute)
	}
	if *failures > 0 {
		d.log.Println("remote sessions: answered again")
		*failures = 0
	}

	var elsewhere []claude.Session
	for _, s := range sessions {
		if s.IsLive() && !d.remoteAPI.Mine(s) {
			elsewhere = append(elsewhere, s)
		}
	}
	d.mu.Lock()
	d.remoteSeen = time.Now()
	if d.remoteLost {
		d.remoteLost = false
		d.relight()
	}
	d.mu.Unlock()
	showing := d.showRemotes(elsewhere)
	d.askRemote(ctx)
	if showing > 0 {
		return remoteBusy
	}
	return remoteQuiet
}

// renew asks Claude Code to renew the expired login, once the keys of
// sessions elsewhere breathe for it, while no renewal is under way, and
// after one that failed, only once renewAgain has passed. The next look
// finds it renewed.
func (d *Daemon) renew(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.remoteLost || d.renewing || d.remoteAPI == nil ||
		(!d.renewTried.IsZero() && time.Since(d.renewTried) < renewAgain) {
		return
	}
	d.renewing, d.renewTried = true, time.Now()
	api := d.remoteAPI
	d.log.Println("remote sessions: asking Claude Code to renew the expired login")
	go func() {
		ctx, cancel := context.WithTimeout(ctx, renewWait)
		defer cancel()
		how, err := api.Renew(ctx)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.renewing = false
		switch {
		case err != nil:
			d.log.Printf("remote sessions: renewal failed, tried again in %v: %v", renewAgain, err)
		case how == "":
			d.log.Println("remote sessions: the login was renewed meanwhile")
			d.renewTried = time.Time{}
		default:
			d.log.Println("remote sessions: login renewed by", how)
			d.renewTried = time.Time{}
		}
	}()
}

// remoteState is how a key shows a session elsewhere. Background work keeps
// its worker running with no turn in the foreground (a subagent, a workflow),
// or leaves it idle and the servers still filing it under working (a
// command, a Monitor).
func remoteState(s claude.Session) string {
	switch {
	case s.WorkerStatus == "requires_action":
		return Awaiting
	case s.WorkerStatus == "running" && s.ForegroundActive != nil && !*s.ForegroundActive:
		return Background
	case s.WorkerStatus == "running":
		return Working
	case s.WorkerStatus == "idle" && s.StatusBucket == "working":
		return Background
	case s.Unread:
		return Unread
	}
	return Idle
}

// showRemotes shows the sessions given, most recently active first, in
// place of those shown before. It reports how many it shows.
func (d *Daemon) showRemotes(sessions []claude.Session) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	changed := false
	now := time.Now()
	present := map[string]bool{}
	for _, s := range sessions {
		present[s.ID] = true
	}
	// Those gone first, so their keys are free for those new.
	for id, r := range d.remotes {
		if !present[id] {
			delete(d.remotes, id)
			if r.slot >= 0 {
				d.log.Println("remote", r.id, "gone from key", r.slot+1)
			}
			changed = true
		}
	}
	for _, s := range sessions {
		r := d.remotes[s.ID]
		if r == nil {
			r = &remoteSession{id: s.ID, slot: -1, since: now}
			d.remotes[s.ID] = r
			changed = true
		}
		state := remoteState(s)
		// An answer looked at in the Claude app stays read until the
		// session moves on, whatever the servers say meanwhile. Looked at
		// while it works in the background, it stays so, its answer read.
		switch {
		case state == Background:
			r.read = r.read || d.appShows(s.ID)
		case state != Unread:
			r.read = false
		case r.read || d.appShows(s.ID):
			r.read, state = true, Idle
		}
		r.title = s.Title
		if r.state != state {
			r.state, r.since, changed = state, now, true
		}
		// Something new asked, or nothing waiting on you: what it waits on
		// is to be asked after anew.
		if r.news != s.LastEventAt || state != Awaiting {
			r.news, r.asked, r.misses = s.LastEventAt, false, 0
			if r.answering != nil {
				r.answering, changed = nil, true
			}
		}
		if r.slot < 0 {
			if r.slot = d.openSlot(); r.slot >= 0 {
				d.log.Println("remote", r.id, "key", r.slot+1, r.title)
				changed = true
			}
		}
	}
	if changed {
		d.relight()
	}
	return len(d.remotes)
}

// openSlot is the first key that neither an attached session nor one
// elsewhere holds, else -1. The caller holds d.mu.
func (d *Daemon) openSlot() int {
	used := map[int]bool{}
	for _, s := range d.sessions {
		used[s.slot] = true
	}
	for _, r := range d.remotes {
		used[r.slot] = true
	}
	for i := range slots {
		if !used[i] {
			return i
		}
	}
	return -1
}

// unseatRemote takes the key from the session elsewhere on it, if any, for
// an attached session. The next ask seats it again where a key is free. The
// caller holds d.mu.
func (d *Daemon) unseatRemote(slot int) {
	for _, r := range d.remotes {
		if r.slot == slot {
			d.log.Println("remote", r.id, "gives key", slot+1, "to an attached session")
			r.slot = -1
		}
	}
}

// remoteFront is the session elsewhere in front of you: the one the Claude
// app shows, while no session here is in front. The caller holds d.mu.
func (d *Daemon) remoteFront() *remoteSession {
	if s, known := d.viewing(); s != nil || !known {
		return nil
	}
	for _, r := range d.remotes {
		if d.appShows(r.id) {
			return r
		}
	}
	return nil
}

// askRemote asks the servers what the session elsewhere in front of you
// waits on you for, when that is not known yet: only for that one, and once
// for each new thing it asks.
func (d *Daemon) askRemote(ctx context.Context) {
	d.mu.Lock()
	r := d.remoteFront()
	if r == nil || r.state != Awaiting || r.asked || r.asking || d.remoteAPI == nil {
		d.mu.Unlock()
		return
	}
	r.asking = true
	id, news, api := r.id, r.news, d.remoteAPI
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	ask, err := api.Asking(ctx, id)

	d.mu.Lock()
	defer d.mu.Unlock()
	r.asking = false
	if d.remotes[id] != r || r.news != news || r.state != Awaiting {
		return // moved on meanwhile: asked after anew, if need be
	}
	if err != nil {
		// Asked again at the next look, while it stays in front.
		if r.misses++; r.misses <= 3 || r.misses%20 == 0 {
			d.log.Printf("remote %s question failed (%d): %v", id, r.misses, err)
		}
		return
	}
	r.asked, r.misses = true, 0
	if r.answering = newRemoteAnswer(ask); r.answering != nil {
		d.log.Println("remote", id, "question:", len(ask.Questions[0].Options), "options")
		go d.desktop.AppReady()
		d.relight()
	}
}

// newRemoteAnswer has the row answer a session elsewhere's question when
// its keys could answer every one, as for a session here; else nil, and
// the question is left to the Claude app.
func newRemoteAnswer(ask *claude.Ask) *remoteAnswer {
	if ask == nil || len(ask.Questions) == 0 {
		return nil
	}
	for _, q := range ask.Questions {
		if len(q.Options) == 0 || len(q.Options) > mostOptions {
			return nil
		}
	}
	return &remoteAnswer{ask: ask, ticked: map[int]bool{}, answers: map[string]string{}}
}

// question is how the row shows the question at hand.
func (a *remoteAnswer) question() *Question {
	q := &Question{Count: len(a.ask.Questions[a.index].Options), Ticked: []int{}}
	for i := range q.Count {
		if a.ticked[i] {
			q.Ticked = append(q.Ticked, i)
		}
	}
	return q
}

// remoteAsking is the session elsewhere whose question the row answers:
// the one in front, while the row answers it. The caller holds d.mu.
func (d *Daemon) remoteAsking() *remoteSession {
	if r := d.remoteFront(); r != nil && r.answering != nil {
		return r
	}
	return nil
}

// takeRemote takes a key on the question a session elsewhere asks, as take
// does in register.ts: an option's key picks it, or on a multi-select ticks
// it; there the check key (option -1) answers with what is ticked, and on a
// single choice waits for a pick. Once each question has its answer, they
// go to the session. The caller holds d.mu.
func (d *Daemon) takeRemote(r *remoteSession, option int) {
	a := r.answering
	if a.sending {
		d.log.Println("remote", r.id, "question: still sending the last answer")
		return
	}
	q := a.ask.Questions[a.index]
	var picked []int
	switch {
	case option >= len(q.Options):
		return // a dark key of the row
	case option >= 0 && q.Multi:
		verb := "tick"
		if a.ticked[option] {
			delete(a.ticked, option)
			verb = "untick"
		} else {
			a.ticked[option] = true
		}
		d.log.Println("remote", r.id, "question:", verb, letters([]int{option}))
		d.appPick(option, len(q.Options))
		d.relight()
		return
	case option >= 0:
		picked = []int{option}
	case !q.Multi || len(a.ticked) == 0:
		return
	default:
		for i := range q.Options {
			if a.ticked[i] {
				picked = append(picked, i)
			}
		}
	}
	d.log.Println("remote", r.id, "question: option", letters(picked))
	var labels []string
	for _, i := range picked {
		labels = append(labels, q.Options[i])
	}
	if a.index+1 < len(a.ask.Questions) {
		a.answers[q.Text] = strings.Join(labels, ", ")
		a.index++
		a.ticked = map[int]bool{}
		// The app's dialog moves on with the row: see follow.
		if q.Multi {
			d.appNext(len(q.Options))
		} else {
			d.appPick(option, len(q.Options))
		}
		d.relight()
		return
	}
	// The last: the picks stay as they are until the answers are taken, to
	// send again should the servers refuse them.
	answers := maps.Clone(a.answers)
	answers[q.Text] = strings.Join(labels, ", ")
	d.sendRemote(r, answers)
}

// sendRemote sends a session elsewhere the answers to its question, or with
// none dismisses it, and clears the row once the servers take them. A
// refusal leaves the question on the row, to try again. The caller holds
// d.mu.
func (d *Daemon) sendRemote(r *remoteSession, answers map[string]string) {
	a, id, api := r.answering, r.id, d.remoteAPI
	if a.sending {
		d.log.Println("remote", id, "question: still sending the last answer")
		return
	}
	a.sending = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), remoteWait)
		defer cancel()
		var err error
		if answers == nil {
			err = api.Dismiss(ctx, id, a.ask, "Dismissed from the Codex Micro")
		} else {
			err = api.Answer(ctx, id, a.ask, answers)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		a.sending = false
		switch {
		case err != nil:
			d.log.Println("remote", id, "question: not sent:", err)
		case r.answering == a:
			// Answered: the row goes back to the sessions now, and the next
			// look sees it work.
			d.log.Println("remote", id, "question:", map[bool]string{true: "dismissed", false: "answered"}[answers == nil])
			r.answering = nil
			d.relight()
		}
	}()
}

// letters names options as the dialog does: A for the first.
func letters(options []int) string {
	var names []string
	for _, i := range options {
		names = append(names, string(rune('A'+i)))
	}
	return strings.Join(names, ", ")
}

// archiveRemote archives a session elsewhere that the Claude app shows,
// through Claude's servers, as the app does. Like the app, it leaves one
// that is working or waiting on you. The caller holds d.mu.
func (d *Daemon) archiveRemote(r *remoteSession) {
	api := d.remoteAPI
	switch {
	case api == nil || r.archiving:
		return
	case r.state != Idle && r.state != Unread:
		d.log.Println("remote", r.id, "archive: not while it is", r.state)
		if s := d.target(); s != nil {
			d.send(s, map[string]any{"type": "notice",
				"text": "Codex Micro: " + r.title + " is still busy; archive it once it is done"})
		}
		return
	}
	r.archiving = true
	id := r.id
	d.log.Println("remote", id, "archive")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), remoteWait)
		defer cancel()
		err := api.Archive(ctx, id)
		d.mu.Lock()
		defer d.mu.Unlock()
		r.archiving = false
		if err != nil {
			d.log.Println("remote", id, "archive failed:", err)
			return
		}
		// The next look finds it gone, and frees its key.
		d.log.Println("remote", id, "archived")
	}()
}

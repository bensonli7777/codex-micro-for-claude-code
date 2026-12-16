package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/dustinwdev/codex-micro-for-claude-code/internal/keys"
	"github.com/dustinwdev/codex-micro-for-claude-code/internal/terminals"
)

// windowOf finds where a session's keys go, and the desktop window around
// it. The first call looks; later ones wait for its answer.
func (d *Daemon) windowOf(s *Session) (window, gui string) {
	s.locate.Do(func() {
		window := terminals.Identify(s.env)
		if window == "" {
			window = d.desktop.Console(s.pid)
		}
		gui := d.desktop.Locate(s.pid, s.cwd)
		if gui == "" && window == "" {
			gui = d.findByTitle(s)
		}
		if window == "" {
			window = gui
		}
		d.mu.Lock()
		s.window, s.gui = window, gui
		d.mu.Unlock()
		close(s.located)
		if window != "" {
			d.log.Println("session", s.pid, "is in", window)
		}
	})
	<-s.located
	d.mu.Lock()
	defer d.mu.Unlock()
	return s.window, s.gui
}

// findByTitle tells apart terminals that look alike: the session titles its
// own with a one-off marker, the desktop finds the window showing it, and
// the session puts its title back.
func (d *Daemon) findByTitle(s *Session) string {
	marker := "codex-micro " + newID()
	d.mu.Lock()
	d.send(s, map[string]string{"type": "title", "text": marker})
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.send(s, map[string]string{"type": "title", "text": ""})
		d.mu.Unlock()
	}()
	for range 10 {
		time.Sleep(200 * time.Millisecond)
		if window := d.desktop.Titled(marker); window != "" {
			return window
		}
	}
	return ""
}

// focus brings a session forward: its pane inside its terminal, then the
// terminal's window on the desktop.
func (d *Daemon) focus(s *Session) {
	window, gui := d.windowOf(s)
	d.mu.Lock()
	claude := s.claude
	d.mu.Unlock()
	switch {
	case window == "" && d.desktop.Show(claude):
	case window == "":
		d.desktop.Raise(s.pid)
	case terminals.Handles(window):
		client := terminals.Focus(window)
		if client != 0 {
			if found := d.desktop.Locate(client, s.cwd); found != "" {
				gui = found
			}
		}
		if gui != "" {
			d.desktop.Focus(gui)
		} else if client != 0 {
			d.desktop.Raise(client)
		} else {
			d.desktop.Raise(s.pid)
		}
	case gui != "":
		d.desktop.Focus(gui)
	default:
		d.desktop.Focus(window)
	}
}

// press types a key into a session's terminal.
func (d *Daemon) press(s *Session, c keys.Chord) bool {
	window, _ := d.windowOf(s)
	switch {
	case window == "":
		return false
	case terminals.Handles(window):
		return terminals.Press(window, c)
	}
	return d.desktop.Press(window, c)
}

// approve answers a session's permission prompt with Yes.
func (d *Daemon) approve(s *Session) bool {
	window, _ := d.windowOf(s)
	switch {
	case window == "":
		return false
	case terminals.Handles(window):
		return terminals.Approve(window)
	}
	return d.desktop.Approve(window)
}

// onFocus hears which window has focus. Sessions in tabs of one window
// share it: the one a control last went to is taken to be in front.
func (d *Daemon) onFocus(window string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.focused = nil
	if window == "" {
		return
	}
	for _, s := range d.sessions {
		if s.gui == window || s.window == window {
			if d.focused == nil || s == d.last {
				d.focused = s
			}
		}
	}
	if s := d.focused; s != nil {
		d.last = s
		d.look(s)
	}
}

// onAppFocus hears which session the Claude app's window turns to: its id
// there (local_ for one here, session_ for one elsewhere), "" for none.
func (d *Daemon) onAppFocus(id string) {
	d.findAppIDs()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.appKnown && d.appFront == id {
		return
	}
	d.appKnown, d.appFront = true, id
	// Looking at a finished answer reads it, here or elsewhere.
	for _, s := range d.sessions {
		if d.appIn(s) {
			d.look(s)
		}
	}
	for _, r := range d.remotes {
		if !d.appShows(r.id) {
			continue
		}
		switch r.state {
		case Unread:
			r.read, r.state, r.since = true, Idle, time.Now()
		case Background:
			r.read = true
		}
	}
	// One elsewhere waiting on you: what for, now rather than at the next look.
	if r := d.remoteFront(); r != nil && r.state == Awaiting && !r.asked {
		go d.askRemote(context.Background())
	}
	if id == "" {
		id = "no session"
	}
	d.log.Println("claude app shows", id)
	d.relight()
}

// look reads the answer of a session you look at: a finished one goes idle,
// and one still working in the background stays so, its answer read. The
// caller holds d.mu.
func (d *Daemon) look(s *Session) {
	switch s.state {
	case Unread, Error:
		d.setState(s, Idle, true)
	case Background:
		s.seen = true
	}
}

// appIn reports whether the Claude app's window shows a session here. The
// caller holds d.mu.
func (d *Daemon) appIn(s *Session) bool {
	return s.appID != "" && d.appKnown && d.appFront == s.appID
}

// appShows reports whether the Claude app shows a session elsewhere, which
// it names session_… where the servers say cse_…. The caller holds d.mu.
func (d *Daemon) appShows(id string) bool {
	name, ok := strings.CutPrefix(id, "cse_")
	return ok && d.appKnown && d.appFront == "session_"+name
}

// findAppIDs finds the Claude app's id of each session not matched to one
// yet, or since /clear changed its Claude Code id: as it attaches, as the
// app turns to a session, and as a question comes up. One the app doesn't
// run stays unmatched; one it matched keeps its id should the app not know
// the new Claude Code one.
func (d *Daemon) findAppIDs() {
	d.mu.Lock()
	need := false
	for _, s := range d.sessions {
		need = need || s.claude != "" && (s.appID == "" || s.appIDOf != s.claude)
	}
	appSessions := d.appSessions
	d.mu.Unlock()
	if !need {
		return
	}
	ids := appSessions()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.sessions {
		if s.claude != "" && (s.appID == "" || s.appIDOf != s.claude) {
			s.appIDOf = s.claude
			if id := ids[s.claude]; id != "" && id != s.appID {
				s.appID = id
				d.relight()
			}
		}
	}
}

// viewing is the session in front of you, and whether that is known: the
// one whose terminal has focus, else the one the Claude app's window shows
// (nil for one not here). The caller holds d.mu.
func (d *Daemon) viewing() (*Session, bool) {
	if d.live(d.focused) {
		return d.focused, true
	}
	if !d.appKnown {
		return nil, false
	}
	for _, s := range d.sessions {
		if s.appID != "" && s.appID == d.appFront {
			return s, true
		}
	}
	return nil, true
}

// questioning is the session whose question the agent keys answer: the one
// in front of you, while it asks one, so a question elsewhere leaves the
// keys to their sessions. With nothing to tell which is in front, the one
// that asked last. The caller holds d.mu.
func (d *Daemon) questioning() *Session {
	s, known := d.viewing()
	if !known {
		s = d.asking
	}
	if s != nil && s.question != nil {
		return s
	}
	return nil
}

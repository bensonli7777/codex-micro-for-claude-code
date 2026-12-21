//go:build darwin

package desktop

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dustinwdev/codex-micro-for-claude-code/internal/macos"
)

// The Claude app's question dialog is pressed the way an assistive tool
// presses it, through macOS's accessibility interface: that works whichever
// app is in front and wherever the keyboard's focus is, and types nothing
// (typed digits would pass through the input method, and land in whatever
// has the focus). It needs the Accessibility permission, as Hold does.
//
// The app, built on Electron, draws its window's contents for assistive
// tools only once one asks it to (AXManualAccessibility), which costs it
// some speed. So it is asked to as a question comes up, and told to stop
// once nothing was asked of the dialog for a while.

const (
	claudeApp = "com.anthropic.claudefordesktop"
	// The class of an option's row in the dialog, as the app's page names it.
	questionRow = "cds-question-row"

	appAnswers = 1.5 // seconds the app has to answer each thing asked of it
	appIdle    = 2 * time.Minute
	appDraws   = 3 * time.Second // how long its contents may take to show up
)

// appReader reads the Claude app's interface.
type appReader struct {
	mu     sync.Mutex
	pid    int         // the app asked to draw for assistive tools, 0 for none
	ours   bool        // it did not already, so it is told to stop in the end
	rest   *time.Timer // tells it to stop
	finder func() int  // the app's pid, 0 when it is not running; nil for claudeAppPID
}

// claudeAppPID is the running Claude app's pid, or 0.
func claudeAppPID() int {
	out, _ := output(2*time.Second, "lsappinfo", "info", "-only", "pid", "-app", claudeApp)
	return pidIn(out)
}

// pidIn reads the pid out of lsappinfo's line for it: "pid"=77387
func pidIn(info string) int {
	_, pid, _ := strings.Cut(info, "=")
	n, _ := strconv.Atoi(strings.TrimSpace(pid))
	return n
}

// dialog is the question dialog the app shows: the rows of its options, in
// order, and the button that turns to its next question, 0 for none.
type dialog struct {
	rows []macos.UI
	next macos.UI
}

// tree walks an app's interface, and lets go of all of it in the end.
type tree struct {
	held    []macos.UI
	dialogs []dialog
	drawn   bool // the window's contents are there to read
}

func (t *tree) release() {
	for _, e := range t.held {
		e.Release()
	}
}

func (t *tree) children(e macos.UI, attribute string) []macos.UI {
	kids := e.Elements(attribute)
	t.held = append(t.held, kids...)
	return kids
}

// walk looks through an element's descendants for question dialogs. up is
// the chain of elements above it, each with its children.
func (t *tree) walk(e macos.UI, up []level) {
	if len(t.held) > 20000 || len(up) > 150 {
		return
	}
	role := e.Text("AXRole")
	if role == "AXMenuBar" {
		return
	}
	kids := t.children(e, "AXChildren")
	if role == "AXWebArea" && len(kids) > 0 {
		t.drawn = true
	}
	if role == "AXList" {
		if rows := optionRows(kids, t); len(rows) > 0 {
			t.dialogs = append(t.dialogs, dialog{rows: rows, next: nextButton(up)})
			return
		}
	}
	up = append(up, level{e, kids})
	for _, kid := range kids {
		t.walk(kid, up)
	}
}

type level struct {
	element  macos.UI
	children []macos.UI
}

// optionRows finds the options among a list's items: each item holds one
// row, a checkbox to assistive tools.
func optionRows(items []macos.UI, t *tree) []macos.UI {
	var rows []macos.UI
	for _, item := range items {
		for _, e := range t.children(item, "AXChildren") {
			if e.Text("AXRole") == "AXCheckBox" && slices.Contains(e.Texts("AXDOMClassList"), questionRow) {
				rows = append(rows, e)
			}
		}
	}
	return rows
}

// nextButton finds the button that turns the dialog to its next question,
// above the list of its options: the one after the "1 of 3" between the
// two that page through the questions.
func nextButton(up []level) macos.UI {
	for i := len(up) - 1; i >= 0 && i >= len(up)-3; i-- {
		after := false
		for _, e := range up[i].children {
			switch role := e.Text("AXRole"); {
			case role == "AXButton" && after:
				return e
			default:
				after = role == "AXStaticText"
			}
		}
	}
	return 0
}

// read reads the app's interface for its question dialogs.
func read(pid int) *tree {
	t := &tree{}
	app := macos.AppUI(pid, appAnswers)
	if app == 0 {
		return t
	}
	t.held = append(t.held, app)
	for _, window := range t.children(app, "AXWindows") {
		t.walk(window, nil)
	}
	return t
}

// ready has the running Claude app draw for assistive tools, and returns
// its pid, 0 when it does not run or can't be asked. The caller holds r.mu.
func (r *appReader) ready() int {
	if !macos.AXIsProcessTrusted() {
		return 0
	}
	find := r.finder
	if find == nil {
		find = claudeAppPID
	}
	pid := find()
	if pid == 0 {
		r.pid = 0
		return 0
	}
	if r.pid != pid {
		t := read(pid)
		drawn := t.drawn
		t.release()
		app := macos.AppUI(pid, appAnswers)
		defer app.Release()
		if !drawn && !app.Set("AXManualAccessibility", true) {
			return 0
		}
		r.pid, r.ours = pid, !drawn
	}
	if r.rest != nil {
		r.rest.Stop()
	}
	r.rest = time.AfterFunc(appIdle, r.stop)
	return pid
}

// stop tells the app it need not draw for assistive tools any more, if it
// was this that asked it to.
func (r *appReader) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pid != 0 && r.ours {
		app := macos.AppUI(r.pid, appAnswers)
		app.Set("AXManualAccessibility", false)
		app.Release()
	}
	r.pid = 0
}

// find has do press something of the one question dialog of count options
// that the app shows, waiting a moment for the app to draw one.
func (r *appReader) find(count int, do func(dialog) bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	pid := r.ready()
	if pid == 0 {
		return false
	}
	deadline, tries := time.Now().Add(appDraws), 0
	for ; ; time.Sleep(150 * time.Millisecond) {
		t := read(pid)
		var found []dialog
		for _, d := range t.dialogs {
			if len(d.rows) == count {
				found = append(found, d)
			}
		}
		if len(found) == 1 {
			ok := do(found[0])
			t.release()
			return ok
		}
		if t.drawn {
			tries++
		}
		t.release()
		// Two alike, in two panes, leave no telling which is meant; none,
		// once the contents are there, may yet be on its way to the screen.
		if len(found) > 1 || tries > 4 || time.Now().After(deadline) {
			return false
		}
	}
}

func (m *MacOS) AppReady() {
	m.app.mu.Lock()
	defer m.app.mu.Unlock()
	m.app.ready()
}

func (m *MacOS) AppPick(option, count int) bool {
	return m.app.find(count, func(d dialog) bool {
		return option >= 0 && option < len(d.rows) && d.rows[option].Press()
	})
}

func (m *MacOS) AppNext(count int) bool {
	return m.app.find(count, func(d dialog) bool {
		return d.next != 0 && d.next.Press()
	})
}

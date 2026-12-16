package desktop

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

// The Claude app's Code tab keeps a record of each session it runs, naming
// it by an id of its own beside the Claude Code session's.
var appSessionID = regexp.MustCompile(`^local_[A-Za-z0-9-]{1,64}$`)

// remoteSessionID is the id Claude's servers give a session that runs on
// another computer or in the cloud: cse_ in their API, session_ in the app's
// own links, around the same name.
var remoteSessionID = regexp.MustCompile(`^(?:cse|session)_([A-Za-z0-9]{1,64})$`)

// claudeAppDir is where the Claude app keeps its data.
func claudeAppDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("APPDATA"), "Claude")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "Claude")
}

// AppSessions gives the Claude app's id (local_…) of each Claude Code
// session its Code tab runs, by the Claude Code session's id.
func AppSessions() map[string]string {
	ids := map[string]string{}
	records, _ := filepath.Glob(filepath.Join(claudeAppDir(), "claude-code-sessions", "*", "*", "local_*.json"))
	for _, path := range records {
		var r struct {
			ID     string `json:"sessionId"`
			Claude string `json:"cliSessionId"`
		}
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &r) == nil && r.Claude != "" && appSessionID.MatchString(r.ID) {
			ids[r.Claude] = r.ID
		}
	}
	return ids
}

// claudeAppLink is the link that opens a Claude Code session in the Claude
// app, or "" when the app doesn't run it. A session on another computer
// opens in the app's viewer for it.
func claudeAppLink(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if m := remoteSessionID.FindStringSubmatch(sessionID); m != nil {
		return "claude://code/session_" + m[1]
	}
	if id := AppSessions()[sessionID]; id != "" {
		return "claude://code/continue?session=" + id
	}
	return ""
}

// claudeAppLog is the Claude app's own log, where electron-log keeps it.
func claudeAppLog() string {
	switch runtime.GOOS {
	case "darwin":
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "Library", "Logs", "Claude", "main.log")
	case "windows":
		return filepath.Join(os.Getenv("APPDATA"), "Claude", "logs", "main.log")
	}
	return ""
}

// focusLine is what the Claude app logs as its window turns to a session:
// local_ for one it runs here, session_ for one elsewhere, null for none.
var focusLine = regexp.MustCompile(`LocalSessions\.setFocusedSession: sessionId=([A-Za-z0-9_-]+)`)

const (
	appLogEvery = 300 * time.Millisecond // how often the log is looked at
	appLogTail  = 1 << 20                // how far back the first look reads
)

// FollowClaudeApp calls onSession with the id of each session the Claude
// app's window turns to, "" for none, until the context ends. The app says
// so only in its log, so this reads it; the first call is the session it
// last turned to, if the log still holds that. Without the app, or should
// its log stop saying, onSession is never called.
func FollowClaudeApp(ctx context.Context, onSession func(id string)) {
	if path := claudeAppLog(); path != "" {
		followLog(ctx, path, appLogEvery, onSession)
	}
}

// followLog reads what is added to a log as it grows, from a new start when
// it is rotated, and calls onSession with each change of the session the
// app turned to last.
func followLog(ctx context.Context, path string, every time.Duration, onSession func(id string)) {
	var (
		at   int64 = -1 // how far the log has been read; -1 before the first look
		seen os.FileInfo
		last = "?"
	)
	for {
		if info, err := os.Stat(path); err == nil {
			start := at
			switch {
			case at < 0:
				start = max(0, info.Size()-appLogTail)
			case !os.SameFile(seen, info) || info.Size() < at:
				start = 0 // rotated: a new log
			}
			seen = info
			if id, end, ok := lastFocus(path, start, info.Size()); end >= 0 {
				at = end
				if ok && id != last {
					last = id
					onSession(id)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// lastFocus reads a log from start to end and finds the session the app
// turned to last in its whole lines; end is how far that took it, or -1 when
// the log couldn't be read. A line still being written is left for later.
func lastFocus(path string, start, end int64) (id string, read int64, ok bool) {
	if end <= start {
		return "", start, false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", -1, false
	}
	defer f.Close()
	data := make([]byte, end-start)
	n, err := f.ReadAt(data, start)
	if err != nil && err != io.EOF {
		return "", -1, false
	}
	data = data[:n]
	whole := len(data)
	for whole > 0 && data[whole-1] != '\n' {
		whole--
	}
	matches := focusLine.FindAllSubmatch(data[:whole], -1)
	if len(matches) == 0 {
		return "", start + int64(whole), false
	}
	id = string(matches[len(matches)-1][1])
	if id == "null" {
		id = ""
	}
	return id, start + int64(whole), true
}

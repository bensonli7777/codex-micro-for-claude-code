package desktop

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func focusAt(id string) string {
	return "2026-12-16 11:24:06 [info] [CCD] LocalSessions.setFocusedSession: sessionId=" + id + "\n"
}

func TestFollowingTheAppsLogHearsEachSessionItTurnsTo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.log")
	os.WriteFile(path, []byte("2026-12-16 [info] started\n"+focusAt("null")+focusAt("local_a")), 0o600)
	add := func(text string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(text)
		f.Close()
	}

	heard := make(chan string, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go followLog(ctx, path, 5*time.Millisecond, func(id string) { heard <- id })
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-heard:
			if got != want {
				t.Fatalf("heard %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("heard nothing, want %q", want)
		}
	}
	quiet := func() {
		t.Helper()
		select {
		case got := <-heard:
			t.Fatalf("heard %q, want nothing", got)
		case <-time.After(50 * time.Millisecond):
		}
	}

	expect("local_a") // where it stood

	// The null between two sessions is passed over; the same one again is
	// no news.
	add(focusAt("null") + focusAt("session_0114b") + "other\n")
	expect("session_0114b")
	add(focusAt("session_0114b"))
	quiet()

	// A line half written waits for its end.
	line := focusAt("local_c")
	add(line[:len(line)-6])
	quiet()
	add(line[len(line)-6:])
	expect("local_c")

	// Rotated: the new log is read from its start.
	os.Rename(path, path+".1")
	os.WriteFile(path, []byte(focusAt("null")), 0o600)
	expect("")
}

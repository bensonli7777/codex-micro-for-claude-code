//go:build darwin

package desktop

import "testing"

func TestPidInReadsLsappinfosLine(t *testing.T) {
	for line, want := range map[string]int{
		`"pid"=77387`:     77387,
		`"pid"=77387 `:    77387,
		``:                0, // the app is not running
		`"pid"=[ NULL ] `: 0,
	} {
		if got := pidIn(line); got != want {
			t.Errorf("pidIn(%q) = %d, want %d", line, got, want)
		}
	}
}

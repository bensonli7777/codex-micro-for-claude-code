package desktop

import "testing"

func TestASessionElsewhereLinksToTheAppsViewer(t *testing.T) {
	for id, want := range map[string]string{
		"cse_0114qTnmRfJybFFuoKkrCtPq":     "claude://code/session_0114qTnmRfJybFFuoKkrCtPq",
		"session_0114qTnmRfJybFFuoKkrCtPq": "claude://code/session_0114qTnmRfJybFFuoKkrCtPq",
		"cse_bad/../x":                     "",
		"":                                 "",
	} {
		if got := claudeAppLink(id); got != want {
			t.Errorf("claudeAppLink(%q) = %q, want %q", id, got, want)
		}
	}
}

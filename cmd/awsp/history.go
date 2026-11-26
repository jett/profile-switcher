package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

const (
	historyKeep = 20 // entries stored
	recentShow  = 5  // entries shown in the selector
)

// historyPath is $XDG_STATE_HOME/profile-switcher/awsp-history.json
// (default ~/.local/state/...).
func historyPath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "profile-switcher", "awsp-history.json")
}

type history struct {
	Recent []string `json:"recent"` // profile names, most recent first
}

func loadHistory() history {
	var h history
	if data, err := os.ReadFile(historyPath()); err == nil {
		_ = json.Unmarshal(data, &h)
	}
	return h
}

// recordHistory moves profile to the front of the history. Failures are
// ignored: history is a convenience.
func recordHistory(profile string) {
	h := loadHistory()
	h.Recent = slices.DeleteFunc(h.Recent, func(p string) bool { return p == profile })
	h.Recent = append([]string{profile}, h.Recent...)
	if len(h.Recent) > historyKeep {
		h.Recent = h.Recent[:historyKeep]
	}
	p := historyPath()
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	if data, err := json.Marshal(h); err == nil {
		_ = os.WriteFile(p, data, 0o600)
	}
}

// recentRows returns up to n rows for the most recently selected profiles
// that are still present in rows.
func recentRows(rows []row, names []string, n int) []row {
	byName := map[string]row{}
	for _, r := range rows {
		if _, ok := byName[r.Profile]; !ok {
			byName[r.Profile] = r
		}
	}
	var out []row
	for _, name := range names {
		if r, ok := byName[name]; ok {
			out = append(out, r)
			if len(out) == n {
				break
			}
		}
	}
	return out
}

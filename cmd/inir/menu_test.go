package main

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/snowarch/inir-cli/internal/ui"
)

func titles(found []entry) []string {
	var out []string
	for _, e := range found {
		out = append(out, e.title())
	}
	return out
}

func TestSearchFindsByWhatPeopleSay(t *testing.T) {
	all := entries(testRegistry(t))
	for query, want := range map[string]string{
		"prerelease":                    "channel",
		"beta":                          "channel",
		"how do i switch to prerelease": "channel",
		"undo":                          "rollback",
		"broken":                        "doctor",
		"preferences":                   "settings",
		"download widgets":              "hub",
		"Overview":                      "overview toggle",
		"upd":                           "update",
		"taskbar":                       "wbar toggle",
	} {
		if found := titles(search(all, query)); len(found) == 0 || found[0] != want {
			t.Errorf("%q found %q, want %q first", query, found, want)
		}
	}
	if found := search(all, "zzzz"); len(found) != 0 {
		t.Errorf("zzzz found %q", titles(found))
	}
	plain := titles(search(all, ""))
	if plain[0] != "settings" || slices.Contains(plain, "overview toggle") {
		t.Errorf("no query lists %q, want the commands alone", plain)
	}
	for _, n := range rootHidden {
		if slices.Contains(plain, n) {
			t.Errorf("the menu lists %q, which stays out of the first screen", n)
		}
	}
}

func press(m *menu, keys ...tea.KeyPressMsg) {
	for _, k := range keys {
		m.Update(k)
	}
}

func typed(s string) (keys []tea.KeyPressMsg) {
	for _, r := range s {
		keys = append(keys, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return keys
}

func TestMenuRunsOrExplains(t *testing.T) {
	all := entries(testRegistry(t))
	enter, down, tab := tea.KeyPressMsg{Code: tea.KeyEnter}, tea.KeyPressMsg{Code: tea.KeyDown}, tea.KeyPressMsg{Code: tea.KeyTab}

	m := newMenu(ui.Current(), all, "")
	press(m, typed("channel")...)
	press(m, enter)
	if m.run == nil || m.run.title() != "channel" {
		t.Errorf("enter on channel ran %v", m.run)
	}
	m = newMenu(ui.Current(), all, "wallpaperSelector")
	press(m, enter)
	if m.run != nil || m.explain == nil || m.explain.title() != "wallpaperSelector open" {
		t.Errorf("an action that needs a path: run %v, explain %v", m.run, m.explain)
	}
	m = newMenu(ui.Current(), all, "update")
	press(m, tab)
	if m.run != nil || m.explain == nil || m.explain.title() != "update" {
		t.Errorf("tab on update: run %v, explain %v", m.run, m.explain)
	}
	m = newMenu(ui.Current(), all, "zzzz")
	press(m, down, enter)
	if m.run != nil || m.explain != nil {
		t.Error("enter on nothing picked something")
	}
	m = newMenu(ui.Current(), all, "")
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 12})
	for range all {
		press(m, down)
		m.View()
	}
	if last := len(m.found) - 1; m.at != last {
		t.Errorf("down stops at %d, want %d", m.at, last)
	}
}

func TestMenuStaysClosedAwayFromATerminal(t *testing.T) {
	for _, args := range [][]string{nil, {"find", "update"}, {"nonsense"}} {
		if _, ok := menuOpens(args); ok {
			t.Errorf("%q opened the menu with no terminal", args)
		}
	}
}

package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/snowarch/inir-cli/internal/cli"
	"github.com/snowarch/inir-cli/internal/installer"
	"github.com/snowarch/inir-cli/internal/ipc"
	"github.com/snowarch/inir-cli/internal/ui"
)

type entry struct {
	words       []string
	desc, group string
	also        string
	needs       bool
	action      bool
}

func (e entry) title() string { return strings.Join(e.words, " ") }

func entries(reg *ipc.Registry) []entry {
	var out []entry
	for _, g := range helpGroups {
		for _, n := range g.Names {
			if c, ok := cli.LookupAny(n); ok && n != "find" && !slices.Contains(rootHidden, n) {
				also := c.Also
				for _, s := range c.Subs {
					also += " " + s.Name + " " + s.Desc
				}
				out = append(out, entry{words: []string{n}, desc: c.Desc, group: g.Title, also: also, needs: len(c.Subs) > 0 && !c.Asks})
			}
		}
	}
	if reg == nil {
		return out
	}
	for _, t := range reg.Targets {
		if _, taken := cli.LookupAny(t.Name); taken {
			continue
		}
		for _, f := range t.Functions {
			desc := f.Description
			if t.Family != "shared" {
				desc = familyTitle(t.Family) + ": " + desc
			}
			out = append(out, entry{words: []string{t.Name, f.Name}, desc: desc, also: t.Description, needs: len(f.Args) > 0, action: true})
		}
	}
	return out
}
func search(all []entry, query string) []entry {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return slices.DeleteFunc(slices.Clone(all), func(e entry) bool { return e.action })
	}
	type hit struct {
		entry
		words, score int
	}
	var hits []hit
	for _, e := range all {
		h := hit{entry: e}
		for _, w := range words {
			if s := closeness(e, w); s > 0 {
				h.words++
				h.score += s
			}
		}
		if h.words > 0 {
			hits = append(hits, h)
		}
	}
	best := 0
	for _, h := range hits {
		best = max(best, h.words)
	}
	hits = slices.DeleteFunc(hits, func(h hit) bool { return h.words < best })
	slices.SortStableFunc(hits, func(a, b hit) int { return b.score - a.score })
	out := make([]entry, len(hits))
	for i, h := range hits {
		out[i] = h.entry
	}
	return out
}

func closeness(e entry, word string) int {
	score := 0
	for _, w := range e.words {
		switch w = strings.ToLower(w); {
		case w == word:
			score = max(score, 12)
		case strings.HasPrefix(w, word):
			score = max(score, 8)
		case strings.Contains(w, word):
			score = max(score, 5)
		}
	}
	for text, worth := range map[string]int{e.also: 2, e.desc: 4} {
		if i := strings.Index(" "+strings.ToLower(text), " "+word); i >= 0 {
			score = max(score, worth)
		}
	}
	if score == 0 {
		return 0
	}
	switch e.words[len(e.words)-1] {
	case "toggle", "open":
		return score + 1
	case "status", "get", "close", "hide":
		return score - 1
	}
	if !e.action {
		return score + 2
	}
	return score
}

type menu struct {
	t             ui.Theme
	all, found    []entry
	input         textinput.Model
	at, top       int
	width, height int
	run, explain  *entry
}

func newMenu(t ui.Theme, all []entry, query string) *menu {
	in := textinput.New()
	in.Prompt = ui.G.Prompt + " "
	in.Placeholder = "type what you want to do"
	styles := in.Styles()
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(t.Accent).Bold(true)
	styles.Focused.Text = lipgloss.NewStyle().Foreground(t.Text)
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(t.Faint)
	styles.Cursor.Color = t.Accent
	in.SetStyles(styles)
	in.SetWidth(max(ui.Width()-8, 24))
	in.SetValue(query)
	in.CursorEnd()
	in.Focus()
	return &menu{t: t, all: all, found: search(all, query), input: in, width: ui.Width(), height: 24}
}

func (m *menu) Init() tea.Cmd { return textinput.Blink }

func (m *menu) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.input.SetWidth(max(m.width-8, 24))
		return m, nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "esc":
			return m, tea.Quit
		case "up", "ctrl+p", "shift+tab":
			m.at = max(m.at-1, 0)
			return m, nil
		case "down", "ctrl+n":
			m.at = max(min(m.at+1, len(m.found)-1), 0)
			return m, nil
		case "pgup":
			m.at = max(m.at-m.rows(), 0)
			return m, nil
		case "pgdown":
			m.at = max(min(m.at+m.rows(), len(m.found)-1), 0)
			return m, nil
		case "enter", "tab":
			if m.at >= len(m.found) {
				return m, nil
			}
			if e := m.found[m.at]; msg.String() == "tab" || e.needs {
				m.explain = &e
			} else {
				m.run = &e
			}
			return m, tea.Quit
		}
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != before {
		m.found, m.at, m.top = search(m.all, m.input.Value()), 0, 0
	}
	return m, cmd
}

func (m *menu) rows() int { return max(m.height-10, 3) }

func (m *menu) View() tea.View {
	accent := lipgloss.NewStyle().Foreground(m.t.Accent).Bold(true)
	text := lipgloss.NewStyle().Foreground(m.t.Text)
	muted := lipgloss.NewStyle().Foreground(m.t.Muted)
	faint := lipgloss.NewStyle().Foreground(m.t.Faint)
	var b strings.Builder
	ui.Header(&b, m.t, "inir", "everything it can do")
	b.WriteString("\n  " + m.input.View() + "\n\n")

	column := 0
	for _, e := range m.found {
		column = max(column, ansi.StringWidth(e.title()))
	}
	column = min(column, max(m.width*2/5, 12))
	var list []string
	row, group := 0, ""
	for i, e := range m.found {
		if m.input.Value() == "" && e.group != group {
			group = e.group
			if i > 0 {
				list = append(list, "")
			}
			list = append(list, "    "+muted.Bold(true).Render(group))
		}
		mark, title, desc := "  ", text, faint
		if i == m.at {
			mark, title, desc, row = accent.Render(ui.G.Here+" "), accent, text, len(list)
		}
		name := ansi.Truncate(e.title(), column, ui.G.Etc)
		name += strings.Repeat(" ", column-ansi.StringWidth(name))
		list = append(list, "  "+mark+title.Render(name)+"  "+desc.Render(ansi.Truncate(e.desc, max(m.width-column-8, 8), ui.G.Etc)))
	}
	if len(list) == 0 {
		list = []string{"    " + muted.Render("Nothing here does that. Try another word.")}
	}
	if row <= 1 {
		m.top = 0
	}
	m.top = max(min(m.top, row), row-m.rows()+1, 0)
	m.top = max(min(m.top, len(list)-m.rows()), 0)
	b.WriteString(strings.Join(list[m.top:min(m.top+m.rows(), len(list))], "\n"))
	enter, more := "enter run", ""
	if m.at < len(m.found) {
		e := m.found[m.at]
		if e.needs {
			enter = "enter how to use it"
		}
		more = ansi.Truncate(ansi.Wrap("inir "+e.title()+": "+e.desc, max(m.width-8, 8), " "), max(m.width-8, 8)*2, ui.G.Etc)
	}
	b.WriteString("\n\n" + lipgloss.NewStyle().Foreground(m.t.Muted).MarginLeft(4).Height(2).MaxHeight(2).Render(more))
	b.WriteString("\n    " + faint.Render(ansi.Truncate("↑↓ move · "+enter+" · tab more about it · esc leave", max(m.width-6, 8), ui.G.Etc)))
	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}
func menuOpens(args []string) (query string, ok bool) {
	if !installer.Interactive(nil) || os.Getenv("ACCESSIBLE") != "" {
		return "", false
	}
	switch {
	case len(args) == 0:
		return "", true
	case slices.Contains([]string{"-h", "--help"}, args[len(args)-1]):
		return "", false
	case args[0] == "find":
		return strings.Join(args[1:], " "), true
	case strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[0], "__"):
		return "", false
	}
	if _, ok := cli.LookupAny(args[0]); ok {
		return "", false
	}
	reg := loadRegistry()
	if reg == nil {
		return "", false
	}
	if _, ok := reg.Target(args[0]); ok {
		return "", false
	}
	return strings.Join(args, " "), true
}
func runMenu(query string) int {
	m := newMenu(ui.Current(), entries(loadRegistry()), query)
	if _, err := tea.NewProgram(m).Run(); err != nil {
		ui.Log("inir").Error(err)
		return 1
	}
	if m.explain != nil {
		code, _ := runHelp(m.explain.words)
		return code
	}
	if m.run == nil {
		return 0
	}
	lipgloss.Println("  " + lipgloss.NewStyle().Foreground(m.t.Faint).Render("$ ") +
		lipgloss.NewStyle().Foreground(m.t.Accent).Render("inir "+m.run.title()))
	exe, err := os.Executable()
	if err == nil {
		err = syscall.Exec(exe, append([]string{exe}, m.run.words...), os.Environ())
	}
	ui.Log("inir").Error(err)
	return 1
}
func runFind(query string) int {
	found := search(entries(loadRegistry()), query)
	for _, e := range found {
		fmt.Printf("inir %s\t%s\n", e.title(), e.desc)
	}
	if len(found) == 0 {
		return 1
	}
	return 0
}

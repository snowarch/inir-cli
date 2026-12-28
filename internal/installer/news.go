package installer

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/snowarch/inir-cli/internal/ui"
	"github.com/snowarch/inir-cli/internal/updatecheck"
)

var kindTitles = map[string]string{"new": "New", "changed": "Changed", "faster": "Faster", "fixed": "Fixed", "removed": "Gone"}

// newsRows draws what an update brings: each release under its name, its
// notes by what they are, and where each one happens in a column of its own.
// The one title already names goes without its heading.
func newsRows(t ui.Theme, releases []updatecheck.Released, title string, w int) (out []string) {
	style := lipgloss.NewStyle()
	text, muted, faint := style.Foreground(t.Text), style.Foreground(t.Muted), style.Foreground(t.Faint)
	for i, r := range releases {
		if i > 0 {
			out = append(out, "")
		}
		meta := r.Version
		if r.Date != "" {
			meta += " · " + r.Date
		}
		if r.Name+" "+meta != title {
			out = append(out, text.Bold(true).Render(r.Name)+" "+faint.Render(meta), "")
		}
		if r.Summary != "" {
			out = append(out, strings.Split(muted.Render(ansi.Wrap(r.Summary, w, " ")), "\n")...)
			out = append(out, "")
		}
		if len(r.Notes) == 0 {
			out = append(out, muted.Render("Upkeep: nothing you would notice"))
			continue
		}
		column := 0
		for _, n := range r.Notes {
			column = max(column, ansi.StringWidth(n.Area))
		}
		// An area too long for a column (or a terminal too narrow for one) heads its notes instead.
		columns := column > 0 && column <= 13 && w >= 56
		kind, area := "?", ""
		for _, n := range r.Notes {
			if n.Kind != kind {
				kind, area = n.Kind, ""
				if len(out) > 0 && out[len(out)-1] != "" {
					out = append(out, "")
				}
				if title := kindTitles[kind]; title != "" {
					out = append(out, style.Foreground(t.Accent).Render(title))
				}
			}
			lead, under := "  ", "  "
			switch {
			case columns:
				under = strings.Repeat(" ", column+4)
				lead = "  " + faint.Render(n.Area) + strings.Repeat(" ", column+2-ansi.StringWidth(n.Area))
			case n.Area != area:
				area = n.Area
				out = append(out, "  "+muted.Bold(true).Render(ansi.Truncate(area, w-2, ui.G.Etc)))
			}
			if !columns {
				lead, under = "  "+faint.Render(ui.G.Dot+" "), "    "
			}
			for i, l := range strings.Split(ansi.Wrap(n.Text, w-ansi.StringWidth(under), " "), "\n") {
				if i > 0 {
					lead = under
				}
				out = append(out, lead+text.Render(l))
			}
		}
	}
	return out
}

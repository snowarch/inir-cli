package ui

import (
	"image/color"
	"math"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
)

// Mono is a terminal asked to show no colour: what colour alone would say
// needs a shape too.
var Mono = os.Getenv("NO_COLOR") != ""

// Mark is iNiR's mark in half blocks, size pixels a side (8 or 12, two to a
// row): the N whose right stem is an i. Its diagonal is lit from the top down
// to lit (0 to 1), so a running job draws it.
func Mark(t Theme, size int, lit float64) []string {
	stem := size / 4
	pixel := func(x, y int) color.Color {
		switch {
		case x >= size-stem && y != stem && (size <= 8 || y != stem+1 || y > stem):
			return t.Text // the i: a dot, a gap, a stem
		case x >= size-stem:
			return nil
		}
		at := float64(size-stem) * float64(y) / float64(size-1)
		if d := float64(x) - math.Round(at); d >= 0 && d < float64(stem) {
			if (float64(y)+0.5)/float64(size) <= lit {
				return t.Accent
			}
			return t.Track
		}
		if x < stem {
			return t.Text
		}
		return nil
	}
	rows := make([]string, 0, size/2)
	for y := 0; y < size; y += 2 {
		var b strings.Builder
		for x := range size {
			top, bottom := pixel(x, y), pixel(x, y+1)
			style := lipgloss.NewStyle()
			switch {
			case top == nil && bottom == nil:
				b.WriteByte(' ')
			case bottom == nil:
				b.WriteString(style.Foreground(top).Render("▀"))
			case top == nil:
				b.WriteString(style.Foreground(bottom).Render("▄"))
			case Same(top, bottom) || Mono:
				b.WriteString(style.Foreground(top).Render("█"))
			default:
				b.WriteString(style.Foreground(top).Background(bottom).Render("▀"))
			}
		}
		rows = append(rows, b.String())
	}
	return rows
}

// Bar is a line width cells long, filled to done (0 to 1) by the half cell.
func Bar(t Theme, width int, done float64) string {
	halves := int(math.Round(min(max(done, 0), 1) * float64(width*2)))
	full, half := halves/2, halves%2
	if G.Half == "" {
		half = 0
	}
	out := lipgloss.NewStyle().Foreground(t.Accent).Render(strings.Repeat(G.Full, full) + strings.Repeat(G.Half, half))
	return out + lipgloss.NewStyle().Foreground(t.Track).Render(strings.Repeat(G.Track, max(width-full-half, 0)))
}

// Shimmer is text with a light passing over it: frame counts up while the
// work it names goes on.
func Shimmer(t Theme, text string, frame int) string {
	if Console || Mono { // no shades to pass it with
		return lipgloss.NewStyle().Bold(true).Foreground(t.Text).Render(text) + " " +
			lipgloss.NewStyle().Foreground(t.Accent).Render(string(`|/-\`[frame/3%4]))
	}
	runes := []rune(text)
	const spread = 5.0
	at := float64(frame%(len(runes)+24)) - spread
	var b strings.Builder
	for i, r := range runes {
		near := max(0, 1-math.Abs(float64(i)-at)/spread)
		b.WriteString(lipgloss.NewStyle().Bold(true).Foreground(Mix(t.Text, t.Accent, near)).Render(string(r)))
	}
	return b.String()
}

// Mix goes from a to b as x goes from 0 to 1.
func Mix(a, b color.Color, x float64) color.Color {
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	at := func(p, q uint32) uint8 { return uint8((float64(p) + (float64(q)-float64(p))*x) / 257) }
	return color.RGBA{at(ar, br), at(ag, bg), at(ab, bb), 255}
}

// Same reports whether two colours paint alike.
func Same(a, b color.Color) bool {
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	return ar == br && ag == bg && ab == bb
}

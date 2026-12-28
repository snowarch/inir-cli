package ui

import "os"

// Glyphs are the signs the screens draw with.
type Glyphs struct {
	Full, Half, Track   string // a bar: filled, filled halfway, still to fill
	Done, Failed, Here  string
	Prompt, On, Off     string
	Dot, Up, Down, Side string
	Rule, Etc           string
}

// Console is Linux's own text console, where a machine with no desktop yet
// installs iNiR: sixteen colours and a font of 256 signs.
var Console = os.Getenv("TERM") == "linux"

// G is the set this terminal can show.
var G = func() Glyphs {
	if Console {
		return Glyphs{Full: "■", Track: "·", Done: "√", Failed: "x", Here: "►", Prompt: ">", On: "■", Off: "·",
			Dot: "·", Up: "↑", Down: "↓", Side: "←→", Rule: "│", Etc: ".."}
	}
	g := Glyphs{Full: "━", Half: "╸", Track: "━", Done: "✓", Failed: "✗", Here: "▸", Prompt: "❯", On: "●", Off: "○",
		Dot: "•", Up: "↑", Down: "↓", Side: "←→", Rule: "│", Etc: "…"}
	if Mono {
		g.Track = "─"
	}
	return g
}()

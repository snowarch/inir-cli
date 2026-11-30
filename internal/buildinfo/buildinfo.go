// Package buildinfo holds what a release stamps into the binary (goreleaser ldflags).
package buildinfo

import (
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
)

var (
	Version = "dev"
	Commit  = ""
)

// String is "VERSION (COMMIT)"; a `go build` from a checkout falls back to the VCS stamp.
func String() string {
	commit := Commit
	if commit == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					commit = s.Value[:7]
				}
			}
		}
	}
	if commit == "" {
		return Version
	}
	return Version + " (" + commit + ")"
}

// Newer reports whether version a is above b.
func Newer(a, b string) bool { return slices.Compare(versionKey(a), versionKey(b)) > 0 }

func versionKey(text string) []int {
	if text == "" {
		text = "0"
	}
	var out []int
	for _, piece := range strings.Split(strings.SplitN(text, "-", 2)[0], ".") {
		n, err := strconv.Atoi(piece)
		if err != nil || n < 0 {
			n = 0
		}
		out = append(out, n)
	}
	for len(out) < 3 {
		out = append(out, 0)
	}
	return out
}

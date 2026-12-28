package updatecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/hub"
)

// News is what an update brings, in the words of someone using the desktop:
// the terminal and every family draw this same list.
type News struct {
	From     string     `json:"from"` // the version that runs
	To       string     `json:"to"`   // the version it becomes
	Channel  string     `json:"channel"`
	Behind   int        `json:"behind"` // commits
	Releases []Released `json:"releases"`
	Recent   []Released `json:"recent,omitempty"` // with no commits waiting, what the version that runs brought last
}

// Released is a new version of the base or of something from the hub, newest first.
type Released struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Date    string `json:"date,omitempty"`
	Summary string `json:"summary,omitempty"`
	Notes   []Note `json:"notes"`
}

// Note is one thing a person would notice. Kind is new, changed, faster,
// fixed, removed or "" (its author did not say); Area is where it happens.
type Note struct {
	Kind string `json:"kind"`
	Area string `json:"area,omitempty"`
	Text string `json:"text"`
}

var (
	releaseLine = regexp.MustCompile(`^\[([^\]]+)\](?: - (\S+))?`)
	reference   = regexp.MustCompile(` ?\((?:\[[^\]]*#\d+\]\([^)]*\)(?:, )?)+\)`)
	link        = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	emphasis    = strings.NewReplacer("**", "", "__", "", "`", "")
	subject     = regexp.MustCompile(`^([a-z]+)(?:\(([^)]*)\))?!?: (.+)`)
	changelogs  = map[string]string{"added": "new", "changed": "changed", "improved": "changed", "performance": "faster",
		"fixed": "fixed", "security": "fixed", "removed": "removed", "deprecated": "removed"}
	commits  = map[string]string{"feat": "new", "perf": "faster", "fix": "fixed", "revert": "changed"}
	kinds    = []string{"new", "changed", "faster", "fixed", "removed", ""}
	families = map[string]string{"ii": "Material", "material": "Material", "iris": "iRiS", "waffle": "Waffle",
		"nihil": "NiHiL", "ansi": "ANSi", "i18n": "Languages", "ipc": "IPC", "osd": "OSD", "ai": "AI", "sddm": "Login"}
)

func plain(md string) string {
	return strings.TrimSpace(emphasis.Replace(link.ReplaceAllString(reference.ReplaceAllString(md, ""), "$1")))
}

// Changelog is the releases above version from in a Keep a Changelog file, as
// it orders them. Maintenance versions have no entry, so versions are
// compared, never looked up.
func Changelog(md, from string) []Released {
	var out []Released
	for _, section := range strings.Split("\n"+md, "\n## ")[1:] {
		head, body, _ := strings.Cut(section, "\n")
		m := releaseLine.FindStringSubmatch(head)
		if m == nil || m[1] != "Unreleased" && !buildinfo.Newer(m[1], from) {
			continue
		}
		r := Released{Name: "iNiR", Version: m[1], Date: m[2]}
		if m[1] == "Unreleased" {
			r.Version = ""
		}
		var kind, area string
		skip, item := false, false
		for _, l := range strings.Split(body, "\n") {
			text := strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(l, "### "):
				title := strings.TrimSpace(l[4:])
				key := strings.ToLower(title)
				// The issue list and the credits live on the release page.
				skip = strings.HasPrefix(key, "issues") || key == "contributors"
				known := false
				if kind, known = changelogs[key]; !known {
					area = title
				} else {
					area = ""
				}
				item = false
			case strings.HasPrefix(l, "#### "):
				area, item = strings.TrimSpace(l[5:]), false
			case skip:
			case strings.HasPrefix(text, "- "):
				r.Notes = append(r.Notes, Note{kind, area, plain(text[2:])})
				item = true
			case text == "" || strings.HasPrefix(text, "<") || strings.HasPrefix(text, "!["):
				item = false
			case item: // a wrapped bullet
				last := &r.Notes[len(r.Notes)-1]
				last.Text += " " + plain(text)
			case len(r.Notes) == 0 && kind == "" && area == "":
				r.Summary = strings.TrimSpace(r.Summary + " " + plain(text))
			}
		}
		out = append(out, r)
	}
	return out
}

// Commits says commit subjects as notes: "fix(dock): b" is a fix in Dock that
// reads "B". Upkeep nobody would notice is left out.
func Commits(subjects []string) []Note {
	var out []Note
	for _, s := range subjects {
		m := subject.FindStringSubmatch(s)
		if m == nil {
			out = append(out, Note{Text: s})
			continue
		}
		kind, told := commits[m[1]]
		if !told {
			continue
		}
		area := families[m[2]]
		if area == "" {
			area = upper(m[2])
		}
		out = append(out, Note{kind, area, upper(m[3])})
	}
	slices.SortStableFunc(out, func(a, b Note) int { return slices.Index(kinds, a.Kind) - slices.Index(kinds, b.Kind) })
	return out
}

func upper(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Between is what the base brings from commit a to commit b: the changelog's
// new releases or, when there is none (a branch, a maintenance version), what
// its commits say.
func Between(ctx context.Context, repo, a, b, from string) []Released {
	md, _ := git(ctx, repo, "show", b+":CHANGELOG.md")
	if releases := Changelog(md, from); len(releases) > 0 {
		return releases
	}
	log, _ := git(ctx, repo, "log", "--no-merges", "--format=%s", a+".."+b)
	if log == "" {
		return nil
	}
	version, _ := git(ctx, repo, "show", b+":VERSION")
	version, _, _ = strings.Cut(version, "\n")
	return []Released{{Name: "iNiR", Version: strings.TrimSpace(version), Notes: Commits(strings.Split(log, "\n"))}}
}

// Look asks the base's upstream and the hub, at once, what is new. from is
// the version that runs and at the commit it came from ("" for the
// checkout's own). fetch false reads what an earlier look brought.
func Look(ctx context.Context, repo, from, at string, fetch bool) (News, error) {
	n := News{From: from, To: from}
	var wg sync.WaitGroup
	var items []hub.Release
	wg.Go(func() {
		age := time.Duration(0)
		if !fetch {
			age = hub.Cached
		}
		items = hub.Default().Releases(age)
	})
	err := n.base(ctx, repo, at, fetch)
	wg.Wait()
	for _, i := range items {
		r := Released{Name: i.Name, Version: i.Version, Notes: []Note{}}
		for _, text := range i.Notes {
			r.Notes = append(r.Notes, Note{Text: strings.TrimSuffix(plain(text), ".")})
		}
		n.Releases = append(n.Releases, r)
	}
	return n, err
}

func (n *News) base(ctx context.Context, repo, at string, fetch bool) error {
	if repo == "" {
		return nil
	}
	upstream, err := git(ctx, repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if err != nil {
		return nil // nothing to compare with: setup works out what to track
	}
	if remote, branch, _ := strings.Cut(upstream, "/"); fetch {
		n.Channel = branch
		if _, err := git(ctx, repo, "fetch", "--quiet", "--no-tags", remote); err != nil {
			return err
		}
	} else {
		n.Channel = branch
	}
	count, err := git(ctx, repo, "rev-list", "--count", "HEAD.."+upstream)
	if err != nil {
		return err
	}
	if _, err := fmt.Sscan(count, &n.Behind); err != nil {
		return err
	}
	if n.Behind == 0 {
		return nil
	}
	if version, err := git(ctx, repo, "show", upstream+":VERSION"); err == nil {
		version, _, _ = strings.Cut(version, "\n")
		n.To = strings.TrimSpace(version)
	}
	if at == "" {
		at = "HEAD"
	}
	n.Releases = Between(ctx, repo, at, upstream, n.From)
	return nil
}

// NewsCommand is `inir cli update-news REPO VERSION`: what is waiting, from
// what the last check fetched, as json.
func NewsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || !filepath.IsAbs(args[0]) {
		fmt.Fprintln(stderr, "usage: inir cli update-news REPO VERSION")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, err := Look(ctx, args[0], args[1], "", false)
	if err != nil {
		fmt.Fprintln(stderr, "update news:", err)
		return 1
	}
	if n.Releases == nil {
		n.Releases = []Released{}
	}
	if n.Behind == 0 {
		if log, _ := git(ctx, args[0], "log", "--no-merges", "--format=%s", "-40"); log != "" {
			n.Recent = []Released{{Name: "iNiR", Version: args[1], Notes: Commits(strings.Split(log, "\n"))}}
		}
	}
	if err := json.NewEncoder(stdout).Encode(n); err != nil {
		fmt.Fprintln(stderr, "update news:", err)
		return 1
	}
	return 0
}

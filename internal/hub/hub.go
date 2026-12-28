// Package hub is the iNiR Hub: the client that browses, installs, updates and removes what a hub
// source lists (every package checked against the sha256 its index gives, unpacked into a staging
// folder and swapped into place in one rename), and the tooling that validates a hub repo and builds
// its catalogue.
package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/netdown"
	"github.com/snowarch/inir-cli/internal/shell"
	"github.com/snowarch/inir-cli/internal/theme"
)

var (
	Official   = "https://inir.space/hub/index.json"
	Prerelease = "https://inir.space/hub/prerelease/index.json"
)

const (
	DefaultMaxAge = 6 * time.Hour
	// Cached never fetches; any other max age fetches a source whose copy is older.
	Cached = time.Duration(-1)
)

// Exit codes the shell's Hub page and scripts read.
const (
	ExitError        = 1
	ExitUsage        = 2
	ExitConflict     = 3 // a local item of that name exists that the hub did not install
	ExitIncompatible = 4 // needs a newer iNiR
	ExitNetwork      = 5
	ExitIntegrity    = 6 // package failed its checksum or its limits
	ExitUnknown      = 7
	ExitPulled       = 8 // the hub pulled this item or version
	ExitConsent      = 9 // a changed declaration needs explicit approval
)

type Error struct {
	Msg  string
	Code int
}

func (e *Error) Error() string { return e.Msg }

func fail(code int, format string, a ...any) error { return &Error{fmt.Sprintf(format, a...), code} }

// Code is the exit code an error stands for.
func Code(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ExitError
}

// Kind is one sort of item: its folder in a hub repo and the file iNiR itself reads. Plugins
// (families, components, Designs) install into the plugins dir and are linked into the shell at
// the path their listing `provides`.
type Kind struct {
	Name, Dir, Native, Label string
	Plugin                   bool
}

var Kinds = []Kind{
	{"widget", "widgets", "widget.json", "Widget", false},
	{"theme", "themes", "theme.json", "Colour theme", false},
	{"iris-theme", "iris-themes", "theme.json", "iRiS theme", false},
	{"webapp", "webapps", "manifest.json", "Web app", false},
	{"family", "families", "plugin.json", "Family", true},
	{"component", "components", "plugin.json", "Component", true},
	{"design", "designs", "plugin.json", "Design", true},
}

func KindOf(name string) (Kind, bool) {
	for _, k := range Kinds {
		if k.Name == name {
			return k, true
		}
	}
	return Kind{}, false
}

func KindNames() []string {
	var out []string
	for _, k := range Kinds {
		out = append(out, k.Name)
	}
	return out
}

// limits: package bytes, unpacked bytes, files. A family is ~500 files and ~7 MB of QML.
func (k Kind) limits() (int64, int64, int) {
	if k.Plugin {
		return 32 << 20, 64 << 20, 4000
	}
	return 4 << 20, 12 << 20, 400
}

var (
	idRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,46}[a-z0-9]$`)
	pluginIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,46}[a-z0-9]$`) // Material's id is "ii"
	semverRE   = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)
	segmentRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
)

func validID(k Kind, id string) bool {
	if k.Plugin {
		return pluginIDRE.MatchString(id)
	}
	return idRE.MatchString(id)
}

// baseModules: inir's own folders under modules/, where no plugin may land.
var baseModules = []string{"background", "common", "shared"}

// validProvides: where a plugin links in the shell, modules/<a>[/<b>...], never a path the index aims elsewhere.
func validProvides(p string) bool {
	parts := strings.Split(p, "/")
	if len(parts) < 2 || parts[0] != "modules" {
		return false
	}
	for _, s := range parts[1:] {
		if !segmentRE.MatchString(s) {
			return false
		}
	}
	return true
}

// Env is where the hub reads and writes on this machine.
type Env struct {
	ConfigHome       string // XDG_CONFIG_HOME
	State            string // installed.json and its lock
	Cache            string // fetched indexes and packages
	Plugins          string // installed families, components and Designs
	Shell            string // the shell's runtime dir (shell.qml), where plugins are linked; "" when none
	Version          string
	Sources          []string
	ReachApprovals   map[string]bool // explicit, candidate-specific approvals for this invocation
	ExpectedRegistry string          // optional baseline for a prepared or rollback operation
	RegistryToken    string          // set under lock after a successful operation
	CandidateBase    bool            // setup checks the selected checkout, not the still-installed copy
	PreserveHeld     bool            // base preflight may keep a validated installed community component

	pulled map[string][]Pull // per source, from its index
}

func Default() *Env {
	home, _ := os.UserHomeDir()
	xdg := func(name, fallback string) string {
		if v := os.Getenv(name); strings.HasPrefix(v, "/") {
			return v
		}
		return filepath.Join(home, fallback)
	}
	e := &Env{
		ConfigHome:    xdg("XDG_CONFIG_HOME", ".config"),
		State:         filepath.Join(xdg("XDG_STATE_HOME", ".local/state"), "inir", "hub"),
		Cache:         filepath.Join(xdg("XDG_CACHE_HOME", ".cache"), "inir", "hub"),
		Plugins:       filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "inir", "plugins"),
		Version:       "0.0.0",
		CandidateBase: os.Getenv("INIR_HUB_CANDIDATE_BASE") == "1",
	}
	for _, dir := range shell.ConfigDirs() {
		if real, ok := shell.Installed(dir); ok {
			e.Shell = real
			break
		}
	}
	if b, err := os.ReadFile(filepath.Join(e.Shell, "VERSION")); err == nil && e.Shell != "" {
		e.Version = strings.TrimSpace(string(b))
	}
	e.Sources = e.sources()
	return e
}

// userConfig is Directories.shellConfig as the shell resolves it: inir, or a real legacy illogical-impulse folder.
func (e *Env) userConfig() string {
	inir, legacy := filepath.Join(e.ConfigHome, "inir"), filepath.Join(e.ConfigHome, "illogical-impulse")
	if st, err := os.Lstat(legacy); err == nil && st.Mode()&os.ModeSymlink != 0 && isDir(inir) {
		return inir
	}
	if isDir(legacy) {
		return legacy
	}
	return inir
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func (e *Env) sources() []string {
	if env := strings.Fields(strings.ReplaceAll(os.Getenv("INIR_HUB_SOURCES"), ",", " ")); len(env) > 0 {
		return env
	}
	out := []string{Official}
	if e.branch() == "prerelease" {
		out = append(out, Prerelease)
	}
	var config struct {
		Hub struct {
			Sources []any `json:"sources"`
		} `json:"hub"`
	}
	if b, err := os.ReadFile(filepath.Join(e.userConfig(), "config.json")); err == nil && json.Unmarshal(b, &config) == nil {
		for _, s := range config.Hub.Sources {
			if s, ok := s.(string); ok && strings.TrimSpace(s) != "" && !slices.Contains(out, strings.TrimSpace(s)) {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func (e *Env) checkout() string {
	var v struct {
		RepoPath string `json:"repo_path"`
	}
	if b, err := os.ReadFile(filepath.Join(e.userConfig(), "version.json")); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	for _, dir := range []string{os.Getenv("INIR_REPO_ROOT"), e.Shell, v.RepoPath} {
		if dir != "" && exists(filepath.Join(dir, ".git")) {
			return dir
		}
	}
	return ""
}

func (e *Env) branch() string {
	dir := e.checkout()
	if dir == "" {
		return ""
	}
	out, _ := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD").Output()
	return strings.TrimSpace(string(out))
}

var baseCommitRE = regexp.MustCompile(`^[a-fA-F0-9]{7,64}$`)

func (e *Env) hasBase(commit string) bool {
	dir := e.checkout()
	if dir == "" || !baseCommitRE.MatchString(commit) {
		return false
	}
	head := "HEAD"
	if !e.CandidateBase {
		// A repo-copy can be behind its checkout after a rollback or a failed
		// update. Only the installed commit is evidence that its QML APIs exist.
		var stamp map[string]any
		b, err := os.ReadFile(filepath.Join(e.userConfig(), "version.json"))
		if err == nil && json.Unmarshal(b, &stamp) == nil {
			mode := str(stamp, "install_mode")
			if mode == "" {
				mode = str(stamp, "installMode")
			}
			repo := str(stamp, "repo_path")
			if repo == "" {
				repo = str(stamp, "repoPath")
			}
			if mode == "repo-copy" || (mode == "" && repo != "" && e.Shell != dir) {
				head = str(stamp, "commit")
				if !baseCommitRE.MatchString(head) {
					return false
				}
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil {
			return false
		}
	}
	return exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", commit, head).Run() == nil
}

// target is where iNiR loads each kind from; never a path the index chooses.
func (e *Env) target(kind, id string) string {
	switch kind {
	case "widget":
		return filepath.Join(e.ConfigHome, "inir", "widgets", id) // services/CustomWidgets.qml
	case "webapp":
		return filepath.Join(e.userConfig(), "plugins", id) // scripts/scan-plugins.py
	case "theme":
		return filepath.Join(e.userConfig(), "themes", id+".json") // modules/ii/settings/ThemesConfig.qml
	case "iris-theme":
		return filepath.Join(e.userConfig(), "iris", "themes", id+".json") // modules/iris/settings/IrisThemes.qml
	}
	return filepath.Join(e.Plugins, id)
}

func (e *Env) present(kind, id string) bool { return exists(e.target(kind, id)) }

// changesAfter is what an update brings: the catalogue's notes for every version above the one installed.
func changesAfter(item Item, installed Record) []any {
	out := []any{}
	list, _ := item["changes"].([]any)
	for _, c := range list {
		if m, ok := c.(map[string]any); ok && newerRelease(str(m, "version"), versionEpoch(item), installed.Version, installed.VersionEpoch) {
			out = append(out, m)
		}
	}
	return out
}

func toURL(source string) string {
	if strings.Contains(source, "://") {
		return source
	}
	if strings.HasPrefix(source, "~/") {
		home, _ := os.UserHomeDir()
		source = filepath.Join(home, source[2:])
	}
	p, err := filepath.Abs(source)
	if err == nil {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
	}
	if isDir(p) {
		p = filepath.Join(p, "index.json")
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func (e *Env) fetch(raw string, limit int64) ([]byte, error) {
	var body io.ReadCloser
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fail(ExitNetwork, "%s: %v", raw, err)
	}
	if u.Scheme == "file" {
		f, err := os.Open(u.Path)
		if err != nil {
			return nil, fail(ExitNetwork, "%s: %v", raw, err)
		}
		body = f
	} else {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			return nil, fail(ExitNetwork, "%s: %v", raw, err)
		}
		req.Header.Set("User-Agent", "inir-hub/"+e.Version)
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			return nil, fail(ExitNetwork, "%s: %v", raw, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if cause := netdown.Cause(resp); cause != "" {
				return nil, fail(ExitNetwork, "%s", cause)
			}
			return nil, fail(ExitNetwork, "%s: HTTP %d", raw, resp.StatusCode)
		}
		// Reject a known oversized body before allocating a package-sized buffer.
		// Keep the bounded reader for streams, decompression and inaccurate lengths.
		if resp.ContentLength > limit {
			resp.Body.Close()
			return nil, fail(ExitIntegrity, "%s: larger than %d KB", raw, limit/1024)
		}
		body = resp.Body
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fail(ExitNetwork, "%s: %v", raw, err)
	}
	if int64(len(data)) > limit {
		return nil, fail(ExitIntegrity, "%s: larger than %d KB", raw, limit/1024)
	}
	return data, nil
}

// Source is one catalogue as status reports it.
type Source struct {
	Source  string `json:"source"`
	URL     string `json:"url"`
	Fetched int64  `json:"fetched"`
	Error   string `json:"error"`
	Count   int    `json:"count"`
	Name    string `json:"name"`
}

type index struct {
	Name   string
	Home   string
	Base   string
	Items  []map[string]any
	Pulled []Pull
}

type cacheFile struct {
	Fetched int64           `json:"fetched"`
	URL     string          `json:"url"`
	Index   json.RawMessage `json:"index"`
	Error   string          `json:"error,omitempty"`
}

func parseIndex(data []byte) (*index, bool) {
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return nil, false
	}
	items, ok := raw["items"].([]any)
	if schema, _ := raw["schema"].(float64); schema != 1 || !ok {
		return nil, false
	}
	out := &index{}
	out.Name, _ = raw["name"].(string)
	out.Home, _ = raw["home"].(string)
	out.Base, _ = raw["base"].(string)
	out.Pulled = parsePulls(raw["blocked"])
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			out.Items = append(out.Items, m)
		}
	}
	return out, true
}

func (e *Env) cachePath(source string) string {
	sum := sha1.Sum([]byte(toURL(source)))
	return filepath.Join(e.Cache, "index-"+hex.EncodeToString(sum[:])[:12]+".json")
}

func (e *Env) readCache(source string) (*cacheFile, *index) {
	b, err := os.ReadFile(e.cachePath(source))
	if err != nil {
		return nil, nil
	}
	var c cacheFile
	if json.Unmarshal(b, &c) != nil {
		return nil, nil
	}
	idx, ok := parseIndex(c.Index)
	if !ok {
		return nil, nil
	}
	return &c, idx
}

func writeAtomic(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".hub-write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func (e *Env) syncSource(source string) Source {
	u := toURL(source)
	state := Source{Source: source, URL: u}
	data, err := e.fetch(u, 2<<20)
	if err == nil {
		idx, ok := parseIndex(data)
		if !ok {
			err = fmt.Errorf("%s: not an iNiR Hub index (schema 1)", u)
		} else {
			now := time.Now().Unix()
			payload, _ := json.Marshal(cacheFile{Fetched: now, URL: u, Index: data})
			if err = writeAtomic(e.cachePath(source), payload); err == nil {
				state.Fetched, state.Count, state.Name = now, len(idx.Items), idx.Name
				return state
			}
		}
	}
	state.Error = err.Error()
	if c, idx := e.readCache(source); c != nil {
		state.Fetched, state.Count, state.Name = c.Fetched, len(idx.Items), idx.Name
		c.Error = state.Error
		if payload, err := json.Marshal(c); err == nil {
			_ = writeAtomic(e.cachePath(source), payload)
		}
	}
	return state
}

// Item is one catalogue entry as the index lists it, plus where it came from and its state here.
type Item = map[string]any

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func strs(m map[string]any, key string) []string {
	var out []string
	list, _ := m[key].([]any)
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func join(base, ref string) string {
	b, err := url.Parse(base)
	r, err2 := url.Parse(ref)
	if err != nil || err2 != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func (e *Env) Catalogue(maxAge time.Duration) ([]Item, []Source) {
	var items []Item
	records := e.records()
	seen := map[string]int{}
	var states []Source
	officialOffline := false
	now := time.Now().Unix()
	for _, source := range e.Sources {
		c, idx := e.readCache(source)
		var state Source
		if maxAge != Cached && (maxAge == 0 || c == nil || time.Duration(now-c.Fetched)*time.Second > maxAge) {
			state = e.syncSource(source)
			c, idx = e.readCache(source)
		} else {
			state = Source{Source: source, URL: toURL(source)}
			if c != nil {
				state.Fetched, state.Name, state.Count, state.Error = c.Fetched, idx.Name, len(idx.Items), c.Error
			} else {
				state.Error = "not fetched yet"
			}
		}
		states = append(states, state)
		if source == Official {
			officialOffline = state.Error != ""
		}
		if c == nil {
			continue
		}
		if e.pulled == nil {
			e.pulled = map[string][]Pull{}
		}
		e.pulled[source] = idx.Pulled
		branch := "main"
		if source == Prerelease {
			branch = "prerelease"
			e.pulled[source] = slices.Concat(idx.Pulled, e.pulled[Official])
		}
		early := idx.Base != "" && !e.hasBase(idx.Base)
		for _, raw := range idx.Items {
			id, kindName := str(raw, "id"), str(raw, "kind")
			kind, ok := KindOf(kindName)
			// An id or version the index could aim outside the item's own folder is not listed at all.
			if !ok || !validID(kind, id) || !semverRE.MatchString(str(raw, "version")) || !validCatalogueEpoch(raw, source) {
				continue
			}
			if r, installed := records[id]; installed && !sameOrigin(r, kindName, source) {
				continue
			}
			at, listed := seen[id]
			if listed && (source != Prerelease || str(items[at], "source") != Official || str(items[at], "kind") != kindName || !newerManifest(raw, items[at])) {
				continue
			}
			if kind.Plugin && (early || slices.Contains(baseModules, id) || str(raw, "provides") != "modules/"+id || !validProvides(str(raw, "provides"))) {
				continue
			}
			item := Item{}
			for k, v := range raw {
				item[k] = v
			}
			item["source"] = source
			item["sourceName"] = state.Name
			item["sourceOffline"] = state.Error != "" || (source == Prerelease && officialOffline)
			item["blocked"] = e.pulledFor(source, id, str(raw, "version"))
			item["packageUrl"] = join(c.URL, str(raw, "package"))
			if d := str(raw, "download"); strings.HasPrefix(d, "https://") {
				item["downloadUrl"] = d
			}
			// Only a local index may point at local files.
			if strings.HasPrefix(str(item, "packageUrl"), "file:") && !strings.HasPrefix(c.URL, "file:") {
				continue
			}
			item["previewUrl"] = ""
			if p := str(raw, "preview"); p != "" {
				item["previewUrl"] = join(c.URL, p)
			}
			item["page"] = idx.Home
			if strings.HasPrefix(idx.Home, "https://github.com/") && str(raw, "path") != "" {
				item["page"] = idx.Home + "/tree/" + branch + "/" + str(raw, "path")
			}
			if listed {
				items[at] = item
				continue
			}
			seen[id] = len(items)
			items = append(items, item)
		}
	}
	return items, states
}

// Record is what the hub installed, in installed.json.
type Record struct {
	Kind         string   `json:"kind"`
	Version      string   `json:"version"`
	VersionEpoch int      `json:"versionEpoch,omitempty"`
	SHA256       string   `json:"sha256"`
	Source       string   `json:"source"`
	Name         string   `json:"name"`
	Path         string   `json:"path"`
	Installed    string   `json:"installed"`
	Provides     string   `json:"provides,omitempty"`
	Requires     []string `json:"requires,omitempty"`
	Authors      []string `json:"authors,omitempty"`
	Page         string   `json:"page,omitempty"`
	Reach        *Reach   `json:"reach,omitempty"`
}

func (e *Env) records() map[string]Record {
	out, _ := e.loadRecords()
	return out
}

func (e *Env) loadRecords() (map[string]Record, error) {
	return loadRecordsFile(filepath.Join(e.State, "installed.json"))
}

func (e *Env) PayloadLinks() (map[string]string, error) {
	records, err := e.loadRecords()
	if err != nil {
		return nil, err
	}
	links := make(map[string]string)
	for id, record := range records {
		kind, _ := KindOf(record.Kind)
		if !kind.Plugin {
			continue
		}
		name := "modules/" + id
		location := filepath.Join(e.Shell, name)
		link, err := os.Readlink(location)
		if err != nil {
			if info, statErr := os.Lstat(location); statErr == nil && info.Mode()&os.ModeSymlink == 0 || errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		actual := link
		if !filepath.IsAbs(actual) {
			actual = filepath.Join(filepath.Dir(location), actual)
		}
		want := e.target(record.Kind, id)
		if filepath.Clean(actual) != filepath.Clean(want) {
			got, gotErr := filepath.EvalSymlinks(actual)
			expected, wantErr := filepath.EvalSymlinks(want)
			if gotErr != nil || wantErr != nil || got != expected {
				continue
			}
		}
		links[name] = link
	}
	return links, nil
}

func loadRecordsFile(filename string) (map[string]Record, error) {
	out := map[string]Record{}
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var file struct {
		Schema int                        `json:"schema"`
		Items  map[string]json.RawMessage `json:"items"`
	}
	if json.Unmarshal(b, &file) != nil || file.Schema != 1 || file.Items == nil {
		return out, fail(ExitIntegrity, "Hub installed.json is unreadable or has an unsupported schema; preserved without changes")
	}
	for id, raw := range file.Items {
		var r Record
		if json.Unmarshal(raw, &r) != nil || !semverRE.MatchString(r.Version) || !validEpoch(id, r.Kind, r.Version, r.VersionEpoch) || (r.VersionEpoch != 0 && !officialSource(r.Source)) {
			return nil, fail(ExitIntegrity, "Hub installed.json has an invalid record for %q; preserved without changes", id)
		}
		if k, ok := KindOf(r.Kind); !ok || !validID(k, id) || (k.Plugin && slices.Contains(baseModules, id)) || (r.Provides != "" && (!k.Plugin || r.Provides != "modules/"+id)) {
			return nil, fail(ExitIntegrity, "Hub installed.json has an invalid identity for %q; preserved without changes", id)
		}
		out[id] = r
	}
	return out, nil
}

func sameOrigin(r Record, kind, source string) bool {
	if r.Kind != kind {
		return false
	}
	if r.Source == "" || r.Source == source {
		return true
	}
	return (r.Source == Official || r.Source == Prerelease) && (source == Official || source == Prerelease)
}

func (e *Env) registryToken() (string, error) {
	b, err := os.ReadFile(filepath.Join(e.State, "installed.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	return packageDigest(b), nil
}

func (e *Env) checkExpectedRegistry() error {
	if e.ExpectedRegistry == "" {
		return nil
	}
	current, err := e.registryToken()
	if err != nil {
		return err
	}
	if current != e.ExpectedRegistry {
		return fail(ExitConflict, "Hub installed registry changed since the checkpoint; preserved without changes")
	}
	return nil
}

func (e *Env) markRegistry() error {
	token, err := e.registryToken()
	if err == nil {
		e.RegistryToken = token
	}
	return err
}

func (e *Env) saveRecords(records map[string]Record) error {
	data, err := json.MarshalIndent(map[string]any{"schema": 1, "items": records}, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(e.State, "installed.json"), append(data, '\n'))
}

// ReadLock also recovers any interrupted write before reading a consistent registry and catalogue.
func (e *Env) ReadLock() (func(), error) { return e.lock() }

func (e *Env) lock() (func(), error) {
	if err := os.MkdirAll(e.State, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(e.State, ".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	unlock := func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }
	if _, err := e.loadRecords(); err != nil {
		unlock()
		return nil, err
	}
	if err := e.recoverTransaction(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// linkTaken: something at a plugin's shell path that is not this hub's link to it.
func (e *Env) linkTaken(id, provides string) bool {
	if e.Shell == "" || provides == "" {
		return false
	}
	at := filepath.Join(e.Shell, provides)
	if dest, err := os.Readlink(at); err == nil {
		return dest != e.target("family", id)
	}
	return exists(at)
}

// Annotate adds each item's state here: installed version, update, compatible, conflict; items the hub
// installed that no source lists any more come last as orphans.
func (e *Env) Annotate(items []Item) []Item {
	records := e.records()
	current := e.Version
	known := map[string]bool{}
	for _, item := range items {
		id, kind := str(item, "id"), str(item, "kind")
		known[id] = true
		r, recorded := records[id]
		ok := recorded
		if ok && !e.present(r.Kind, id) {
			ok = false // deleted by hand
		}
		item["installed"] = ""
		item["installedBlocked"] = ""
		if ok {
			item["installed"] = r.Version
			item["installedBlocked"] = e.pulledFor(r.Source, id, r.Version)
		}
		left := r.Source == Prerelease && !slices.Contains(e.Sources, Prerelease) && str(item, "version") != r.Version
		item["update"] = ok && (newerRelease(str(item, "version"), versionEpoch(item), r.Version, r.VersionEpoch) || left)
		item["news"] = []any{}
		// Never trust status fields supplied by a source.
		delete(item, "reachReview")
		delete(item, "retainedDigest")
		if item["update"] == true {
			item["news"] = changesAfter(item, r)
		}
		if recorded && (!ok || item["update"] == true) {
			if review := reviewReach(item, r); review != nil {
				item["reachReview"] = review
			}
		}
		item["compatible"] = str(item, "minInir") == "" || !buildinfo.Newer(str(item, "minInir"), current)
		k, _ := KindOf(kind)
		item["conflict"] = (ok && !sameOrigin(r, kind, str(item, "source"))) || (!ok && e.present(kind, id)) || (k.Plugin && e.linkTaken(id, str(item, "provides")))
	}
	var ids []string
	for id := range records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := records[id]
		if known[id] || !e.present(r.Kind, id) {
			continue
		}
		name := r.Name
		if name == "" {
			name = id
		}
		provides := r.Provides
		if k, ok := KindOf(r.Kind); ok && k.Plugin && provides == "" {
			provides = "modules/" + id
		}
		items = append(items, Item{"id": id, "kind": r.Kind, "name": name, "summary": "", "description": "",
			"version": r.Version, "installed": r.Version, "update": false, "news": []any{}, "compatible": true, "conflict": false,
			"orphan": true, "blocked": "", "installedBlocked": e.pulledFor(r.Source, id, r.Version),
			"authors": r.Authors, "page": r.Page, "tags": []any{}, "permissions": []any{}, "families": []any{},
			"surfaces": []any{}, "previewUrl": "", "source": r.Source, "provides": provides})
	}
	return items
}

func find(id string, items []Item) (Item, error) {
	for _, item := range items {
		if str(item, "id") == id {
			return item, nil
		}
	}
	return nil, fail(ExitUnknown, `no item "%s" in the hub; try: inir hub search`, id)
}

// Updates counts what can be updated now.
func Updates(items []Item) int { return len(updatable(items)) }

func updatable(items []Item) (out []Item) {
	for _, item := range items {
		if item["update"] == true && item["compatible"] == true && item["conflict"] != true && str(item, "blocked") == "" {
			out = append(out, item)
		}
	}
	return out
}

// Release is a new version of something installed and what its author says it brings, newest first.
type Release struct {
	Name, Version string
	Notes         []string
}

// Releases is what an update would bring from the hub, families first. An item that asks for more than it did
// waits for the person's yes in Settings, so it is not one of them.
func (e *Env) Releases(maxAge time.Duration) []Release {
	items, _ := e.Catalogue(maxAge)
	ready := slices.DeleteFunc(updatable(e.Annotate(items)), func(item Item) bool { return item["reachReview"] != nil })
	slices.SortStableFunc(ready, func(a, b Item) int {
		rank := func(item Item) int {
			if str(item, "kind") == "family" {
				return 0
			}
			return 1
		}
		return rank(a) - rank(b)
	})
	var out []Release
	for _, item := range ready {
		r := Release{Name: str(item, "name"), Version: str(item, "version")}
		news, _ := item["news"].([]any)
		for _, n := range news {
			if m, ok := n.(map[string]any); ok {
				r.Notes = append(r.Notes, strs(m, "notes")...)
			}
		}
		out = append(out, r)
	}
	return out
}

func unpack(data []byte, dest string, kind Kind) error {
	_, maxUnpacked, maxFiles := kind.limits()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fail(ExitIntegrity, "package is not a .tar.gz")
	}
	tr := tar.NewReader(gz)
	var total int64
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fail(ExitIntegrity, "package is damaged: %v", err)
		}
		if n >= maxFiles {
			return fail(ExitIntegrity, "package holds too many files")
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := path.Clean(h.Name)
		if path.IsAbs(h.Name) || slices.Contains(strings.Split(h.Name, "/"), "..") ||
			(h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir) {
			return fail(ExitIntegrity, "package entry %q is not allowed", h.Name)
		}
		if name == "." {
			continue
		}
		at := filepath.Join(dest, filepath.FromSlash(name))
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(at, 0o755); err != nil {
				return err
			}
			continue
		}
		if total += h.Size; total > maxUnpacked {
			return fail(ExitIntegrity, "package unpacks too large")
		}
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(at, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, h.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

func (e *Env) packageCache(item Item) string {
	return filepath.Join(e.Cache, "packages", str(item, "id")+"-"+str(item, "version")+".tar.gz")
}

func packageDigest(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (e *Env) cachedPackage(item Item, kind Kind) ([]byte, error) {
	p := e.packageCache(item)
	limit, _, _ := kind.limits()
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return nil, fail(ExitIntegrity, "%s: prepared package is missing or invalid", str(item, "id"))
	}
	b, err := os.ReadFile(p)
	if err != nil || packageDigest(b) != str(item, "sha256") {
		return nil, fail(ExitIntegrity, "%s: prepared package checksum changed", str(item, "id"))
	}
	return b, nil
}

func (e *Env) download(item Item, kind Kind) ([]byte, error) {
	want := str(item, "sha256")
	if b, err := e.cachedPackage(item, kind); err == nil {
		return b, nil
	}
	limit, _, _ := kind.limits()
	// The counted copy first (the packages release); the one beside the index if it isn't there yet.
	primary, fallback := str(item, "downloadUrl"), str(item, "packageUrl")
	for _, source := range []string{primary, fallback} {
		if source == "" {
			continue
		}
		data, err := e.fetch(source, limit)
		if err == nil && packageDigest(data) == want {
			if err := writeAtomic(e.packageCache(item), data); err != nil {
				return nil, err
			}
			return data, nil
		}
		if source == fallback || fallback == "" {
			if err != nil {
				return nil, err
			}
			break
		}
	}
	return nil, fail(ExitIntegrity, "%s: package does not match the checksum the hub lists; nothing was installed", str(item, "id"))
}

func verifyNative(staging string, item Item, kind Kind) error {
	id := str(item, "id")
	// Refuse a file iNiR could not read.
	native := filepath.Join(staging, kind.Native)
	b, err := os.ReadFile(native)
	var v map[string]any
	if err != nil || json.Unmarshal(b, &v) != nil || v == nil {
		return fail(ExitIntegrity, "%s: package has no readable %s", id, kind.Native)
	}
	if kind.Name != "theme" && kind.Name != "iris-theme" && str(v, "version") != str(item, "version") {
		return fail(ExitIntegrity, "%s: package version differs from the catalogue", id)
	}
	if (kind.Plugin || kind.Name == "webapp" || kind.Name == "iris-theme") && str(v, "id") != id {
		return fail(ExitIntegrity, "%s: package id differs from the catalogue", id)
	}
	if versionEpoch(v) != versionEpoch(item) {
		return fail(ExitIntegrity, "%s: package version epoch differs from the catalogue", id)
	}
	if kind.Plugin {
		if provides := str(v, "provides"); str(v, "kind") != kind.Name || (provides != "" && provides != "modules/"+id) {
			return fail(ExitIntegrity, "%s: package plugin identity differs from the catalogue", id)
		}
	}
	return nil
}

func (e *Env) stage(item Item, kind Kind, data []byte, records map[string]Record, after Record) (transaction, error) {
	id := str(item, "id")
	target := e.target(kind.Name, id)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return transaction{}, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(target), ".hub-"+id+"-")
	if err != nil {
		return transaction{}, err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(tmp)
		}
	}()
	staging := filepath.Join(tmp, "item")
	if err := os.Mkdir(staging, 0o755); err != nil {
		return transaction{}, err
	}
	if err := unpack(data, staging, kind); err != nil {
		return transaction{}, err
	}
	if err := verifyNative(staging, item, kind); err != nil {
		return transaction{}, err
	}
	if kind.Plugin {
		if e.linkTaken(id, str(item, "provides")) {
			return transaction{}, fail(ExitConflict, "%s has a local link or directory; iNiR leaves it alone", id)
		}
		if err := e.canLink(id, str(item, "provides")); err != nil {
			return transaction{}, err
		}
	}
	after.Path = target
	t, err := e.describeTransaction(id, kind, tmp, records, &after)
	if err != nil {
		return transaction{}, err
	}
	keep = true
	return t, nil
}

// canLink: the shell has the folder a plugin goes in and nothing of someone else's sits at its path.
func (e *Env) canLink(id, provides string) error {
	if e.Shell == "" {
		return fail(ExitError, "no iNiR shell installed to link %s into; install iNiR first: ./setup install", id)
	}
	at := filepath.Join(e.Shell, provides)
	if !isDir(filepath.Dir(at)) {
		return fail(ExitError, "%s goes in %s, which this shell does not have", id, path.Dir(provides))
	}
	if _, err := os.Readlink(at); err != nil && exists(at) {
		return fail(ExitConflict, "%s already exists and was not installed from the hub; rename or remove it first", at)
	}
	return nil
}

// link puts a plugin at its shell path (a family at modules/<id>), so the shell imports it as if it were in the tree.
func (e *Env) link(id, provides, want string) error {
	if err := e.linkManaged(id, provides, want); err != nil {
		return err
	}
	e.refreshShellFiles()
	return nil
}

func (e *Env) linkManaged(id, provides, want string) error {
	if err := e.canLink(id, provides); err != nil {
		return err
	}
	at := filepath.Join(e.Shell, provides)
	if dest, err := os.Readlink(at); err == nil && dest == want {
		return nil
	}
	tmp := at + ".hub-link"
	os.Remove(tmp)
	if err := os.Symlink(want, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, at); err != nil {
		return err
	}
	return nil
}

// applyColours runs the colour targets a plugin brings (colors/targets/<id>.json) once, through the shell's link, so
// it wears the theme from the moment it lands rather than from the next wallpaper change.
func (e *Env) applyColours(id, provides string) {
	if e.Shell == "" || provides == "" {
		return
	}
	manifests, _ := filepath.Glob(filepath.Join(e.Shell, provides, "colors", "targets", "*.json"))
	if len(manifests) == 0 {
		return
	}
	var args []string
	for _, m := range manifests {
		args = append(args, strings.TrimSuffix(filepath.Base(m), ".json"))
	}
	var out bytes.Buffer
	if err := theme.Apply(e.Shell, args, &out, &out); err != nil {
		fmt.Fprintf(os.Stderr, "inir hub: couldn't apply %s's colours: %v %s\n", id, err, strings.TrimSpace(out.String()))
	}
}

// refreshShellFiles runs writeShellFiles as a best effort: a folder left without its qmldir costs stock Quickshell
// that folder's types, while failing the link would leave it unrecorded (and an update without its family).
func (e *Env) refreshShellFiles() {
	if err := e.writeShellFiles(); err != nil {
		fmt.Fprintln(os.Stderr, "inir hub: couldn't write the shell's plugin files:", err)
	}
}

// ScanIndex was a shell-root file importing every linked plugin folder so stock Quickshell scanned them; its scan
// grows with folders x imports (12 s at 205 folders). Plugins carry their own qmldir now and the index goes.
const ScanIndex = "HubScan.qml"

var qsImportPath = regexp.MustCompile(`^[A-Za-z0-9_/]+$`)

// PluginList names the plugins at modules/<id>, one per line, so the shell reads their plugin.json at once on start
// instead of waiting for its folder model (services/Plugins.qml). Not QML: Quickshell's scan never reads it.
const PluginList = "plugins.list"

// writeShellFiles gives every linked folder that holds types and has no qmldir the one Quickshell would synthesize,
// so stock Quickshell finds them without scanning (hub plugins ship theirs; this covers older and local ones),
// rewrites PluginList and removes the old scan index. qs-rs reads folders itself either way.
func (e *Env) writeShellFiles() error {
	if e.Shell == "" {
		return nil
	}
	var first error
	var walk func(dir, rel string, linked bool, depth int)
	walk = func(dir, rel string, linked bool, depth int) {
		entries, err := os.ReadDir(dir)
		if err != nil || depth > 16 {
			return
		}
		var qmls []string
		hasQmldir := false
		for _, d := range entries {
			name, sub := d.Name(), filepath.Join(dir, d.Name())
			switch {
			case d.Type()&os.ModeSymlink != 0:
				// links inside linked plugins too (a component in a family)
				if real, err := filepath.EvalSymlinks(sub); err == nil && isDir(real) {
					walk(real, path.Join(rel, name), true, depth+1)
				} else if err == nil && name[0] >= 'A' && name[0] <= 'Z' && strings.HasSuffix(name, ".qml") {
					qmls = append(qmls, sub)
				}
			case d.IsDir():
				if !strings.HasPrefix(name, ".") {
					walk(sub, path.Join(rel, name), linked, depth+1)
				}
			case name == "qmldir":
				hasQmldir = true
			case name[0] >= 'A' && name[0] <= 'Z' && strings.HasSuffix(name, ".qml"):
				qmls = append(qmls, sub)
			}
		}
		if linked && !hasQmldir && len(qmls) > 0 {
			if err := writeAtomic(filepath.Join(dir, "qmldir"), []byte(synthQmldir(rel, qmls))); err != nil && first == nil {
				first = err
			}
		}
	}
	walk(filepath.Join(e.Shell, "modules"), "modules", false, 0)
	var ids strings.Builder
	tops, _ := os.ReadDir(filepath.Join(e.Shell, "modules"))
	for _, d := range tops {
		// Startup reads manifests by path. A component ID need not be a QML import name.
		if (qsImportPath.MatchString(d.Name()) || idRE.MatchString(d.Name())) && exists(filepath.Join(e.Shell, "modules", d.Name(), "plugin.json")) {
			ids.WriteString(d.Name() + "\n")
		}
	}
	if err := writeAtomic(filepath.Join(e.Shell, PluginList), []byte(ids.String())); err != nil && first == nil {
		first = err
	}
	if b, err := os.ReadFile(filepath.Join(e.Shell, ScanIndex)); err == nil && strings.HasPrefix(string(b), "// Written by inir hub") {
		os.Remove(filepath.Join(e.Shell, ScanIndex))
	}
	return first
}

// builtIn: a plugin the shell carries in its own tree (the families, until they move to the hub).
func (e *Env) builtIn(id string) bool {
	if e.Shell == "" || !pluginIDRE.MatchString(id) {
		return false
	}
	var v struct{ ID, Kind string }
	b, err := os.ReadFile(filepath.Join(e.Shell, "modules", id, "plugin.json"))
	if err != nil || json.Unmarshal(b, &v) != nil || v.ID != id {
		return false
	}
	k, ok := KindOf(v.Kind)
	return ok && k.Plugin
}

// Result is what one install, update or remove did.
type Result struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Version string `json:"version,omitempty"`
	Changed bool   `json:"changed,omitempty"`
	From    string `json:"from,omitempty"`
	Path    string `json:"path,omitempty"`
	Removed bool   `json:"removed,omitempty"`
}

// Install installs or updates each id from a fresh index (a stale one names an older package whose
// sha256 no longer matches what the source serves; the cached copy stays if the fetch fails).
func (e *Env) Install(ids []string) ([]Result, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return nil, err
	}
	items, _ := e.Catalogue(0)
	results, err := e.install(ids, e.Annotate(items))
	if err == nil {
		err = e.markRegistry()
	}
	return results, err
}

func (e *Env) install(ids []string, items []Item) ([]Result, error) {
	records := e.records()
	plan, err := e.installPlan(ids, items, records, false)
	if err != nil {
		return nil, err
	}
	return e.installItems(plan, records, false)
}

func (e *Env) installItems(plan []Item, records map[string]Record, prepared bool) ([]Result, error) {
	var results []Result
	var staged []transaction
	pluginNoop := false
	defer func() {
		e.cleanupStaged(staged)
	}()
	// Validate and unpack every candidate before touching any installed package.
	for _, item := range plan {
		id := str(item, "id")
		kind, _ := KindOf(str(item, "kind"))
		from := str(item, "installed")
		target := e.target(kind.Name, id)
		if from != "" && item["update"] != true {
			if kind.Plugin && e.Shell != "" && !exists(filepath.Join(e.Shell, str(item, "provides"))) {
				if err := e.canLink(id, str(item, "provides")); err != nil {
					return nil, err
				}
				tmp, err := os.MkdirTemp(filepath.Dir(target), ".hub-"+id+"-")
				if err != nil {
					return nil, err
				}
				before := recordAt(records, id)
				staged = append(staged, transaction{ID: id, Kind: kind.Name, Target: target, Temp: tmp, Link: filepath.Join(e.Shell, "modules", id),
					HadTarget: true, RelinkOnly: true, Before: before, After: before})
				results = append(results, Result{ID: id, Kind: kind.Name, Version: from, Changed: true, From: from, Path: target})
			} else {
				pluginNoop = pluginNoop || kind.Plugin
				results = append(results, Result{ID: id, Kind: kind.Name, Version: from})
			}
			continue
		}
		var data []byte
		var err error
		if prepared {
			data, err = e.cachedPackage(item, kind)
		} else {
			data, err = e.download(item, kind)
		}
		if err != nil {
			return nil, err
		}
		after := Record{Kind: kind.Name, Version: str(item, "version"), VersionEpoch: versionEpoch(item), SHA256: str(item, "sha256"),
			Source: str(item, "source"), Name: str(item, "name"), Installed: time.Now().Format(time.RFC3339Nano),
			Provides: str(item, "provides"), Requires: strs(item, "requires"), Authors: strs(item, "authors"), Page: str(item, "page"), Reach: declaredReach(item)}
		t, err := e.stage(item, kind, data, records, after)
		if err != nil {
			return nil, err
		}
		// A base update has its own complete checkpoint. Only same-base item updates
		// retain a separate previous generation, which may safely be restored on that base.
		t.Retain = !prepared
		t.Base = e.Version
		if t.Retain && t.HadTarget {
			if _, err = treeDigest(t.Target); err != nil {
				_ = os.RemoveAll(t.Temp)
				return nil, err
			}
		}
		staged = append(staged, t)
		results = append(results, Result{ID: id, Kind: kind.Name, Version: after.Version, Changed: true, From: from, Path: target})
	}
	if err := e.applyBatch(staged, records, e.saveRecords); err != nil {
		return nil, err
	}
	for _, t := range staged {
		if t.Link != "" && !t.RelinkOnly {
			e.applyColours(t.ID, t.After.Provides)
		}
	}
	if pluginNoop && len(staged) == 0 {
		e.refreshShellFiles()
	}
	return results, nil
}

// Fetch puts each id and what it needs in the cache, checked against the iNiR version they are for: setup fetches
// the families before it syncs a new base, so nothing is switched until everything is in hand.
func (e *Env) Fetch(ids []string, version string) ([]Result, error) {
	results, _, err := e.FetchPrepared(ids, version)
	return results, err
}

// FetchPrepared returns the exact reviewed plan's identity for the installer to carry across a base sync.
func (e *Env) FetchPrepared(ids []string, version string) ([]Result, string, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return nil, "", err
	}
	if version != "" {
		e.Version = version
		e.CandidateBase = true
	}
	raw, _ := e.Catalogue(0)
	items := e.Annotate(raw)
	plan, err := e.installPlan(ids, items, e.records(), true)
	if err != nil {
		return nil, "", err
	}
	// All at once into the cache; the loop below reads each from there and is the one that reports.
	var wg sync.WaitGroup
	for _, item := range plan {
		if kind, _ := KindOf(str(item, "kind")); item["retainedDigest"] == nil {
			wg.Go(func() { _, _ = e.download(item, kind) })
		}
	}
	wg.Wait()
	var results []Result
	for _, item := range plan {
		id := str(item, "id")
		kind, _ := KindOf(str(item, "kind"))
		if item["retainedDigest"] != nil {
			results = append(results, Result{ID: id, Kind: kind.Name, Version: str(item, "version")})
			continue
		}
		data, err := e.download(item, kind)
		if err != nil {
			return results, "", err
		}
		// Unpack and verify now, while the old runtime is still untouched.
		if err = e.verifyFetched(item, kind, data); err != nil {
			return results, "", err
		}
		results = append(results, Result{ID: id, Kind: kind.Name, Version: str(item, "version")})
	}
	if err := e.markRegistry(); err != nil {
		return nil, "", err
	}
	return results, preparedToken(e.Version, plan, e.records()), nil
}

// LinkLocal links plugin folders of your own into the shell, to work on one: what you save shows on the next
// reload. Nothing is recorded, so update and remove leave them alone, and a hub install of the same id refuses until
// the link is gone.
func (e *Env) LinkLocal(dirs []string) ([]Result, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	var results []Result
	for _, dir := range dirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return results, err
		}
		var native struct{ ID, Kind, Version, Provides string }
		b, err := os.ReadFile(filepath.Join(abs, "plugin.json"))
		if err != nil || json.Unmarshal(b, &native) != nil {
			return results, fail(ExitError, "%s has no readable plugin.json", dir)
		}
		if k, ok := KindOf(native.Kind); !ok || !k.Plugin || !pluginIDRE.MatchString(native.ID) {
			return results, fail(ExitError, "%s: plugin.json needs an id and a plugin kind (family, component, design)", dir)
		}
		if native.Provides == "" {
			native.Provides = "modules/" + native.ID
		}
		if native.Provides != "modules/"+native.ID || slices.Contains(baseModules, native.ID) || !validProvides(native.Provides) {
			return results, fail(ExitError, "%s: \"provides\" is where it lives in the shell, e.g. \"modules/%s\"", dir, native.ID)
		}
		if err := e.link(native.ID, native.Provides, abs); err != nil {
			return results, err
		}
		results = append(results, Result{ID: native.ID, Kind: native.Kind, Version: native.Version, Changed: true, Path: abs})
	}
	return results, nil
}

// Update updates the given ids, or everything that has a compatible update.
func (e *Env) Update(ids []string) ([]Result, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return nil, err
	}
	raw, _ := e.Catalogue(0)
	items := e.Annotate(raw)
	var held []string
	if len(ids) == 0 {
		for _, item := range items {
			if item["update"] == true && item["compatible"] == true && item["conflict"] != true && str(item, "blocked") == "" {
				if item["reachReview"] != nil || item["sourceOffline"] == true {
					held = append(held, str(item, "id"))
					continue
				}
				ids = append(ids, str(item, "id"))
			}
		}
	}
	results, err := e.install(ids, items)
	if err != nil {
		return results, err
	}
	if err = e.markRegistry(); err != nil {
		return results, err
	}
	if len(held) > 0 {
		slices.Sort(held)
		return results, fail(ExitConsent, "%d item(s) updated; held for permission review or unavailable source: %s. See inir hub info ID.", len(results), strings.Join(held, ", "))
	}
	return results, nil
}

// Remove removes what the hub installed; your own items are never touched.
func (e *Env) Remove(ids []string) ([]Result, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	records := e.records()
	var results []Result
	for _, id := range ids {
		r, ok := records[id]
		if !ok {
			return results, fail(ExitUnknown, "%s was not installed from the hub; iNiR leaves your own items alone", id)
		}
		for other, o := range records {
			if other != id && slices.Contains(o.Requires, id) {
				return results, fail(ExitError, "%s needs %s: remove %s first", other, id, other)
			}
		}
		if err := e.removeItem(id, r, records); err != nil {
			return results, err
		}
		results = append(results, Result{ID: id, Kind: r.Kind, Removed: true})
	}
	return results, nil
}

package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	widgetNameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	widgetCreateRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	widgetNonceRE   = regexp.MustCompile(`^[0-9]{1,20}$`)
	widgetSessionRE = regexp.MustCompile(`^p([1-9][0-9]*)-([0-9]+)-[0-9]{1,20}$`)
	widgetUndoRE    = regexp.MustCompile(`^\.local-undo-[A-Za-z0-9]+$`)
)

type widgetEntry struct {
	ID       string          `json:"id"`
	Dir      string          `json:"dir"`
	Load     string          `json:"load"`
	Manifest json.RawMessage `json:"manifest"`
	Revision string          `json:"revision"`
	Managed  bool            `json:"managed"`
}

type widgetScan struct {
	Entries []widgetEntry `json:"entries"`
	Issues  []string      `json:"issues"`
}

func (e *Env) widgetsDir() string {
	return filepath.Join(e.ConfigHome, "inir", "widgets")
}

func widgetProcStart(pid string) (string, error) {
	path := filepath.Join("/proc", pid)
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", errors.New("widget loader belongs to another user")
	}
	data, err := os.ReadFile(filepath.Join(path, "stat"))
	if err != nil {
		return "", err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return "", errors.New("invalid process identity")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 {
		return "", errors.New("invalid process start time")
	}
	return fields[19], nil
}

func widgetSession(pid, nonce string) (string, error) {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 || strconv.Itoa(n) != pid || !widgetNonceRE.MatchString(nonce) {
		return "", fail(ExitUsage, "invalid widget loader identity")
	}
	start, err := widgetProcStart(pid)
	if err != nil {
		return "", err
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		runtime = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	if !filepath.IsAbs(runtime) {
		return "", errors.New("widget loading requires an absolute runtime directory")
	}
	root, err := os.Stat(runtime)
	if err != nil {
		return "", err
	}
	if !root.IsDir() || root.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", errors.New("invalid widget runtime directory")
	}
	base := filepath.Join(runtime, "inir", "widget-sessions")
	if err = os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	if st, err := os.Lstat(base); err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return "", errors.New("widget session directory must be private")
	}
	session := filepath.Join(base, "p"+pid+"-"+start+"-"+nonce)
	if err = os.Mkdir(session, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if st, err := os.Lstat(session); err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return "", errors.New("invalid widget loader directory")
	}
	// Never prune another live engine's URLs, including a standalone Settings
	// process or a previous hot-reload generation of this process.
	dirs, err := os.ReadDir(base)
	if err != nil {
		return "", err
	}
	for _, d := range dirs {
		match := widgetSessionRE.FindStringSubmatch(d.Name())
		if !d.IsDir() || match == nil {
			continue
		}
		now, err := widgetProcStart(match[1])
		if errors.Is(err, os.ErrNotExist) || err == nil && now != match[2] {
			_ = os.RemoveAll(filepath.Join(base, d.Name()))
		}
	}
	return session, nil
}

// Read only a bounded regular manifest; a malformed local extension must not
// block discovery (and all Hub mutations) on a pipe or device.
func readWidgetManifest(path string) ([]byte, error) {
	const limit = 1 << 20
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, fail(ExitIntegrity, "manifest is not a regular file within 1 MiB")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && len(b) > limit {
		return nil, fail(ExitIntegrity, "manifest exceeds 1 MiB")
	}
	return b, err
}

func widgetRevision(info os.FileInfo, manifest []byte, record Record) string {
	st := info.Sys().(*syscall.Stat_t)
	return packageDigest([]byte(fmt.Sprintf("%d:%d:%d:%d:%s:%s", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec, record.SHA256, manifest)))
}

func validWidgetLoad(session string, item widgetEntry) bool {
	if filepath.Dir(filepath.Dir(item.Load)) != session || !strings.HasPrefix(filepath.Base(filepath.Dir(item.Load)), "g-") || filepath.Base(item.Load) != item.ID {
		return false
	}
	target, err := os.Readlink(item.Load)
	return err == nil && target == item.Dir
}

// Scan installed widgets under the same lock that publishes Hub packages.
// A successful scan changes only new/replaced widget URLs; explicit reload
// also invalidates locally edited code. No transient empty catalogue on errors.
func (e *Env) ScanWidgets(pid, nonce string, force bool) (widgetScan, error) {
	result := widgetScan{Entries: []widgetEntry{}, Issues: []string{}}
	unlock, err := e.lock()
	if err != nil {
		return result, err
	}
	defer unlock()
	session, err := widgetSession(pid, nonce)
	if err != nil {
		return result, err
	}
	previous := map[string]widgetEntry{}
	if b, err := os.ReadFile(filepath.Join(session, "state.json")); err == nil {
		var old widgetScan
		if json.Unmarshal(b, &old) == nil {
			for _, item := range old.Entries {
				previous[item.ID] = item
			}
		}
	}
	records, err := e.loadRecords()
	if err != nil {
		return result, err
	}
	dirs, err := os.ReadDir(e.widgetsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	var generation string
	published := false
	defer func() {
		if generation != "" && !published {
			os.RemoveAll(generation)
		}
	}()
	for _, entry := range dirs {
		id := entry.Name()
		if strings.HasPrefix(id, ".") {
			continue
		}
		dir := filepath.Join(e.widgetsDir(), id)
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return result, err
		}
		if !info.IsDir() {
			continue
		}
		b, err := readWidgetManifest(filepath.Join(dir, "widget.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if Code(err) != ExitIntegrity {
				return result, err
			}
			result.Issues = append(result.Issues, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		var manifest map[string]json.RawMessage
		if !widgetNameRE.MatchString(id) || id == "constructor" || id == "prototype" || json.Unmarshal(b, &manifest) != nil || manifest == nil {
			result.Issues = append(result.Issues, fmt.Sprintf("%s: invalid widget id or manifest", id))
			continue
		}
		record := records[id]
		item := widgetEntry{ID: id, Dir: dir, Manifest: b, Revision: widgetRevision(info, b, record), Managed: record.Kind == "widget"}
		if old, ok := previous[id]; !force && ok && old.Revision == item.Revision && old.Dir == dir && validWidgetLoad(session, old) {
			item.Load = old.Load
		} else {
			if generation == "" {
				generation, err = os.MkdirTemp(session, "g-")
				if err != nil {
					return result, err
				}
			}
			item.Load = filepath.Join(generation, id)
			if err = os.Symlink(dir, item.Load); err != nil {
				return result, err
			}
		}
		result.Entries = append(result.Entries, item)
	}
	data, err := json.Marshal(result)
	if err == nil {
		err = writeAtomic(filepath.Join(session, "state.json"), data)
	}
	if err != nil {
		return result, err
	}
	published = true
	return result, nil
}

type widgetMutation struct {
	Managed bool   `json:"managed"`
	Undo    string `json:"undo,omitempty"`
}

func (e *Env) localWidgetRoot() (*os.File, error) {
	if err := os.MkdirAll(e.widgetsDir(), 0755); err != nil {
		return nil, err
	}
	return os.Open(e.widgetsDir())
}

func renameWidget(parent *os.File, from, to string) error {
	return unix.Renameat2(int(parent.Fd()), from, int(parent.Fd()), to, unix.RENAME_NOREPLACE)
}

func widgetFileName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "\\\x00\r\n")
}

func (e *Env) publishLocalWidget(id string, fill func(string) error) error {
	if !widgetCreateRE.MatchString(id) || id == "constructor" || id == "prototype" {
		return fail(ExitUsage, "widget id: lowercase letters, digits and dashes, starting with a letter")
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	records, err := e.loadRecords()
	if err != nil {
		return err
	}
	if records[id].Kind == "widget" {
		return fail(ExitConflict, "%s is managed by the Hub", id)
	}
	parent, err := e.localWidgetRoot()
	if err != nil {
		return err
	}
	defer parent.Close()
	if exists(filepath.Join(e.widgetsDir(), id)) {
		return fail(ExitConflict, "%s already exists; preserved", id)
	}
	stage, err := os.MkdirTemp(e.widgetsDir(), ".local-create-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = fill(stage); err != nil {
		return err
	}
	if err = os.Chmod(stage, 0755); err != nil {
		return err
	}
	return renameWidget(parent, filepath.Base(stage), id)
}

func (e *Env) CreateWidget(id, manifest, source string, templates []string) error {
	var m struct {
		Main string `json:"main"`
	}
	if json.Unmarshal([]byte(manifest), &m) != nil || !widgetFileName(m.Main) || !strings.HasSuffix(m.Main, ".qml") {
		return fail(ExitUsage, "invalid widget scaffold manifest")
	}
	return e.publishLocalWidget(id, func(stage string) error {
		for _, template := range templates {
			name := filepath.Base(template)
			if !widgetFileName(name) || name == m.Main || name == "widget.json" || !strings.HasSuffix(name, ".qml") {
				return fail(ExitUsage, "invalid face template")
			}
			data, err := os.ReadFile(template)
			if err != nil {
				return err
			}
			f, err := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
			if err != nil {
				return err
			}
			_, err = f.Write(data)
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
		if err := os.WriteFile(filepath.Join(stage, "widget.json"), []byte(manifest+"\n"), 0644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(stage, m.Main), []byte(source), 0644)
	})
}

func (e *Env) InstallExampleWidget(source string) error {
	return e.publishLocalWidget("example-widget", func(stage string) error {
		target := filepath.Join(stage, "example")
		if err := copyPackage(source, target); err != nil {
			return err
		}
		if !exists(filepath.Join(target, "widget.json")) {
			return fail(ExitIntegrity, "example widget manifest missing")
		}
		files, err := os.ReadDir(target)
		if err != nil {
			return err
		}
		for _, f := range files {
			if err = os.Rename(filepath.Join(target, f.Name()), filepath.Join(stage, f.Name())); err != nil {
				return err
			}
		}
		return os.Remove(target)
	})
}

func (e *Env) RemoveWidget(id string) (widgetMutation, error) {
	if !widgetNameRE.MatchString(id) {
		return widgetMutation{}, fail(ExitUsage, "invalid widget id")
	}
	unlock, err := e.lock()
	if err != nil {
		return widgetMutation{}, err
	}
	defer unlock()
	records, err := e.loadRecords()
	if err != nil {
		return widgetMutation{}, err
	}
	if r, ok := records[id]; ok && r.Kind == "widget" {
		for other, o := range records {
			if other != id && slices.Contains(o.Requires, id) {
				return widgetMutation{}, fail(ExitConflict, "%s needs %s: remove %s first", other, id, other)
			}
		}
		return widgetMutation{Managed: true}, e.removeItem(id, r, records)
	}
	parent, err := e.localWidgetRoot()
	if err != nil {
		return widgetMutation{}, err
	}
	defer parent.Close()
	target := filepath.Join(e.widgetsDir(), id)
	if !isDir(target) || !exists(filepath.Join(target, "widget.json")) {
		return widgetMutation{}, fail(ExitUnknown, "%s is not a widget", id)
	}
	held, err := os.MkdirTemp(e.widgetsDir(), ".local-undo-")
	if err != nil {
		return widgetMutation{}, err
	}
	token := filepath.Base(held)
	if err = os.WriteFile(filepath.Join(held, "id"), []byte(id), 0600); err != nil {
		os.RemoveAll(held)
		return widgetMutation{}, err
	}
	if err = renameWidget(parent, id, filepath.Join(token, "widget")); err != nil {
		os.RemoveAll(held)
		return widgetMutation{}, err
	}
	return widgetMutation{Undo: token}, nil
}

func (e *Env) FinishWidgetRemoval(id, token string, restore bool) error {
	if !widgetNameRE.MatchString(id) || !widgetUndoRE.MatchString(token) {
		return fail(ExitUsage, "invalid widget undo token")
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	parent, err := e.localWidgetRoot()
	if err != nil {
		return err
	}
	defer parent.Close()
	held := filepath.Join(e.widgetsDir(), token)
	st, err := os.Lstat(held)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return fail(ExitIntegrity, "invalid widget undo directory")
	}
	b, err := os.ReadFile(filepath.Join(held, "id"))
	if err != nil || string(b) != id {
		return fail(ExitIntegrity, "widget undo identity changed")
	}
	if restore {
		records, err := e.loadRecords()
		if err != nil {
			return err
		}
		if records[id].Kind == "widget" {
			return fail(ExitConflict, "%s is now managed by the Hub; undo copy retained", id)
		}
		if err = renameWidget(parent, filepath.Join(token, "widget"), id); err != nil {
			return err
		}
	}
	return os.RemoveAll(held)
}

func WidgetCommand(e *Env, args []string, out, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "widgets-v1")
		return 0
	}
	var result any = widgetMutation{}
	var err error
	switch {
	case len(args) == 4 && args[0] == "scan" && (args[3] == "refresh" || args[3] == "reload"):
		result, err = e.ScanWidgets(args[1], args[2], args[3] == "reload")
	case len(args) >= 4 && args[0] == "create":
		err = e.CreateWidget(args[1], args[2], args[3], args[4:])
	case len(args) == 2 && args[0] == "example":
		err = e.InstallExampleWidget(args[1])
	case len(args) == 2 && args[0] == "remove":
		result, err = e.RemoveWidget(args[1])
	case len(args) == 3 && (args[0] == "restore" || args[0] == "discard"):
		err = e.FinishWidgetRemoval(args[1], args[2], args[0] == "restore")
	default:
		err = fail(ExitUsage, "widgets: scan PID SESSION refresh|reload; create ID MANIFEST QML [FACES...]; example SOURCE; remove ID; restore|discard ID TOKEN")
	}
	if err == nil {
		err = json.NewEncoder(out).Encode(result)
	}
	if err != nil {
		fmt.Fprintln(stderr, "widgets:", err)
		return Code(err)
	}
	return 0
}

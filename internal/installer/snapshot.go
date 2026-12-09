package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/hub"
	"github.com/snowarch/inir-cli/internal/prebuilt"
	"golang.org/x/sys/unix"
)

type snapshotMetadata struct {
	Schema        int    `json:"schema"`
	ID            string `json:"id"`
	Created       string `json:"created_at"`
	Before        string `json:"commit_before"`
	After         string `json:"commit_after"`
	Version       string `json:"version_before"`
	Reason        string `json:"reason"`
	Description   string `json:"description"`
	NativeRestore bool   `json:"native_restore,omitempty"`
}

func validateSnapshotVersion(meta snapshotMetadata, data []byte) error {
	var record map[string]any
	if json.Unmarshal(data, &record) != nil || record == nil {
		return errors.New("invalid saved installation version")
	}
	if meta.NativeRestore {
		version, _ := record["version"].(string)
		commit, _ := record["commit"].(string)
		if version != meta.Version || (meta.Before != "unknown" &&
			(commit == "" || (!strings.HasPrefix(commit, meta.Before) && !strings.HasPrefix(meta.Before, commit)))) {
			return errors.New("saved version identity does not match the snapshot")
		}
	}
	return nil
}

type snapshotOptions struct {
	Dir, Profile, Pins, ConfigHome, StateHome, DataHome string
	CLI, Expect                                         string
	Keep                                                int
	Metadata                                            snapshotMetadata
}

var snapshotName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
var snapshotCommit = regexp.MustCompile(`^(?:[a-fA-F0-9]{7,64}|unknown)$`)
var generatedSnapshot = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-(?:[0-9]{9}-)?(?:[a-fA-F0-9]{7,64}|unknown)$`)

type savedSnapshot struct {
	name  string
	info  os.FileInfo
	owned bool
}

func snapshots(root *os.Root) ([]savedSnapshot, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return nil, err
	}
	var result []savedSnapshot
	for _, entry := range entries {
		name := entry.Name()
		if !snapshotName.MatchString(name) || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		path := filepath.Join(name, "snapshot.json")
		f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > 1024*1024 {
			f.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 1024*1024+1))
		f.Close()
		var meta snapshotMetadata
		if err != nil || len(data) > 1024*1024 || json.Unmarshal(data, &meta) != nil ||
			meta.Version == "" || meta.Schema < 0 || meta.Schema > 2 ||
			(meta.ID != "" && meta.ID != name) {
			continue
		}
		result = append(result, savedSnapshot{name, info, generatedSnapshot.MatchString(name) && meta.ID == name})
	}
	slices.SortFunc(result, func(a, b savedSnapshot) int {
		if n := b.info.ModTime().Compare(a.info.ModTime()); n != 0 {
			return n
		}
		return strings.Compare(b.name, a.name)
	})
	return result, nil
}

func snapshotLease(ctx context.Context, root *os.Root) (*os.File, error) {
	f, err := root.OpenFile(".snapshot.lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("invalid snapshot lock")
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func pruneSnapshots(root *os.Root, keep int, published string) error {
	items, err := snapshots(root)
	if err != nil {
		return err
	}
	count := 0
	for _, item := range items {
		// The installer owns only generated snapshots with matching metadata.
		// A manually placed directory, symlink, or incomplete backup is never
		// a retention candidate, even if its name resembles a snapshot.
		if !item.owned {
			continue
		}
		count++
		if count <= keep || item.name == published {
			continue
		}
		info, err := root.Lstat(item.name)
		if err != nil || !info.IsDir() || !os.SameFile(info, item.info) {
			return fmt.Errorf("snapshot changed during retention: %s", item.name)
		}
		if err := root.RemoveAll(item.name); err != nil {
			return err
		}
	}
	return nil
}

// Copy regular data through an opened descriptor, not through the shell.
// In particular, the executable is a snapshot of the prior bytes, not a
// link to the mutable current CLI. Ignore absent optional files only.
func copySnapshotFile(src, dst string, optional bool, mode os.FileMode) error {
	f, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if optional && os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return fmt.Errorf("snapshot source is not a regular file: %s", src)
	}
	if mode == 0 {
		mode = before.Mode().Perm()
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, f)
	if err := errors.Join(copyErr, out.Chmod(mode), out.Sync(), out.Close()); err != nil {
		return err
	}
	after, err := os.Stat(src)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() ||
		!before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		return fmt.Errorf("snapshot source changed during copy: %s", src)
	}
	return nil
}

func snapshotDirectory(ctx context.Context, src, dst string, excludeManifest bool, stderr io.Writer) error {
	args := []string{"-a"}
	if excludeManifest {
		args = append(args, "--exclude=.ii-manifest")
	}
	args = append(args, "--", src+"/", dst+"/")
	cmd := exec.CommandContext(ctx, "rsync", args...)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	return cmd.Run()
}

func createSnapshot(ctx context.Context, o snapshotOptions, stderr io.Writer) (string, error) {
	for _, path := range []string{o.Dir, o.Profile, o.Pins, o.ConfigHome, o.StateHome, o.DataHome, o.CLI} {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("snapshot paths must be absolute: %q", path)
		}
	}
	if !snapshotCommit.MatchString(o.Metadata.Before) || o.Metadata.Version == "" || o.Keep < 1 {
		return "", errors.New("invalid snapshot identity or retention")
	}
	runtime, name := filepath.Join(o.ConfigHome, "quickshell", "inir"), "inir"
	if info, err := os.Stat(runtime); os.IsNotExist(err) {
		runtime, name = filepath.Join(o.ConfigHome, "quickshell", "ii"), "ii"
	} else if err != nil || !info.IsDir() {
		return "", errors.New("invalid installed runtime directory")
	}
	real, err := filepath.EvalSymlinks(runtime)
	if err != nil {
		return "", fmt.Errorf("no installed runtime to snapshot: %w", err)
	}
	for _, file := range []string{"shell.qml", "scripts/inir"} {
		if st, err := os.Stat(filepath.Join(real, file)); err != nil || !st.Mode().IsRegular() {
			return "", fmt.Errorf("installed runtime lacks %s", file)
		}
	}
	if err := os.MkdirAll(o.Dir, 0700); err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(o.Dir)
	if err != nil {
		return "", err
	}
	if relative, err := filepath.Rel(real, dir); err != nil || filepath.IsLocal(relative) {
		return "", errors.New("snapshot directory is inside the runtime")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	lockCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	lease, err := snapshotLease(lockCtx, root)
	cancel()
	if err != nil {
		return "", err
	}
	defer lease.Close()
	engines := prebuilt.Options{Pins: o.Pins, DataHome: o.DataHome}
	links, err := prebuilt.Links(engines)
	if err != nil {
		return "", err
	}
	now := time.Now()
	meta := o.Metadata
	meta.Schema = 2
	meta.ID = fmt.Sprintf("%s-%09d-%s", now.Format("20060102-150405"), now.Nanosecond(), meta.Before)
	meta.Created = now.Format(time.RFC3339)
	if meta.After == "" {
		meta.After = "pending"
	}
	if meta.Description == "" {
		meta.Description = "Auto snapshot before " + meta.Reason
	}
	stage, err := os.MkdirTemp(dir, ".snapshot-")
	if err != nil {
		return "", err
	}
	defer root.RemoveAll(filepath.Base(stage))
	linkFile := filepath.Join(stage, "prebuilt-links")
	if err := os.WriteFile(linkFile, []byte(strings.Join(links, "\n")+"\n"), 0600); err != nil {
		return "", err
	}
	if err := prebuilt.RestoreLinks(ctx, engines, linkFile, true); err != nil {
		return "", err
	}
	if err := snapshotDirectory(ctx, real, filepath.Join(stage, name), name == "ii", stderr); err != nil {
		return "", fmt.Errorf("snapshot runtime: %w", err)
	}
	h := hub.Default()
	h.ConfigHome = o.ConfigHome
	h.Shell = real
	h.State = filepath.Join(o.StateHome, "inir", "hub")
	h.Plugins = filepath.Join(o.DataHome, "inir", "plugins")
	h.ExpectedRegistry = o.Expect
	if err := h.Checkpoint(filepath.Join(stage, "hub")); err != nil {
		return "", err
	}
	for _, entry := range [][2]string{
		{filepath.Join(o.Profile, "config.json"), "config.json"},
		{filepath.Join(o.Profile, "version"), "installed-version-legacy"},
		{filepath.Join(o.Profile, "version.json"), "installed-version.json"},
		{filepath.Join(o.ConfigHome, "niri", "config.kdl"), "niri-config.kdl"},
		{filepath.Join(o.StateHome, "quickshell", "user", "desktop-items.json"), "desktop-items.json"},
	} {
		if err := copySnapshotFile(entry[0], filepath.Join(stage, entry[1]), true, 0); err != nil {
			return "", err
		}
	}
	// A complete native snapshot must stay on its native restore path even
	// if a required member is subsequently lost. Legacy version-only backups
	// continue to use the older reader.
	if data, info, err := readRestoreFile(filepath.Join(stage, "installed-version.json"), true); err != nil {
		return "", err
	} else if info != nil {
		meta.NativeRestore = true
		if err := validateSnapshotVersion(meta, data); err != nil {
			return "", err
		}
	}
	niri := filepath.Join(o.ConfigHome, "niri", "config.d")
	if info, err := os.Stat(niri); err == nil && info.IsDir() {
		if err := snapshotDirectory(ctx, niri, filepath.Join(stage, "niri-config.d"), false, stderr); err != nil {
			return "", err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := copySnapshotFile(o.CLI, filepath.Join(stage, "inir-cli"), false, 0755); err != nil {
		return "", err
	}
	current, err := prebuilt.Links(engines)
	if err != nil || !slices.Equal(links, current) {
		return "", errors.New("runtime links changed during snapshot")
	}
	if err := prebuilt.RestoreLinks(ctx, engines, linkFile, true); err != nil {
		return "", err
	}
	if current, err := filepath.EvalSymlinks(runtime); err != nil || current != real {
		return "", errors.New("installed runtime changed during snapshot")
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(stage, "snapshot.json"), append(data, '\n'), 0600); err != nil {
		return "", err
	}
	// Do not overwrite an existing directory, including a concurrently
	// published snapshot with the same ID.
	if _, err := root.Lstat(meta.ID); !os.IsNotExist(err) {
		return "", errors.New("snapshot ID already exists")
	}
	parent, err := root.Open(".")
	if err != nil {
		return "", err
	}
	err = unix.Renameat2(int(parent.Fd()), filepath.Base(stage), int(parent.Fd()), meta.ID, unix.RENAME_NOREPLACE)
	parent.Close()
	if err != nil {
		return "", err
	}
	if err := pruneSnapshots(root, o.Keep, meta.ID); err != nil {
		fmt.Fprintln(stderr, "snapshot retained; older snapshot cleanup:", err)
	}
	return meta.ID, nil
}

// SnapshotCommand is the installer's noninteractive native snapshot owner.
// Older setup continues using its previous implementation until it probes
// this capability. The schema and rollback readers are deliberately unchanged.
func SnapshotCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "snapshot-v1")
		return 0
	}
	var err error
	switch {
	case len(args) == 2 && args[0] == "list":
		if !filepath.IsAbs(args[1]) {
			err = errors.New("snapshot directory must be absolute")
			break
		}
		var root *os.Root
		root, err = os.OpenRoot(args[1])
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			break
		}
		defer root.Close()
		var items []savedSnapshot
		items, err = snapshots(root)
		if err == nil {
			for _, item := range items {
				fmt.Fprintln(out, item.name)
			}
		}
	case len(args) == 15 && args[0] == "create":
		var keep int
		keep, err = strconv.Atoi(args[14])
		if err != nil {
			break
		}
		o := snapshotOptions{Dir: args[1], ConfigHome: args[2], Profile: args[3], StateHome: args[4], DataHome: args[5], Pins: args[6], CLI: args[7], Expect: args[8], Keep: keep,
			Metadata: snapshotMetadata{Before: args[9], Version: args[10], Reason: args[11], Description: args[12], After: args[13]}}
		var id string
		id, err = createSnapshot(ctx, o, errOut)
		if err == nil {
			fmt.Fprintln(out, id)
		}
	default:
		fmt.Fprintln(errOut, "snapshot: expected list DIR or create DIR CONFIG_HOME PROFILE STATE_HOME DATA_HOME PINS CLI EXPECT COMMIT VERSION REASON DESCRIPTION AFTER KEEP")
		return 2
	}
	if err != nil {
		fmt.Fprintln(errOut, "snapshot:", err)
		return 1
	}
	return 0
}

package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/hub"
	"github.com/snowarch/inir-cli/internal/prebuilt"
	"github.com/snowarch/inir-cli/internal/session"
	"golang.org/x/sys/unix"
)

type restoreOptions struct {
	Dir, ID, ConfigHome, Profile, StateHome, DataHome, Pins, BinHome, Repo, Expect, CLIDest string
	Auto                                                                                    bool
}

type restoreFile struct {
	path string
	data []byte
	mode os.FileMode
}

func restoreIdentity(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	x, xok := a.Sys().(*syscall.Stat_t)
	y, yok := b.Sys().(*syscall.Stat_t)
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && (!xok || !yok || x.Ctim == y.Ctim)
}

func readRestoreFile(path string, optional bool) ([]byte, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if optional && os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	const limit = 64 * 1024 * 1024
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, fmt.Errorf("invalid rollback file: %s", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	after, statErr := os.Lstat(path)
	if err != nil || len(b) > limit || statErr != nil || !restoreIdentity(info, after) {
		return nil, nil, fmt.Errorf("rollback file changed while reading: %s", path)
	}
	return b, info, nil
}

func (f restoreFile) publish() error {
	old, before, err := readRestoreFile(f.path, true)
	if err != nil {
		return err
	}
	mode := f.mode
	if before != nil && mode == 0 {
		mode = before.Mode().Perm()
	}
	if mode == 0 {
		mode = 0600
	}
	if before != nil && bytes.Equal(old, f.data) && before.Mode().Perm() == mode {
		return nil
	}
	parent := filepath.Dir(f.path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	location, err := root.Stat(".")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".inir-restore-*")
	if err != nil {
		return err
	}
	name := filepath.Base(tmp.Name())
	defer root.Remove(name)
	_, writeErr := tmp.Write(f.data)
	if err := errors.Join(writeErr, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	current, after, err := readRestoreFile(f.path, true)
	now, statErr := os.Stat(parent)
	if err != nil || !restoreIdentity(before, after) || !bytes.Equal(old, current) ||
		statErr != nil || !os.SameFile(location, now) {
		return fmt.Errorf("rollback destination changed meanwhile: %s", f.path)
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	target := filepath.Base(f.path)
	if before == nil {
		err = unix.Renameat2(int(dir.Fd()), name, int(dir.Fd()), target, unix.RENAME_NOREPLACE)
	} else {
		err = root.Rename(name, target)
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}

func restoreDirInfo(path string, optional bool) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if optional && os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("rollback requires an actual directory: %s", path)
	}
	return info, nil
}

func restoreDirSame(path string, before os.FileInfo) error {
	now, err := restoreDirInfo(path, before == nil)
	if err != nil || (before == nil) != (now == nil) || before != nil && !os.SameFile(before, now) {
		return fmt.Errorf("rollback directory changed meanwhile: %s", path)
	}
	return nil
}

func restoreDirectory(ctx context.Context, src, dst string, out io.Writer) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "rsync", "-a", "--checksum", "--delete", "--", src+"/", dst+"/")
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func restoreSnapshot(ctx context.Context, o restoreOptions, out, errOut io.Writer) error {
	for _, path := range []string{o.Dir, o.ConfigHome, o.Profile, o.StateHome, o.DataHome, o.Pins, o.BinHome, o.Repo} {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("rollback paths must be absolute: %q", path)
		}
	}
	if !snapshotName.MatchString(o.ID) || (o.CLIDest != "" && !filepath.IsAbs(o.CLIDest)) {
		return errors.New("invalid rollback identity or CLI destination")
	}
	root, err := os.OpenRoot(o.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	lease, err := snapshotLease(wait, root)
	cancel()
	if err != nil {
		return err
	}
	defer lease.Close()
	snap := filepath.Join(o.Dir, o.ID)
	snapInfo, err := restoreDirInfo(snap, false)
	if err != nil {
		return err
	}
	metaBytes, _, err := readRestoreFile(filepath.Join(snap, "snapshot.json"), false)
	var meta snapshotMetadata
	if err != nil || json.Unmarshal(metaBytes, &meta) != nil || meta.Schema != 2 ||
		meta.ID != o.ID || meta.Version == "" {
		return errors.New("invalid schema-2 rollback snapshot")
	}
	backup := filepath.Join(snap, "inir")
	if _, err := os.Lstat(backup); os.IsNotExist(err) {
		backup = filepath.Join(snap, "ii")
	}
	backupInfo, err := restoreDirInfo(backup, false)
	if err != nil {
		return err
	}
	target := filepath.Join(o.ConfigHome, "quickshell", "inir")
	targetInfo, err := restoreDirInfo(target, false)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	if repo, err := filepath.EvalSymlinks(o.Repo); err == nil && repo == real {
		return errors.New("rollback refuses to overwrite a linked runtime checkout")
	}
	if _, err := os.Lstat(filepath.Join(real, ".git")); !os.IsNotExist(err) {
		return errors.New("rollback refuses to overwrite a runtime checkout")
	}
	if saved, err := filepath.EvalSymlinks(snap); err != nil {
		return err
	} else {
		for _, pair := range [][2]string{{real, saved}, {saved, real}} {
			if rel, err := filepath.Rel(pair[0], pair[1]); err != nil || filepath.IsLocal(rel) {
				return errors.New("rollback snapshot overlaps the installed runtime")
			}
		}
	}
	launcher := filepath.Join(target, "scripts", "inir")
	for _, path := range []string{filepath.Join(backup, "scripts"), filepath.Join(target, "scripts")} {
		if _, err := restoreDirInfo(path, false); err != nil {
			return err
		}
	}
	for _, path := range []string{launcher, filepath.Join(backup, "scripts", "inir"), filepath.Join(backup, "shell.qml")} {
		if _, _, err := readRestoreFile(path, false); err != nil {
			return err
		}
	}
	// The native path handles complete Hub-backed snapshots only. Never restore
	// a legacy raw registry or plugin directory over a managed checkpoint.
	for _, name := range []string{"plugins", "hub-installed.json"} {
		if _, err := os.Lstat(filepath.Join(snap, name)); !os.IsNotExist(err) {
			return errors.New("legacy raw Hub data is not a native rollback snapshot")
		}
	}
	if _, err := restoreDirInfo(filepath.Join(snap, "hub"), false); err != nil {
		return err
	}
	if _, _, err := readRestoreFile(filepath.Join(snap, "hub", "checkpoint.json"), false); err != nil {
		return err
	}
	h := hub.Default()
	h.ConfigHome, h.Shell = o.ConfigHome, target
	h.State, h.Plugins = filepath.Join(o.StateHome, "inir", "hub"), filepath.Join(o.DataHome, "inir", "plugins")
	h.ExpectedRegistry = o.Expect
	if err := h.ValidateCheckpoint(filepath.Join(snap, "hub")); err != nil {
		return err
	}
	engines := prebuilt.Options{Pins: o.Pins, DataHome: o.DataHome}
	links := filepath.Join(snap, "prebuilt-links")
	linkData, linkInfo, err := readRestoreFile(links, false)
	if err != nil {
		return err
	}
	if err := prebuilt.RestoreLinks(ctx, engines, links, true); err != nil {
		return err
	}
	if !o.Auto {
		for _, path := range []string{filepath.Join(o.Profile, "version.json"), filepath.Join(target, "version.json")} {
			data, _, err := readRestoreFile(path, true)
			if err != nil {
				return err
			}
			var record map[string]any
			if json.Unmarshal(data, &record) == nil {
				for _, key := range []string{"installMode", "install_mode", "updateStrategy", "update_strategy"} {
					if record[key] == "package-managed" || record[key] == "package-manager" {
						return errors.New("snapshot rollback is unavailable for package-managed installs")
					}
				}
			}
		}
	}
	files := map[string]restoreFile{}
	for _, entry := range []struct {
		name, path string
		required   bool
	}{
		{"config.json", filepath.Join(o.Profile, "config.json"), false},
		{"niri-config.kdl", filepath.Join(o.ConfigHome, "niri", "config.kdl"), false},
		{"desktop-items.json", filepath.Join(o.StateHome, "quickshell", "user", "desktop-items.json"), false},
		{"installed-version.json", filepath.Join(o.Profile, "version.json"), true},
		{"installed-version-legacy", filepath.Join(o.Profile, "version"), false},
	} {
		data, info, err := readRestoreFile(filepath.Join(snap, entry.name), !entry.required)
		if err != nil {
			return err
		}
		if info != nil {
			if _, _, err := readRestoreFile(entry.path, true); err != nil {
				return err
			}
			files[entry.name] = restoreFile{path: entry.path, data: data, mode: info.Mode().Perm()}
		}
	}
	if err := validateSnapshotVersion(meta, files["installed-version.json"].data); err != nil {
		return err
	}
	niriSource, niriTarget := filepath.Join(snap, "niri-config.d"), filepath.Join(o.ConfigHome, "niri", "config.d")
	niriInfo, err := restoreDirInfo(niriSource, true)
	if err != nil {
		return err
	}
	var niriBefore os.FileInfo
	if niriInfo != nil {
		niriBefore, err = restoreDirInfo(niriTarget, true)
		if err != nil {
			return err
		}
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	restoreIntegration, err := session.PrepareCopyIntegrationRollback(target, backup, o.BinHome, o.ConfigHome, runtimeDir)
	if err != nil {
		return err
	}
	var cliStage, cliPrevious string
	cliSource := filepath.Join(snap, "inir-cli")
	if o.CLIDest != "" {
		cliStage, cliPrevious, err = prebuilt.StageSnapshotCLI(ctx, cliSource, o.CLIDest)
		if err != nil {
			return err
		}
		defer os.RemoveAll(cliStage)
	}
	// Everything above is read-only preflight, apart from the shared lease.
	run := func(action string) error {
		wait, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(wait, "bash", launcher, action, "-c", target)
		cmd.Stdout, cmd.Stderr = out, errOut
		return cmd.Run()
	}
	fmt.Fprintf(out, "Restoring snapshot (native): %s\n", o.ID)
	if err := run("stop"); err != nil {
		return fmt.Errorf("could not stop the shell before rollback: %w", err)
	}
	if err := restoreDirSame(snap, snapInfo); err != nil {
		return err
	}
	if err := restoreDirSame(backup, backupInfo); err != nil {
		return err
	}
	if err := restoreDirSame(target, targetInfo); err != nil {
		return err
	}
	if current, now, err := readRestoreFile(links, false); err != nil || !restoreIdentity(linkInfo, now) || !bytes.Equal(linkData, current) {
		return errors.New("snapshot runtime links changed meanwhile")
	}
	if err := h.RestoreCheckpoint(filepath.Join(snap, "hub")); err != nil {
		if !o.Auto {
			_ = run("restart")
		}
		return fmt.Errorf("Hub checkpoint could not be restored; base not replaced: %w", err)
	}
	if err := restoreDirectory(ctx, backup, target, errOut); err != nil {
		return err
	}
	if err := restoreIntegration(); err != nil {
		return err
	}
	publish := func(name string) error {
		if f, ok := files[name]; ok {
			return f.publish()
		}
		return nil
	}
	for _, name := range []string{"config.json", "niri-config.kdl"} {
		if err := publish(name); err != nil {
			return err
		}
	}
	if niriInfo != nil {
		if err := restoreDirSame(niriSource, niriInfo); err != nil {
			return err
		}
		if err := restoreDirSame(niriTarget, niriBefore); err != nil {
			return err
		}
		if err := restoreDirectory(ctx, niriSource, niriTarget, errOut); err != nil {
			return err
		}
	}
	if current, now, err := readRestoreFile(links, false); err != nil || !restoreIdentity(linkInfo, now) || !bytes.Equal(linkData, current) {
		return errors.New("snapshot runtime links changed meanwhile")
	}
	if err := prebuilt.RestoreLinks(ctx, engines, links, false); err != nil {
		return err
	}
	for _, name := range []string{"desktop-items.json", "installed-version.json", "installed-version-legacy"} {
		if err := publish(name); err != nil {
			return err
		}
	}
	// Journal recovery and every other native operation use the new binary.
	// Only after they finish may the prior CLI be published.
	if o.CLIDest != "" {
		if err := prebuilt.ActivateCLIStage(ctx, cliStage, filepath.Dir(o.CLIDest), cliPrevious, filepath.Join(cliStage, "previous")); err != nil {
			return err
		}
	}
	if !o.Auto {
		if os.Getenv("NIRI_SOCKET") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
			if err := run("restart"); err != nil {
				return fmt.Errorf("snapshot restored but shell restart failed: %w", err)
			}
		} else {
			fmt.Fprintln(out, "Not in graphical session - shell restart skipped")
		}
		fmt.Fprintln(out, "Snapshot restored")
	}
	return nil
}

func SnapshotRestoreCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "snapshot-restore-v1")
		return 0
	}
	if len(args) != 12 || (args[10] != "true" && args[10] != "false") {
		fmt.Fprintln(errOut, "snapshot-restore: expected DIR ID CONFIG PROFILE STATE DATA PINS BIN REPO EXPECT AUTO CLI_DEST")
		return 2
	}
	o := restoreOptions{Dir: args[0], ID: args[1], ConfigHome: args[2], Profile: args[3], StateHome: args[4], DataHome: args[5],
		Pins: args[6], BinHome: args[7], Repo: args[8], Expect: args[9], Auto: args[10] == "true", CLIDest: args[11]}
	if err := restoreSnapshot(ctx, o, out, errOut); err != nil {
		fmt.Fprintln(errOut, "snapshot-restore:", err)
		return 1
	}
	return 0
}

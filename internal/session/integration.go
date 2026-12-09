package session

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

type integrationEntry struct {
	path string
	info os.FileInfo
	data []byte
	link string
}

func integrationSnapshot(path string) (integrationEntry, error) {
	entry := integrationEntry{path: path}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return entry, nil
	}
	if err != nil {
		return entry, err
	}
	entry.info = info
	if info.Mode()&os.ModeSymlink != 0 {
		entry.link, err = os.Readlink(path)
		return entry, err
	}
	if !info.Mode().IsRegular() {
		return entry, fmt.Errorf("not a regular file or link: %s", path)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return entry, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !integrationIdentity(info, opened) {
		return entry, fmt.Errorf("file changed while opening: %s", path)
	}
	entry.data, err = io.ReadAll(io.LimitReader(file, 16*1024*1024+1))
	if err != nil {
		return entry, err
	}
	if len(entry.data) > 16*1024*1024 {
		return entry, fmt.Errorf("integration file is too large: %s", path)
	}
	after, err := file.Stat()
	if err != nil || !integrationIdentity(info, after) {
		return entry, fmt.Errorf("file changed while reading: %s", path)
	}
	return entry, nil
}

func integrationIdentity(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !os.SameFile(a, b) || a.Mode() != b.Mode() || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	x, xok := a.Sys().(*syscall.Stat_t)
	y, yok := b.Sys().(*syscall.Stat_t)
	return !xok || !yok || x.Ctim == y.Ctim
}

func (entry integrationEntry) unchanged() error {
	now, err := integrationSnapshot(entry.path)
	if err != nil {
		return err
	}
	if !integrationIdentity(entry.info, now.info) || entry.link != now.link || !bytes.Equal(entry.data, now.data) {
		return fmt.Errorf("integration file changed meanwhile: %s", entry.path)
	}
	return nil
}

func (entry integrationEntry) publish(data []byte, link string, mode os.FileMode) (bool, error) {
	if entry.info != nil && ((link != "" && entry.link == link) ||
		(link == "" && entry.info.Mode().IsRegular() && bytes.Equal(entry.data, data) && entry.info.Mode().Perm() == mode.Perm())) {
		return false, entry.unchanged()
	}
	parent := filepath.Dir(entry.path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return false, err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return false, err
	}
	defer root.Close()
	parentInfo, err := root.Stat(".")
	if err != nil {
		return false, err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false, err
	}
	temp := fmt.Sprintf(".inir-integration-%x", nonce)
	defer root.Remove(temp)
	if link != "" {
		err = root.Symlink(link, temp)
	} else {
		var f *os.File
		f, err = root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_, writeErr := f.Write(data)
			err = errors.Join(writeErr, f.Chmod(mode.Perm()), f.Sync(), f.Close())
		}
	}
	if err != nil {
		return false, err
	}
	now, err := os.Stat(parent)
	if err != nil || !os.SameFile(parentInfo, now) {
		return false, fmt.Errorf("integration directory changed: %s", parent)
	}
	if err := entry.unchanged(); err != nil {
		return false, err
	}
	name := filepath.Base(entry.path)
	if entry.info == nil {
		err = root.Link(temp, name)
	} else {
		err = root.Rename(temp, name)
	}
	return err == nil, err
}

func integrationAsset(payload, name string) (integrationEntry, error) {
	root, err := os.OpenRoot(payload)
	if err != nil {
		return integrationEntry{}, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return integrationEntry{}, err
	}
	info, err := f.Stat()
	f.Close()
	if err != nil || !info.Mode().IsRegular() {
		return integrationEntry{}, fmt.Errorf("not a regular installed asset: %s", name)
	}
	entry, err := integrationSnapshot(filepath.Join(payload, name))
	if err == nil && !integrationIdentity(info, entry.info) {
		err = fmt.Errorf("installed asset changed: %s", name)
	}
	return entry, err
}

func integrationPath(e Env, key, fallback string) (string, error) {
	path := e.home(key, fallback)
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
		return "", fmt.Errorf("expected an absolute %s path", key)
	}
	return filepath.Clean(path), nil
}

// PrepareCopyIntegrationRollback recognizes only generated launcher and unit
// copies. Their guarded publication is deferred until the runtime is restored.
// Personal files, links, masks and drop-ins are not rollback targets.
func PrepareCopyIntegrationRollback(runtime, backup, bin, configHome, runtimeDir string) (func() error, error) {
	var writes []func() error
	launcher := filepath.Join(bin, "inir")
	entry, err := integrationSnapshot(launcher)
	if err != nil {
		return nil, err
	}
	if entry.info != nil && entry.info.Mode().IsRegular() {
		old, err := integrationAsset(runtime, "scripts/inir")
		if err != nil {
			return nil, err
		}
		if bytes.Equal(entry.data, old.data) {
			saved, err := integrationAsset(backup, "scripts/inir")
			if err != nil {
				return nil, err
			}
			writes = append(writes, func() error {
				if entry.unchanged() != nil {
					return nil // a concurrent personal edit wins
				}
				_, err := entry.publish(saved.data, "", 0755)
				return err
			})
		}
	}
	unit, err := integrationSnapshot(filepath.Join(configHome, "systemd", "user", "inir.service"))
	if err != nil {
		return nil, err
	}
	if unit.info != nil && unit.info.Mode().IsRegular() {
		old, e1 := RenderCopyUnit(filepath.Join(runtime, "assets", "systemd", "inir.service"), launcher)
		saved, e2 := RenderCopyUnit(filepath.Join(backup, "assets", "systemd", "inir.service"), launcher)
		if e1 == nil && e2 == nil && bytes.Equal(unit.data, old) {
			writes = append(writes, func() error {
				if unit.unchanged() != nil {
					return nil
				}
				changed, err := unit.publish(saved, "", unit.info.Mode().Perm())
				if err != nil || !changed {
					return err
				}
				manager := NewSystemd(runtimeDir)
				if manager.Usable() {
					return manager.Reload()
				}
				return nil
			})
		}
	}
	return func() error {
		for _, write := range writes {
			if err := write(); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func SyncLauncher(e Env, payload, mode string) (bool, error) {
	if mode == "package-managed" {
		return false, nil
	}
	if mode != "repo-link" && mode != "repo-copy" {
		return false, fmt.Errorf("unknown launcher install mode: %s", mode)
	}
	bin, err := integrationPath(e, "XDG_BIN_HOME", ".local/bin")
	if err != nil {
		return false, err
	}
	source, err := integrationAsset(payload, "scripts/inir")
	if err != nil {
		return false, err
	}
	target, err := integrationSnapshot(filepath.Join(bin, "inir"))
	if err != nil {
		return false, err
	}
	if err := source.unchanged(); err != nil {
		return false, err
	}
	link := ""
	if mode == "repo-link" {
		if source.info.Mode().Perm()&0111 == 0 {
			return false, fmt.Errorf("installed launcher is not executable: %s", source.path)
		}
		link = source.path
	}
	return target.publish(source.data, link, 0755)
}

var desktopExecLine = regexp.MustCompile("(?m)^Exec=.*$")

func DesktopEntry(data []byte, launcher, command string) ([]byte, error) {
	if !filepath.IsAbs(launcher) || strings.ContainsAny(launcher, "\x00\r\n=") {
		return nil, fmt.Errorf("launcher path cannot be represented in a desktop entry")
	}
	quoted := strings.ContainsAny(launcher, " \t\"'\\><~|&;$*?#()"+string(rune(96)))
	value := strings.ReplaceAll(launcher, "%", "%%")
	if quoted {
		value = strings.NewReplacer("\\", "\\\\\\\\", "\"", "\\\\\"", "$", "\\\\$", string(rune(96)), "\\\\"+string(rune(96)), "\t", "\\t").Replace(value)
		value = "\"" + value + "\""
	}
	if strings.Contains(launcher, "%") {
		value = "/usr/bin/env -- " + value
	}
	return desktopExecLine.ReplaceAllLiteral(data, []byte("Exec="+value+" "+command)), nil
}

func SyncDesktopIntegration(e Env, payload string) (int, error) {
	bin, err := integrationPath(e, "XDG_BIN_HOME", ".local/bin")
	if err != nil {
		return 0, err
	}
	data, err := integrationPath(e, "XDG_DATA_HOME", ".local/share")
	if err != nil {
		return 0, err
	}
	type asset struct {
		source integrationEntry
		target integrationEntry
		data   []byte
	}
	var pending []asset
	for _, item := range []struct{ source, dest, command string }{
		{"assets/icons/inir.svg", "icons/hicolor/scalable/apps/inir.svg", ""},
		{"assets/applications/inir.desktop", "applications/inir.desktop", "service restart"},
		{"assets/applications/inir-settings.desktop", "applications/inir-settings.desktop", "settings"},
	} {
		source, err := integrationAsset(payload, item.source)
		if os.IsNotExist(err) && item.command == "" {
			source, err = integrationAsset(payload, "assets/icons/desktop-symbolic.svg")
		}
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		content := source.data
		if item.command != "" {
			content, err = DesktopEntry(content, filepath.Join(bin, "inir"), item.command)
			if err != nil {
				return 0, err
			}
		}
		target, err := integrationSnapshot(filepath.Join(data, item.dest))
		if err != nil {
			return 0, err
		}
		pending = append(pending, asset{source, target, content})
	}
	for _, item := range pending {
		if err := item.source.unchanged(); err != nil {
			return 0, err
		}
	}
	count := 0
	for _, item := range pending {
		changed, err := item.target.publish(item.data, "", 0644)
		if err != nil {
			return count, err
		}
		if changed {
			count++
		}
	}
	return count, nil
}

var AccelHooks = []string{"inir-washi", "inir-opencode-themegen", "inir-vscode-themegen", "inir-zed-themegen"}

func SyncAccelHooks(e Env) (int, error) {
	data, err := integrationPath(e, "XDG_DATA_HOME", ".local/share")
	if err != nil {
		return 0, err
	}
	state, err := integrationPath(e, "XDG_STATE_HOME", ".local/state")
	if err != nil {
		return 0, err
	}
	bin := filepath.Join(data, "inir", "accel", "current", "inir-accel")
	available := executable(bin)
	var entries []integrationEntry
	for _, name := range AccelHooks {
		entry, err := integrationSnapshot(filepath.Join(state, "quickshell", "user", "generated", "bin", name))
		if err != nil {
			return 0, err
		}
		entries = append(entries, entry)
	}
	count := 0
	for _, entry := range entries {
		if !available && !strings.HasSuffix(entry.link, "/accel/current/inir-accel") {
			continue
		}
		if entry.link != "" && entry.link != bin && !strings.HasSuffix(entry.link, "/accel/current/inir-accel") {
			return count, fmt.Errorf("preserving personal helper link: %s", entry.path)
		}
		backup, err := integrationSnapshot(entry.path + ".go.bak")
		if err != nil {
			return count, err
		}
		if backup.info != nil && !backup.info.Mode().IsRegular() {
			return count, fmt.Errorf("preserving nonregular helper backup: %s", backup.path)
		}
		if available {
			if entry.info != nil && entry.info.Mode().IsRegular() {
				if _, err := backup.publish(entry.data, "", entry.info.Mode().Perm()); err != nil {
					return count, err
				}
			}
			changed, err := entry.publish(nil, bin, 0755)
			if err != nil {
				return count, err
			}
			if changed {
				count++
			}
		} else if backup.info != nil {
			if _, err := entry.publish(backup.data, "", backup.info.Mode().Perm()); err != nil {
				return count, err
			}
			if err := backup.unchanged(); err != nil {
				return count, err
			}
			if err := os.Remove(backup.path); err != nil {
				return count, err
			}
			count++
		} else {
			if err := entry.unchanged(); err != nil {
				return count, err
			}
			if err := os.Remove(entry.path); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}

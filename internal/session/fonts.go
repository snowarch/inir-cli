package session

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type bundledFontTree struct {
	name, path, real string
	faces            map[string]os.FileInfo
}

func retireFontconfigUUIDs(tree bundledFontTree) {
	filepath.WalkDir(tree.real, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Name() == ".uuid" && entry.Type().IsRegular() {
			before, err := entry.Info()
			if err == nil {
				if now, err := os.Lstat(path); err == nil && integrationIdentity(before, now) {
					os.Remove(path)
				}
			}
		}
		return nil
	})
}

func bundledFontTrees(payload string) ([]bundledFontTree, string, error) {
	if !filepath.IsAbs(payload) {
		return nil, "", fmt.Errorf("expected an absolute runtime payload")
	}
	dirs := map[string]string{"inir": filepath.Join(payload, "assets", "fonts")}
	modules, err := os.ReadDir(filepath.Join(payload, "modules"))
	if err != nil && !os.IsNotExist(err) {
		return nil, "", err
	}
	for _, module := range modules {
		if strings.HasPrefix(module.Name(), ".") {
			continue
		}
		path := filepath.Join(payload, "modules", module.Name())
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if info.IsDir() {
			dirs["inir-"+module.Name()] = filepath.Join(path, "assets", "fonts")
		}
	}
	names := make([]string, 0, len(dirs))
	for name := range dirs {
		names = append(names, name)
	}
	sort.Strings(names)
	var trees []bundledFontTree
	sum := sha256.New()
	for _, name := range names {
		path := dirs[name]
		real, err := filepath.EvalSymlinks(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		info, err := os.Stat(real)
		if err != nil {
			return nil, "", err
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("not a font directory: %s", path)
		}
		tree := bundledFontTree{name: name, path: path, real: real, faces: map[string]os.FileInfo{}}
		fmt.Fprintf(sum, "%s\x00%s\x00%s\x00", name, path, real)
		err = filepath.WalkDir(real, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			switch filepath.Ext(entry.Name()) {
			case ".ttf", ".otf", ".ttc":
			default:
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(real, path)
			if err != nil {
				return err
			}
			tree.faces[rel] = info
			fmt.Fprintf(sum, "%s\x00%d\x00%d\x00%d\x00", rel, info.Size(), info.Mode(), info.ModTime().UnixNano())
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				fmt.Fprintf(sum, "%d:%d:%d:%d\x00", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
			}
			return nil
		})
		if err != nil {
			return nil, "", err
		}
		trees = append(trees, tree)
	}
	return trees, fmt.Sprintf("native-fonts-v1:%x\n", sum.Sum(nil)), nil
}

func fontDirectoryOwned(path, source string) (bool, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return false, nil, err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return filepath.Clean(target) == filepath.Clean(source), info, nil
	}
	if !info.IsDir() {
		return false, info, nil
	}
	marker, err := os.Lstat(filepath.Join(path, ".inir-fonts"))
	if err != nil && !os.IsNotExist(err) {
		return false, info, err
	}
	return err == nil && marker.Mode().IsRegular(), info, nil
}

func fontDirectoryCurrent(path string, tree bundledFontTree) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	seen := map[string]bool{}
	err = filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == path || entry.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(path, name)
		if (rel == ".inir-fonts" || entry.Name() == ".uuid") && entry.Type().IsRegular() {
			return nil
		}
		if _, ok := tree.faces[rel]; !ok || entry.Type()&os.ModeSymlink == 0 {
			return fmt.Errorf("unexpected font entry")
		}
		if target, err := os.Readlink(name); err != nil || target != filepath.Join(tree.path, rel) {
			return fmt.Errorf("stale font link")
		}
		seen[rel] = true
		return nil
	})
	return err == nil && len(seen) == len(tree.faces)
}

func stageFontDirectory(dest string, tree bundledFontTree, before os.FileInfo) error {
	temp, err := os.MkdirTemp(filepath.Dir(dest), ".inir-fonts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.Chmod(temp, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(temp, ".inir-fonts"), nil, 0644); err != nil {
		return err
	}
	for face := range tree.faces {
		path := filepath.Join(temp, face)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join(tree.path, face), path); err != nil {
			return err
		}
	}
	owned, current, err := fontDirectoryOwned(dest, tree.path)
	if err != nil || !owned || !integrationIdentity(before, current) {
		return fmt.Errorf("font directory changed meanwhile: %s", dest)
	}
	if current == nil {
		return unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, dest, unix.RENAME_NOREPLACE)
	}
	err = unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, dest, unix.RENAME_EXCHANGE)
	if err == nil || (!errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP)) {
		return err
	}
	previous := temp + ".previous"
	if _, err := os.Lstat(previous); !os.IsNotExist(err) {
		return fmt.Errorf("font backup already exists: %s", previous)
	}
	if err := os.Rename(dest, previous); err != nil {
		return err
	}
	if err := os.Rename(temp, dest); err != nil {
		return errors.Join(err, os.Rename(previous, dest))
	}
	return os.RemoveAll(previous)
}

func integrationLock(ctx context.Context, path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("not a regular integration lock: %s", path)
	}
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, nil
		} else if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func SyncBundledFonts(ctx context.Context, e Env, payload string) (int, error) {
	data, err := integrationPath(e, "XDG_DATA_HOME", ".local/share")
	if err != nil {
		return 0, err
	}
	state, err := integrationPath(e, "XDG_STATE_HOME", ".local/state")
	if err != nil {
		return 0, err
	}
	generated := filepath.Join(state, "quickshell", "user", "generated")
	lock, err := integrationLock(ctx, filepath.Join(generated, "bundled-fonts.lock"))
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	trees, stamp, err := bundledFontTrees(payload)
	if err != nil {
		return 0, err
	}
	record, err := integrationSnapshot(filepath.Join(generated, "bundled-fonts.stamp"))
	if err != nil {
		return 0, err
	}
	if record.link != "" {
		return 0, fmt.Errorf("preserving linked font record: %s", record.path)
	}
	fonts := filepath.Join(data, "fonts")
	if err := os.MkdirAll(fonts, 0755); err != nil {
		return 0, err
	}
	count := 0
	wanted := map[string]bool{}
	for _, tree := range trees {
		wanted[tree.name] = true
		dest := filepath.Join(fonts, tree.name)
		owned, before, err := fontDirectoryOwned(dest, tree.path)
		if err != nil {
			return count, err
		}
		if !owned || fontDirectoryCurrent(dest, tree) {
			continue
		}
		if _, now, err := bundledFontTrees(payload); err != nil || now != stamp {
			return count, fmt.Errorf("bundled fonts changed during synchronization")
		}
		if err := stageFontDirectory(dest, tree, before); err != nil {
			return count, err
		}
		count++
	}
	entries, err := os.ReadDir(fonts)
	if err != nil {
		return count, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if wanted[name] || (name != "inir" && !strings.HasPrefix(name, "inir-")) {
			continue
		}
		path := filepath.Join(fonts, name)
		source := filepath.Join(payload, "modules", strings.TrimPrefix(name, "inir-"), "assets", "fonts")
		if name == "inir" {
			source = filepath.Join(payload, "assets", "fonts")
		}
		owned, _, err := fontDirectoryOwned(path, source)
		if err != nil {
			return count, err
		}
		if owned {
			if err := os.RemoveAll(path); err != nil {
				return count, err
			}
			count++
		}
	}
	if count != 0 || string(record.data) != stamp {
		if _, now, err := bundledFontTrees(payload); err != nil || now != stamp {
			return count, fmt.Errorf("bundled fonts changed during synchronization")
		}
		for _, tree := range trees {
			retireFontconfigUUIDs(tree)
		}
		if bin, err := exec.LookPath("fc-cache"); err == nil {
			cmd := exec.CommandContext(ctx, bin, "-f", fonts)
			cmd.Env = e.List()
			if out, err := cmd.CombinedOutput(); err != nil {
				return count, fmt.Errorf("font cache refresh: %w: %s", err, strings.TrimSpace(string(out)))
			}
		}
		if _, err := record.publish([]byte(stamp), "", 0644); err != nil {
			return count, err
		}
	}
	return count, nil
}

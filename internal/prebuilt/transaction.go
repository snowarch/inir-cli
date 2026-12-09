package prebuilt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type directoryID struct {
	Device, Inode uint64
}

func directoryIdentity(info os.FileInfo) directoryID {
	if info != nil && info.IsDir() {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			return directoryID{uint64(stat.Dev), stat.Ino}
		}
	}
	return directoryID{}
}

type entryState struct {
	Device, Inode uint64
	Mode          os.FileMode
	Size, ModTime int64
	Link, Hash    string
}

type publication struct {
	Name                   string
	Before, Backup, Staged entryState
	Pending                entryState
}

type createdDirectory struct {
	Name string
	ID   directoryID
}

type pending struct {
	Temp, Version, ParentSHA, AddonSHA string
	Parent                             directoryID
	Entries                            []publication
	Marker                             publication
	Directories                        []createdDirectory
	Started, Committed                 bool
}

const journalName = ".qs-rs-webengine.pending.json"

func readRecord(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid runtime record: %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("runtime record is too large: %s", name)
	}
	return data, err
}

func readSmall(root *os.Root, name string) ([]byte, error) {
	return readRecord(root, name, 8192)
}

func inspect(root *os.Root, name string) (entryState, error) {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return entryState{}, nil
	}
	if err != nil {
		return entryState{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return entryState{}, fmt.Errorf("runtime file identity unavailable: %s", name)
	}
	state := entryState{Device: uint64(st.Dev), Inode: st.Ino, Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime().UnixNano()}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		state.Link, err = root.Readlink(name)
	case info.Mode().IsRegular():
		f, openErr := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return state, openErr
		}
		opened, statErr := f.Stat()
		if statErr != nil || !identity(info, opened) || info.Size() > 1024*1024*1024 {
			f.Close()
			return state, fmt.Errorf("runtime file changed or is too large: %s", name)
		}
		sum := sha256.New()
		_, err = io.Copy(sum, f)
		after, statErr := f.Stat()
		f.Close()
		if statErr != nil || !identity(info, after) {
			return state, fmt.Errorf("runtime file changed while reading: %s", name)
		}
		state.Hash = fmt.Sprintf("%x", sum.Sum(nil))
	default:
		return state, fmt.Errorf("preserving nonregular runtime file: %s", name)
	}
	after, statErr := root.Lstat(name)
	if statErr != nil || !identity(info, after) {
		return state, fmt.Errorf("runtime entry changed while reading: %s", name)
	}
	return state, err
}

func sameEntry(a, b entryState) bool { return a == b }

func sameInode(a, b entryState) bool {
	return a.Inode != 0 && a.Inode == b.Inode && a.Device == b.Device
}

func cloneFile(ctx context.Context, root *os.Root, source, target string, before os.FileInfo) error {
	return cloneFileTo(ctx, root, root, source, target, before)
}

func cloneFileTo(ctx context.Context, src, dst *os.Root, source, target string, before os.FileInfo) error {
	in, err := src.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !identity(before, opened) {
		return fmt.Errorf("runtime changed while backing up %s", source)
	}
	out, err := dst.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		_, err = io.Copy(out, contextReader{ctx, in})
		if err != nil {
			out.Close()
			return err
		}
	}
	err = errors.Join(out.Chmod(before.Mode().Perm()), out.Sync(), out.Close())
	if err != nil {
		return err
	}
	after, err := in.Stat()
	if err != nil || !identity(before, after) {
		return fmt.Errorf("runtime changed while backing up %s", source)
	}
	return dst.Chtimes(target, before.ModTime(), before.ModTime())
}

func preparePublication(ctx context.Context, root *os.Root, temp, name string) (publication, error) {
	p := publication{Name: name}
	if err := realParents(root, name); err != nil {
		return p, err
	}
	var err error
	p.Before, err = inspect(root, name)
	if err != nil {
		return p, err
	}
	p.Staged, err = inspect(root, filepath.Join(temp, "unpacked", name))
	if err != nil || p.Staged.Inode == 0 {
		return p, fmt.Errorf("prepared add-on file unavailable: %s", name)
	}
	if p.Before.Inode != 0 {
		backup := filepath.Join(temp, "backup", name)
		if err := root.MkdirAll(filepath.Dir(backup), 0700); err != nil {
			return p, err
		}
		if p.Before.Mode&os.ModeSymlink != 0 {
			err = root.Symlink(p.Before.Link, backup)
		} else {
			info, statErr := root.Lstat(name)
			if statErr != nil {
				return p, statErr
			}
			err = cloneFile(ctx, root, name, backup, info)
		}
		if err != nil {
			return p, err
		}
		p.Backup, err = inspect(root, backup)
		if err != nil {
			return p, err
		}
	}
	current, err := inspect(root, name)
	if err != nil || !sameEntry(current, p.Before) {
		return p, fmt.Errorf("runtime file changed during preparation: %s", name)
	}
	return p, nil
}

func writeJournal(root *os.Root, p pending, before []byte) ([]byte, error) {
	data, err := json.Marshal(p)
	if err != nil || len(data) > 1024*1024 {
		return nil, fmt.Errorf("add-on recovery record is too large or invalid")
	}
	name := filepath.Join(p.Temp, "journal-next")
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	defer root.Remove(name)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return nil, err
	}
	if before == nil {
		err = root.Link(name, journalName)
	} else {
		now, readErr := readRecord(root, journalName, 1024*1024)
		if readErr != nil || !bytes.Equal(now, before) {
			return nil, fmt.Errorf("add-on recovery record changed meanwhile")
		}
		err = root.Rename(name, journalName)
	}
	return data, err
}

func publishPending(root *os.Root, p pending) error {
	now, err := inspect(root, p.Marker.Name)
	if err != nil {
		return err
	}
	if !sameEntry(now, p.Marker.Before) && !sameEntry(now, p.Marker.Backup) && !sameEntry(now, p.Marker.Staged) && !sameEntry(now, p.Marker.Pending) {
		return fmt.Errorf("add-on marker changed meanwhile; preserving it")
	}
	source := filepath.Join(p.Temp, "marker-pending")
	have, err := inspect(root, source)
	if err != nil || !sameEntry(have, p.Marker.Pending) {
		return fmt.Errorf("prepared add-on marker changed")
	}
	next := filepath.Join(p.Temp, "marker-next")
	if previous, err := inspect(root, next); err != nil {
		return err
	} else if previous.Inode != 0 {
		if !sameEntry(previous, p.Marker.Pending) {
			return fmt.Errorf("unexpected staged add-on marker")
		}
		if err := root.Remove(next); err != nil {
			return err
		}
	}
	if err := root.Link(source, next); err != nil {
		return err
	}
	return root.Rename(next, p.Marker.Name)
}

func restorePublication(root *os.Root, temp string, p publication) error {
	now, err := inspect(root, p.Name)
	if err != nil {
		return err
	}
	if sameEntry(now, p.Before) || (p.Backup.Inode != 0 && sameEntry(now, p.Backup)) {
		return nil
	}
	if !sameEntry(now, p.Staged) && (p.Pending.Inode == 0 || !sameEntry(now, p.Pending)) {
		return fmt.Errorf("runtime file changed; preserving it and its recovery copy: %s", p.Name)
	}
	if p.Before.Inode == 0 {
		return root.Remove(p.Name)
	}
	backup := filepath.Join(temp, "backup", p.Name)
	have, err := inspect(root, backup)
	if err != nil || !sameEntry(have, p.Backup) {
		return fmt.Errorf("runtime recovery copy changed: %s", p.Name)
	}
	return root.Rename(backup, p.Name)
}

func readyAt(root *os.Root, p pending) bool {
	parent, parentErr := readSmall(root, ".sha256")
	marker, markerErr := readSmall(root, ".qs-rs-webengine.sha256")
	return parentErr == nil && markerErr == nil && strings.TrimSpace(string(parent)) == p.ParentSHA &&
		strings.TrimSpace(string(marker)) == p.AddonSHA && filesPresent(root, "qs-rs-webengine")
}

func validPending(p pending) bool {
	if !validComponent(p.Version) || !validComponent(p.Temp) || !strings.HasPrefix(p.Temp, ".qs-rs-webengine-") ||
		!checksum.MatchString(p.ParentSHA) || !checksum.MatchString(p.AddonSHA) || p.Parent.Inode == 0 {
		return false
	}
	names := map[string]bool{}
	for _, entry := range p.Entries {
		if !addonPath(entry.Name, false) || filepath.Clean(entry.Name) != entry.Name || names[entry.Name] || entry.Staged.Inode == 0 {
			return false
		}
		names[entry.Name] = true
	}
	for _, dir := range p.Directories {
		if !addonPath(dir.Name, true) || filepath.Clean(dir.Name) != dir.Name || dir.ID.Inode == 0 {
			return false
		}
	}
	return (!p.Committed || p.Started) && (!p.Started || (p.Marker.Name == ".qs-rs-webengine.sha256" && p.Marker.Staged.Inode != 0 && p.Marker.Pending.Inode != 0))
}

func recoverPending(root *os.Root, dir *os.File) error {
	data, err := readRecord(root, journalName, 1024*1024)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var p pending
	current, statErr := root.Stat(".")
	if json.Unmarshal(data, &p) != nil || !validPending(p) || statErr != nil || directoryIdentity(current) != p.Parent {
		return fmt.Errorf("invalid add-on recovery record; preserving it")
	}
	temp, tempErr := root.Lstat(p.Temp)
	if tempErr != nil && !os.IsNotExist(tempErr) || tempErr == nil && !temp.IsDir() {
		return fmt.Errorf("add-on staging directory changed; preserving recovery files")
	}
	if p.Started && !p.Committed {
		entries := append(append([]publication{}, p.Entries...), p.Marker)
		ours := false
		for _, entry := range entries {
			now, err := inspect(root, entry.Name)
			if err != nil {
				return err
			}
			if sameInode(now, entry.Staged) || sameInode(now, entry.Pending) {
				ours = true
			}
		}
		if ours {
			if tempErr != nil {
				return fmt.Errorf("add-on recovery copies are missing")
			}
			if err := publishPending(root, p); err != nil {
				return err
			}
			var problems []error
			for i := len(p.Entries) - 1; i >= 0; i-- {
				if err := restorePublication(root, p.Temp, p.Entries[i]); err != nil {
					problems = append(problems, err)
				}
			}
			if len(problems) != 0 {
				return errors.Join(problems...)
			}
			if err := restorePublication(root, p.Temp, p.Marker); err != nil {
				return err
			}
		}
	}
	if !p.Committed {
		for i := len(p.Directories) - 1; i >= 0; i-- {
			owned := p.Directories[i]
			info, err := root.Lstat(owned.Name)
			if err == nil && directoryIdentity(info) == owned.ID {
				if err := root.Remove(owned.Name); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
					return err
				}
			}
		}
	}
	if tempErr == nil {
		if err := root.RemoveAll(p.Temp); err != nil {
			return err
		}
	}
	if err := root.Remove(journalName); err != nil {
		return err
	}
	return dir.Sync()
}

func createParents(root *os.Root, p *pending) error {
	wanted := map[string]bool{}
	for _, entry := range p.Entries {
		for path := filepath.Dir(entry.Name); path != "."; path = filepath.Dir(path) {
			wanted[path] = true
		}
	}
	names := make([]string, 0, len(wanted))
	for name := range wanted {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		return strings.Count(names[i], "/") < strings.Count(names[j], "/") || (strings.Count(names[i], "/") == strings.Count(names[j], "/") && names[i] < names[j])
	})
	for _, name := range names {
		info, err := root.Lstat(name)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("preserving linked runtime directory: %s", name)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return err
		}
		if err := root.Mkdir(name, 0755); err != nil {
			return err
		}
		info, err = root.Lstat(name)
		if err != nil {
			return err
		}
		p.Directories = append(p.Directories, createdDirectory{name, directoryIdentity(info)})
	}
	return nil
}

func syncPrepared(root *os.Root, source string) error {
	var dirs []string
	err := fs.WalkDir(root.FS(), source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, name)
		} else if entry.Type().IsRegular() {
			f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			return errors.Join(f.Sync(), f.Close())
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		f, err := root.Open(dirs[i])
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

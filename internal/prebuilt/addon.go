package prebuilt

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func lock(ctx context.Context, root *os.Root) (*os.File, error) {
	return namedLock(ctx, root, ".qs-rs-webengine.lock")
}

func namedLock(ctx context.Context, root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("not a regular runtime add-on lock")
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

func parentMatches(runtime *os.Root, parent Part, before directoryID, preparing bool) error {
	active, err := runtime.Readlink("current")
	if !preparing && (err != nil || active != parent.Version) {
		return fmt.Errorf("the add-on requires the active pinned runtime %s; restore its matching runtime or update first", parent.Version)
	}
	info, err := runtime.Lstat(parent.Version)
	if err != nil || directoryIdentity(info) != before {
		return fmt.Errorf("runtime directory changed during add-on installation")
	}
	marker, err := readSmall(runtime, filepath.Join(parent.Version, ".sha256"))
	if err != nil || strings.TrimSpace(string(marker)) != parent.Sha256 {
		return fmt.Errorf("runtime does not match its installed-generation pin")
	}
	qs, err := runtime.Stat(filepath.Join(parent.Version, "bin", "qs"))
	if err != nil || !qs.Mode().IsRegular() || qs.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("the pinned runtime has no executable qs")
	}
	return nil
}

var ErrPackageAddon = errors.New("add-on must be supplied by the runtime package")

func InstallAddon(ctx context.Context, o Options, name string) (changed bool, result error) {
	if o.Disabled || !filepath.IsAbs(o.DataHome) || !filepath.IsAbs(o.Pins) {
		return false, fmt.Errorf("prebuilt runtime add-ons are disabled or their paths are unavailable")
	}
	pins, pinsData, err := ReadManifest(o.Pins)
	if err != nil {
		return false, err
	}
	part, parent, err := pins.addon(name)
	if err != nil {
		return false, err
	}
	home := filepath.Join(o.DataHome, "inir", "runtime")
	version := filepath.Join(home, parent.Version)
	active, err := os.Readlink(filepath.Join(home, "current"))
	if !o.Preparing && (err != nil || active != parent.Version) {
		return false, fmt.Errorf("the add-on requires the active pinned runtime %s; restore its matching runtime or update first", parent.Version)
	}
	root, err := os.OpenRoot(version)
	if err != nil {
		return false, err
	}
	defer root.Close()
	info, err := os.Lstat(version)
	if err != nil {
		return false, err
	}
	if !info.IsDir() || o.Store != "" {
		parentMarker, parentErr := readSmall(root, ".sha256")
		marker, markerErr := readSmall(root, ".qs-rs-webengine.sha256")
		qs, qsErr := root.Stat("bin/qs")
		if parentErr == nil && markerErr == nil && qsErr == nil && qs.Mode().IsRegular() && qs.Mode().Perm()&0111 != 0 &&
			strings.TrimSpace(string(parentMarker)) == parent.Sha256 && strings.TrimSpace(string(marker)) == part.Sha256 && filesPresent(root, name) {
			return false, nil
		}
		return false, fmt.Errorf("%w: WebEngine is unavailable; preserving its files", ErrPackageAddon)
	}
	runtime, err := os.OpenRoot(home)
	if err != nil {
		return false, err
	}
	defer runtime.Close()
	location, err := runtime.Stat(".")
	if err != nil {
		return false, err
	}
	dir, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, fmt.Errorf("runtime directory changed while opening")
	}
	before := directoryIdentity(opened)
	lease, err := lock(ctx, root)
	if err != nil {
		return false, err
	}
	defer lease.Close()
	if err := recoverPending(root, dir); err != nil {
		return false, err
	}
	guard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := samePins(o.Pins, pinsData); err != nil {
			return err
		}
		now, err := os.Stat(home)
		if err != nil || !os.SameFile(now, location) {
			return fmt.Errorf("runtime location changed during add-on installation")
		}
		return parentMatches(runtime, parent, before, o.Preparing)
	}
	if err := guard(); err != nil {
		return false, err
	}
	marker, markerErr := readSmall(root, ".qs-rs-webengine.sha256")
	if markerErr == nil && strings.TrimSpace(string(marker)) == part.Sha256 && filesPresent(root, name) {
		return false, guard()
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false, err
	}
	temp := fmt.Sprintf(".qs-rs-webengine-%x", nonce)
	if err := root.Mkdir(temp, 0700); err != nil {
		return false, err
	}
	p := pending{Temp: temp, Version: parent.Version, ParentSHA: parent.Sha256, AddonSHA: part.Sha256, Parent: before}
	journal, err := writeJournal(root, p, nil)
	if err != nil {
		root.RemoveAll(temp)
		return false, err
	}
	defer func() {
		if err := recoverPending(root, dir); err != nil {
			result = errors.Join(result, err)
		}
	}()
	if err := dir.Sync(); err != nil {
		return false, err
	}
	raw, err := o.addonURL(ctx, pins, name, part, parent)
	if err != nil {
		return false, err
	}
	if o.Out != nil {
		fmt.Fprintf(o.Out, "Preparing %s for runtime %s\n", name, parent.Version)
	}
	archive := filepath.Join(temp, "archive.tar.gz")
	if err := download(ctx, root, raw, archive, part.Sha256); err != nil {
		return false, err
	}
	if err := guard(); err != nil {
		return false, err
	}
	unpacked := filepath.Join(temp, "unpacked")
	if err := root.Mkdir(unpacked, 0700); err != nil {
		return false, err
	}
	entries, err := unpack(ctx, root, archive, unpacked)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		prepared, err := preparePublication(ctx, root, temp, entry.name)
		if err != nil {
			return false, err
		}
		p.Entries = append(p.Entries, prepared)
	}
	markerName := ".qs-rs-webengine.sha256"
	if err := root.WriteFile(filepath.Join(unpacked, markerName), []byte(part.Sha256+"\n"), 0644); err != nil {
		return false, err
	}
	p.Marker, err = preparePublication(ctx, root, temp, markerName)
	if err != nil {
		return false, err
	}
	if err := root.WriteFile(filepath.Join(temp, "marker-pending"), []byte("pending:"+temp+"\n"), 0644); err != nil {
		return false, err
	}
	p.Marker.Pending, err = inspect(root, filepath.Join(temp, "marker-pending"))
	if err != nil {
		return false, err
	}
	if err := syncPrepared(root, temp); err != nil {
		return false, err
	}
	if err := guard(); err != nil {
		return false, err
	}
	if err := createParents(root, &p); err != nil {
		return false, err
	}
	p.Started = true
	journal, err = writeJournal(root, p, journal)
	if err != nil {
		return false, err
	}
	if err := dir.Sync(); err != nil {
		return false, err
	}
	if err := publishPending(root, p); err != nil {
		return false, err
	}
	for _, entry := range p.Entries {
		if err := guard(); err != nil {
			return false, err
		}
		if err := realParents(root, entry.Name); err != nil {
			return false, err
		}
		now, err := inspect(root, entry.Name)
		if err != nil || !sameEntry(now, entry.Before) {
			return false, fmt.Errorf("runtime file changed during add-on installation: %s", entry.Name)
		}
		source := filepath.Join(unpacked, entry.Name)
		if entry.Before.Inode == 0 {
			err = root.Link(source, entry.Name)
		} else {
			err = root.Rename(source, entry.Name)
		}
		if err != nil {
			return false, err
		}
	}
	if err := guard(); err != nil {
		return false, err
	}
	currentMarker, err := inspect(root, markerName)
	if err != nil || !sameEntry(currentMarker, p.Marker.Pending) {
		return false, fmt.Errorf("runtime add-on marker changed during installation")
	}
	if err := root.Rename(filepath.Join(unpacked, markerName), markerName); err != nil {
		return false, err
	}
	if !readyAt(root, p) {
		return false, fmt.Errorf("installed add-on is incomplete")
	}
	if err := guard(); err != nil {
		return false, err
	}
	if err := syncPublished(root, p); err != nil {
		return false, err
	}
	p.Committed = true
	if _, err := writeJournal(root, p, journal); err != nil {
		return false, err
	}
	return true, dir.Sync()
}

func syncPublished(root *os.Root, p pending) error {
	dirs := map[string]bool{".": true}
	for _, entry := range p.Entries {
		for name := filepath.Dir(entry.Name); name != "."; name = filepath.Dir(name) {
			dirs[name] = true
		}
	}
	for name := range dirs {
		dir, err := root.Open(name)
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}

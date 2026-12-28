package prebuilt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/snowarch/inir-cli/internal/events"
)

type Selection struct {
	Name string
	Part
}
type bundleFile struct {
	Hash, Link string
	Mode       os.FileMode
}
type bundleReceipt struct {
	Schema int
	SHA256 string
	Files  map[string]bundleFile
}

const bundleRecord = ".inir-bundle.json"

func Selected(o Options, pins Manifest) ([]Selection, error) {
	if o.Disabled {
		return nil, nil
	}
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	var config map[string]any
	if o.Config != "" {
		data, err := os.ReadFile(o.Config)
		if err == nil {
			_ = json.Unmarshal(data, &config)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	wanted := map[string]bool{}
	for _, name := range strings.Fields(o.Want) {
		wanted[name] = true
	}
	var selected []Selection
	for name, part := range pins.Parts {
		partArch := part.Arch
		if partArch == "" {
			partArch = "x86_64"
		}
		if partArch != arch {
			continue
		}
		if part.With != "" {
			var value any = config
			for _, key := range strings.Split(part.When, ".") {
				object, ok := value.(map[string]any)
				if !ok {
					value = nil
					break
				}
				value = object[key]
			}
			if !wanted[name] && value != true {
				continue
			}
			addon, parent, err := pins.addon(name)
			if err != nil {
				return nil, err
			}
			part = addon
			part.Version = parent.Version
		} else if expectedExecutable(name, part.Dest) == "" {
			return nil, fmt.Errorf("unsupported runtime part %s", name)
		}
		if !validComponent(part.Dest) || !validComponent(part.Version) || part.Version == "current" || !validComponent(part.File) || !checksum.MatchString(part.Sha256) {
			return nil, fmt.Errorf("%s has no valid compatible release pin", name)
		}
		selected = append(selected, Selection{name, part})
	}
	sort.Slice(selected, func(i, j int) bool {
		if (selected[i].With == "") != (selected[j].With == "") {
			return selected[i].With == ""
		}
		return selected[i].Name < selected[j].Name
	})
	seen := map[string]bool{}
	for _, part := range selected {
		if part.With == "" {
			if seen[part.Dest] {
				return nil, fmt.Errorf("multiple runtime parts own %s", part.Dest)
			}
			seen[part.Dest] = true
		}
	}
	return selected, nil
}

func expectedExecutable(name, dest string) string {
	switch {
	case name == "qs-rs" && dest == "runtime":
		return "bin/qs"
	case (name == "inir-accel" || name == "inir-accel-aarch64") && dest == "accel":
		return "inir-accel"
	case name == "inir-files" && dest == "files":
		return "bin/inir-files"
	}
	return ""
}

func bundleFiles(root *os.Root) (map[string]bundleFile, error) {
	files := map[string]bundleFile{}
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if name == ".sha256" || name == bundleRecord {
			return fmt.Errorf("archive attempts to supply a verification record")
		}
		state, err := inspect(root, name)
		if err != nil {
			return err
		}
		files[name] = bundleFile{state.Hash, state.Link, state.Mode}
		return nil
	})
	return files, err
}

func matchesBundle(root *os.Root, receipt bundleReceipt) bool {
	if receipt.Schema != 1 || !checksum.MatchString(receipt.SHA256) || len(receipt.Files) == 0 {
		return false
	}
	for name, want := range receipt.Files {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.ContainsAny(name, "\\\x00\r\n") {
			return false
		}
		got, err := inspect(root, name)
		if err != nil || got.Mode != want.Mode || got.Hash != want.Hash || got.Link != want.Link {
			return false
		}
	}
	return true
}

func bundleReady(root *os.Root, part Selection, packaged bool) bool {
	marker, err := readSmall(root, ".sha256")
	if err != nil || strings.TrimSpace(string(marker)) != part.Sha256 {
		return false
	}
	exe := expectedExecutable(part.Name, part.Dest)
	info, err := root.Stat(exe)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0111 == 0 {
		return false
	}
	if packaged {
		return true
	}
	data, err := readRecord(root, bundleRecord, 16*1024*1024)
	var receipt bundleReceipt
	return err == nil && json.Unmarshal(data, &receipt) == nil && receipt.SHA256 == part.Sha256 && matchesBundle(root, receipt)
}

// Package-owned generations are deliberately links out of the writable data
// home. Resolve only this final link, then confine all reads to its target.
func openGeneration(home *os.Root, dest, version string) (*os.Root, bool, error) {
	info, err := home.Lstat(dest)
	if err != nil || !info.IsDir() {
		return nil, false, fmt.Errorf("preserving linked runtime destination: %s", dest)
	}
	name := filepath.Join(dest, version)
	info, err = home.Lstat(name)
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := home.Readlink(name)
		if err != nil || !filepath.IsAbs(target) {
			return nil, false, fmt.Errorf("invalid package generation link: %s", name)
		}
		root, err := os.OpenRoot(target)
		return root, true, err
	}
	root, err := home.OpenRoot(name)
	return root, false, err
}

func openPrebuiltHome(o Options) (*os.Root, error) {
	if !filepath.IsAbs(o.DataHome) || !filepath.IsAbs(o.Pins) {
		return nil, fmt.Errorf("prebuilt paths must be absolute")
	}
	home := filepath.Join(o.DataHome, "inir")
	if err := os.MkdirAll(home, 0755); err != nil {
		return nil, err
	}
	return os.OpenRoot(home)
}

// Fetch verifies and stages every selected generation. Current links are not
// changed until the base transaction calls Activate after its snapshot/copy.
func Fetch(ctx context.Context, o Options) error {
	if o.Disabled {
		return nil
	}
	pins, pinBytes, err := ReadManifest(o.Pins)
	if err != nil {
		return err
	}
	parts, err := Selected(o, pins)
	if err != nil {
		return err
	}
	home, err := openPrebuiltHome(o)
	if err != nil {
		return err
	}
	defer home.Close()
	lease, err := namedLock(ctx, home, ".prebuilt.lock")
	if err != nil {
		return err
	}
	defer lease.Close()
	if err := recoverLinks(home); err != nil {
		return err
	}
	// Each part has its own folder, so they come at once; an add-on goes over its parent, after it.
	ctx = events.WithMeter(ctx)
	if o.Out != nil {
		o.Out = &sharedWriter{w: o.Out}
	}
	var wg sync.WaitGroup
	staged := make([]error, len(parts))
	for i, part := range parts {
		if part.With != "" {
			continue
		}
		wg.Go(func() {
			staged[i] = stageBundle(context.WithValue(ctx, partKey{}, part.Name), o, pins, pinBytes, home, part)
		})
	}
	wg.Wait()
	if err := errors.Join(staged...); err != nil {
		return err
	}
	for _, part := range parts {
		if part.With != "" {
			if err := samePins(o.Pins, pinBytes); err != nil {
				return err
			}
			prepared := o
			prepared.Preparing = true
			if _, err := InstallAddon(ctx, prepared, part.Name); err != nil {
				if errors.Is(err, ErrPackageAddon) {
					if o.Out != nil {
						fmt.Fprintf(o.Out, "%s is not supplied by this runtime package; enable its package option to use it\n", part.Name)
					}
					continue
				}
				return err
			}
		}
	}
	return samePins(o.Pins, pinBytes)
}

// sharedWriter lets the parts that come at once say so on the same output.
type sharedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *sharedWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}

type stagedBundle struct {
	Version, Temp    string
	Before, Prepared directoryID
}

func recoverBundle(root *os.Root, record string) error {
	data, err := readSmall(root, record)
	if os.IsNotExist(err) {
		return nil
	}
	var p stagedBundle
	if err != nil || json.Unmarshal(data, &p) != nil || !validComponent(p.Version) || p.Version == "current" ||
		!strings.HasPrefix(p.Temp, ".inir-stage-") || filepath.Base(p.Temp) != p.Temp || p.Prepared == (directoryID{}) {
		return fmt.Errorf("invalid staged bundle journal; preserving %s", record)
	}
	current, currentErr := root.Lstat(p.Version)
	temp, tempErr := root.Lstat(filepath.Join(p.Temp, "unpacked"))
	currentID, tempID := directoryIdentity(current), directoryIdentity(temp)
	if currentID == p.Prepared {
		if tempErr == nil && tempID != p.Before {
			return fmt.Errorf("previous generation changed during recovery")
		}
		if tempErr != nil && !os.IsNotExist(tempErr) {
			return tempErr
		}
	} else if (currentErr == nil && currentID == p.Before) || (os.IsNotExist(currentErr) && p.Before == (directoryID{})) {
		if tempErr != nil || tempID != p.Prepared {
			return fmt.Errorf("prepared generation changed during recovery")
		}
	} else {
		return fmt.Errorf("runtime generation changed during recovery; preserving %s", record)
	}
	if err := root.RemoveAll(p.Temp); err != nil {
		return err
	}
	return root.Remove(record)
}

func stageBundle(ctx context.Context, o Options, pins Manifest, pinBytes []byte, home *os.Root, part Selection) (result error) {
	if err := home.MkdirAll(part.Dest, 0755); err != nil {
		return err
	}
	info, err := home.Lstat(part.Dest)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("preserving linked runtime destination: %s", part.Dest)
	}
	root, err := home.OpenRoot(part.Dest)
	if err != nil {
		return err
	}
	defer root.Close()
	record := ".inir-stage-" + part.Version + ".json"
	if err := recoverBundle(root, record); err != nil {
		return err
	}
	before, statErr := root.Lstat(part.Version)
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	guard := func() error {
		if err := samePins(o.Pins, pinBytes); err != nil {
			return err
		}
		currentRoot, err := os.Lstat(root.Name())
		if err != nil || !os.SameFile(info, currentRoot) || !currentRoot.IsDir() {
			return fmt.Errorf("runtime destination changed while preparing")
		}
		now, err := root.Lstat(part.Version)
		if (before == nil && !os.IsNotExist(err)) || (before != nil && (err != nil || !identity(before, now))) {
			return fmt.Errorf("runtime generation changed while preparing")
		}
		return nil
	}
	if o.Store != "" {
		if !filepath.IsAbs(o.Store) {
			return fmt.Errorf("package store must be absolute")
		}
		source := filepath.Join(o.Store, part.Dest, part.Version)
		store, err := os.OpenRoot(source)
		if err != nil {
			return err
		}
		ready := bundleReady(store, part, true)
		store.Close()
		if !ready {
			return fmt.Errorf("package has no verified %s %s", part.Name, part.Version)
		}
		if before != nil && before.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("preserving non-package generation %s", part.Version)
		}
		if target, _ := root.Readlink(part.Version); target == source {
			return nil
		}
		temp, err := nonceName("inir-store")
		if err != nil {
			return err
		}
		if err := root.Symlink(source, temp); err != nil {
			return err
		}
		defer root.Remove(temp)
		if err := guard(); err != nil {
			return err
		}
		return root.Rename(temp, part.Version)
	}
	if before != nil {
		installed, packaged, err := openGeneration(home, part.Dest, part.Version)
		if err != nil {
			return err
		}
		ready := bundleReady(installed, part, packaged)
		installed.Close()
		if ready {
			return nil
		}
		if !before.IsDir() {
			return fmt.Errorf("runtime package must repair %s; preserving its generation", part.Name)
		}
		marker, err := readSmall(root, filepath.Join(part.Version, ".sha256"))
		if err != nil || !checksum.MatchString(strings.TrimSpace(string(marker))) {
			return fmt.Errorf("preserving unowned runtime generation %s", part.Version)
		}
	}
	temp, err := nonceName("inir-stage")
	if err != nil {
		return err
	}
	if err := root.Mkdir(temp, 0700); err != nil {
		return err
	}
	journaled := false
	defer func() {
		if !journaled {
			result = errors.Join(result, root.RemoveAll(temp))
		}
	}()
	raw, err := o.addonURL(ctx, pins, part.Name, part.Part, part.Part)
	if err != nil {
		return err
	}
	if o.Out != nil {
		fmt.Fprintf(o.Out, "Preparing %s %s\n", part.Name, part.Version)
	}
	archive := filepath.Join(temp, "archive")
	if err := download(ctx, root, raw, archive, part.Sha256); err != nil {
		return err
	}
	unpacked := filepath.Join(temp, "unpacked")
	if err := root.Mkdir(unpacked, 0755); err != nil {
		return err
	}
	stage, err := root.OpenRoot(unpacked)
	if err != nil {
		return err
	}
	defer stage.Close()
	if _, err := extractArchive(ctx, filepath.Join(o.DataHome, "inir", part.Dest, archive), stage, 1); err != nil {
		return err
	}
	files, err := bundleFiles(stage)
	if err != nil {
		return err
	}
	receipt := bundleReceipt{1, part.Sha256, files}
	receiptData, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err := stage.WriteFile(bundleRecord, append(receiptData, '\n'), 0644); err != nil {
		return err
	}
	if err := stage.WriteFile(".sha256", []byte(part.Sha256+"\n"), 0644); err != nil {
		return err
	}
	if !bundleReady(stage, part, false) {
		return fmt.Errorf("incomplete %s archive", part.Name)
	}
	if err := syncPrepared(root, unpacked); err != nil {
		return err
	}
	if before != nil {
		installed, err := root.OpenRoot(part.Version)
		if err != nil {
			return err
		}
		same := matchesBundle(installed, receipt)
		installed.Close()
		if same {
			if err := guard(); err != nil {
				return err
			}
			if err := writeRecord(filepath.Join(o.DataHome, "inir", part.Dest, part.Version, bundleRecord), append(receiptData, '\n'), 0644); err != nil {
				return err
			}
			return writeRecord(filepath.Join(o.DataHome, "inir", part.Dest, part.Version, ".sha256"), []byte(part.Sha256+"\n"), 0644)
		}
		active, _ := root.Readlink("current")
		if active == part.Version || active == filepath.Join(o.DataHome, "inir", part.Dest, part.Version) {
			return fmt.Errorf("active %s %s is damaged; preserve the running generation and restore a snapshot or stage a different version", part.Name, part.Version)
		}
	}
	if err := guard(); err != nil {
		return err
	}
	prepared, err := root.Stat(unpacked)
	if err != nil {
		return err
	}
	pending := stagedBundle{part.Version, temp, directoryIdentity(before), directoryIdentity(prepared)}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := writeRecord(filepath.Join(o.DataHome, "inir", part.Dest, record), data, 0600); err != nil {
		return err
	}
	journaled = true
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	flags := uint(unix.RENAME_NOREPLACE)
	if before != nil {
		flags = unix.RENAME_EXCHANGE
	}
	if err := unix.Renameat2(int(dir.Fd()), unpacked, int(dir.Fd()), part.Version, flags); err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	return recoverBundle(root, record)
}

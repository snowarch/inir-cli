package payload

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"
)

type entry struct {
	name string
	info fs.FileInfo
	link string
}

func (t *Tree) scan(ctx context.Context, links map[string]string) ([]entry, error) {
	entries := make(map[string]entry)
	add := func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !relative(name) {
			return fmt.Errorf("runtime path cannot be represented in the manifest: %q", name)
		}
		info, err := t.root.Lstat(name)
		if err != nil {
			return err
		}
		e := entry{name: name, info: info}
		if info.Mode()&os.ModeSymlink != 0 {
			if e.link, err = t.root.Readlink(name); err != nil {
				return err
			}
			if expected, ok := links[name]; ok {
				if e.link != expected {
					return fmt.Errorf("installed plugin link changed meanwhile: %s", name)
				}
				return nil
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported runtime file type: %s", name)
		}
		entries[name] = e
		return nil
	}
	for _, name := range t.files {
		if t.rules.excludes(name, false) {
			return nil, fmt.Errorf("excluded root manifest entry: %s", name)
		}
		if err := add(name); err != nil {
			return nil, err
		}
		if info, err := t.root.Stat(name); err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("missing or unsafe runtime file: %s", name)
		}
	}
	root, err := t.root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := root.ReadDir(-1)
	err = errors.Join(err, root.Close())
	if err != nil {
		return nil, err
	}
	for _, item := range names {
		name := item.Name()
		if !strings.HasSuffix(name, ".qml") || t.rules.excludes(name, false) {
			continue
		}
		info, err := t.root.Stat(name)
		if err != nil {
			return nil, fmt.Errorf("unsafe root QML file %s: %w", name, err)
		}
		if info.Mode().IsRegular() {
			if err := add(name); err != nil {
				return nil, err
			}
		}
	}
	for _, dir := range t.dirs {
		info, err := t.root.Lstat(dir)
		if t.rules.excludes(dir, false) || err != nil || !info.IsDir() {
			return nil, fmt.Errorf("invalid runtime directory: %s", dir)
		}
		if err := fs.WalkDir(t.root.FS(), dir, func(name string, item fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if t.rules.excludes(name, false) {
				if item.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return add(name)
		}); err != nil {
			return nil, err
		}
	}
	for _, e := range entries {
		if e.link != "" {
			if err := t.checkLink(e.name, entries); err != nil {
				return nil, err
			}
		}
	}
	for name, expected := range links {
		if actual, err := t.root.Readlink(name); err != nil || actual != expected {
			return nil, fmt.Errorf("installed plugin link changed meanwhile: %s", name)
		}
	}
	if err := t.unchanged(); err != nil {
		return nil, err
	}
	out := make([]entry, 0, len(entries))
	for _, e := range entries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

func (t *Tree) checkLink(name string, entries map[string]entry) error {
	var resolved []string
	pending := strings.Split(name, "/")
	count := 0
	for len(pending) != 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return fmt.Errorf("escaping runtime symlink: %s", name)
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		rel := strings.Join(append(slices.Clone(resolved), part), "/")
		e, ok := entries[rel]
		if !ok {
			return fmt.Errorf("runtime symlink %s references an unshipped path: %s", name, rel)
		}
		if e.info.Mode()&os.ModeSymlink != 0 {
			count++
			if count > 40 || path.IsAbs(e.link) {
				return fmt.Errorf("absolute or cyclic runtime symlink: %s", name)
			}
			pending = append(strings.Split(e.link, "/"), pending...)
			continue
		}
		if len(pending) != 0 && !e.info.IsDir() {
			return fmt.Errorf("runtime symlink crosses a file: %s", name)
		}
		resolved = append(resolved, part)
	}
	if len(resolved) == 0 {
		return fmt.Errorf("runtime symlink targets the payload root: %s", name)
	}
	return nil
}

func sameEntry(a, b fs.FileInfo) bool {
	if !os.SameFile(a, b) || a.Mode() != b.Mode() {
		return false
	}
	if a.IsDir() {
		return true
	}
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	old, oldOK := a.Sys().(*syscall.Stat_t)
	current, currentOK := b.Sys().(*syscall.Stat_t)
	return !oldOK || !currentOK || old.Ctim == current.Ctim
}

func (t *Tree) verify(ctx context.Context, before []entry, links map[string]string) error {
	after, err := t.scan(ctx, links)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(before, after, func(a, b entry) bool {
		return a.name == b.name && a.link == b.link && sameEntry(a.info, b.info)
	}) {
		return errors.New("runtime payload changed meanwhile; retry with an unchanged source")
	}
	return nil
}

func (t *Tree) Manifest(ctx context.Context, links map[string]string) ([]byte, error) {
	entries, err := t.scan(ctx, links)
	if err != nil {
		return nil, err
	}
	return t.manifest(ctx, entries, links)
}

// Hash a regular file through the payload root. A caller may seed the
// digest with a Git blob header when comparing an older checksum-less row.
func digestFile(root *os.Root, name string, info fs.FileInfo, sum hash.Hash) (string, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	opened, statErr := f.Stat()
	if statErr != nil || !sameEntry(info, opened) {
		f.Close()
		return "", fmt.Errorf("runtime file changed before hashing: %s", name)
	}
	_, readErr := io.Copy(sum, f)
	after, statErr := f.Stat()
	if err := errors.Join(readErr, statErr, f.Close()); err != nil {
		return "", err
	}
	if !sameEntry(info, after) {
		return "", fmt.Errorf("runtime file changed while hashing: %s", name)
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func (t *Tree) manifest(ctx context.Context, entries []entry, links map[string]string) ([]byte, error) {
	var out bytes.Buffer
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.info.IsDir() {
			continue
		}
		hash := ""
		if codeFile(e.name) {
			info, err := t.root.Stat(e.name)
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				if hash, err = digestFile(t.root, e.name, info, sha256.New()); err != nil {
					return nil, err
				}
			}
		}
		fmt.Fprintf(&out, "%s:%s\n", e.name, hash)
	}
	if err := t.verify(ctx, entries, links); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (t *Tree) CreateManifest(ctx context.Context, links map[string]string, commit string, installed func() bool) error {
	if !installed() {
		return errors.New("runtime identity changed meanwhile")
	}
	if info, err := t.root.Stat("shell.qml"); err != nil || !info.Mode().IsRegular() {
		return errors.New("installed runtime shell.qml is missing")
	}
	entries, err := t.scan(ctx, links)
	if err != nil {
		return err
	}
	data, err := t.manifest(ctx, entries, links)
	if err != nil {
		return err
	}
	return publishManifest(t.root, ".inir-manifest", commit, data, false, func() error {
		if err := t.verify(ctx, entries, links); err != nil {
			return err
		}
		if !installed() {
			return errors.New("runtime identity changed meanwhile")
		}
		return nil
	})
}

func readManifest(root *os.Root, name string) ([]byte, fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	const limit = 16 * 1024 * 1024
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, fmt.Errorf("invalid installed manifest: %s", name)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameEntry(info, opened) {
		return nil, nil, errors.New("installed manifest changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	after, statErr := root.Lstat(name)
	if err != nil || len(data) > limit || statErr != nil || !sameEntry(info, after) {
		return nil, nil, errors.New("installed manifest changed while reading")
	}
	return data, info, nil
}

func publishManifest(root *os.Root, target, commit string, data []byte, replace bool, validate func() error) error {
	if strings.ContainsAny(commit, "\x00\n\r") {
		return errors.New("invalid installed runtime commit")
	}
	before, info, err := readManifest(root, target)
	if err != nil {
		return err
	}
	if info != nil && !replace {
		return os.ErrExist
	}
	unchanged := func() error {
		current, after, err := readManifest(root, target)
		if err != nil || (info == nil) != (after == nil) ||
			info != nil && (!sameEntry(info, after) || !bytes.Equal(before, current)) {
			return errors.New("installed manifest changed meanwhile")
		}
		return nil
	}
	if info != nil {
		lines := bytes.SplitN(before, []byte("\n"), 4)
		if len(lines) == 4 && string(lines[0]) == "# inir-manifest v2" &&
			bytes.HasPrefix(lines[1], []byte("# generated: ")) &&
			string(lines[2]) == "# commit: "+commit && bytes.Equal(lines[3], data) {
			if err := validate(); err != nil {
				return err
			}
			return unchanged()
		}
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := fmt.Sprintf(".inir-manifest.%x", suffix)
	mode := os.FileMode(0o644)
	if info != nil {
		mode = info.Mode().Perm()
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	_, err = fmt.Fprintf(f, "# inir-manifest v2\n# generated: %s\n# commit: %s\n", time.Now().Format(time.RFC3339), commit)
	if err == nil {
		_, err = f.Write(data)
	}
	err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := validate(); err != nil {
		return err
	}
	if err := unchanged(); err != nil {
		return err
	}
	if info == nil {
		err = root.Link(name, target)
	} else {
		err = root.Rename(name, target)
	}
	if err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

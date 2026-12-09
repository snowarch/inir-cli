package payload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func (t *Tree) maintenanceTarget(target string) (*os.Root, func() error, error) {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return nil, nil, errors.New("invalid installed runtime path")
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, nil, err
	}
	if real != t.name {
		_, separate, err := t.separate(target)
		if err != nil || !separate {
			return nil, nil, errors.New("installed runtime is not a separate directory")
		}
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.Stat(".")
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return root, func() error {
		current, err := os.Stat(target)
		if err != nil || !os.SameFile(info, current) {
			return errors.New("installed runtime changed meanwhile")
		}
		return nil
	}, nil
}

func (t *Tree) WriteInstalledManifest(ctx context.Context, file string) error {
	name := filepath.Base(file)
	if name != ".inir-manifest" && name != ".inir-manifest.new" {
		return errors.New("invalid installed manifest filename")
	}
	root, validate, err := t.maintenanceTarget(filepath.Dir(file))
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := t.scan(ctx, nil)
	if err != nil {
		return err
	}
	return t.writeInstalledManifest(ctx, root, name, entries, validate)
}

func (t *Tree) writeInstalledManifest(ctx context.Context, root *os.Root, name string, entries []entry, validate func() error) error {
	data, err := t.manifest(ctx, entries, nil)
	if err != nil {
		return err
	}
	commit := "unknown"
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := exec.CommandContext(wait, "git", "-C", t.name, "rev-parse", "--short", "HEAD").Output()
	cancel()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		commit = strings.TrimSpace(string(out))
	}
	return publishManifest(root, name, commit, data, true, func() error {
		if err := t.verify(ctx, entries, nil); err != nil {
			return err
		}
		return validate()
	})
}

func payloadPaths(entries []entry) map[string]bool {
	want := map[string]bool{}
	for _, e := range entries {
		if !e.info.IsDir() {
			want[e.name] = true
		}
	}
	return want
}

func manifestPaths(data []byte, entries []entry) (map[string]bool, error) {
	want := payloadPaths(entries)
	seen := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		if !relative(name) || !want[name] || seen[name] {
			return nil, fmt.Errorf("manifest does not match the source payload: %q", name)
		}
		seen[name] = true
	}
	if len(seen) != len(want) {
		return nil, errors.New("installed manifest is incomplete or stale")
	}
	return seen, nil
}

func (t *Tree) orphanEntries(ctx context.Context, root *os.Root, paths map[string]bool) ([]entry, error) {
	var result []entry
	add := func(name string, info fs.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !info.Mode().IsRegular() || paths[name] || t.rules.excludes(name, true) {
			return nil
		}
		if !relative(name) {
			return fmt.Errorf("unsafe installed runtime path: %q", name)
		}
		result = append(result, entry{name: name, info: info})
		return nil
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	items, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if !strings.HasSuffix(item.Name(), ".qml") && !slices.Contains(t.files, item.Name()) {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return nil, err
		}
		if err := add(item.Name(), info); err != nil {
			return nil, err
		}
	}
	for _, name := range t.dirs {
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			continue // never walk a linked or non-directory payload root
		}
		if err := fs.WalkDir(root.FS(), name, func(rel string, item fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if t.rules.excludes(rel, true) {
				if item.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if item.Type().IsRegular() {
				info, err := item.Info()
				if err != nil {
					return err
				}
				return add(rel, info)
			}
			return ctx.Err()
		}); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(result, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	return result, nil
}

func noLinkedParents(root *os.Root, name string) error {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("installed directory changed meanwhile: %s", parent)
		}
	}
	return nil
}

func (t *Tree) MaintainOrphans(ctx context.Context, target, manifest string, remove bool, output io.Writer) error {
	if manifest != filepath.Join(target, ".inir-manifest") {
		return errors.New("orphan cleanup requires the installed manifest")
	}
	root, validate, err := t.maintenanceTarget(target)
	if err != nil {
		return err
	}
	defer root.Close()
	data, info, err := readManifest(root, ".inir-manifest")
	if err != nil || info == nil {
		return err
	}
	entries, err := t.scan(ctx, nil)
	if err != nil {
		return err
	}
	paths, err := manifestPaths(data, entries)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	if real == t.name {
		return nil
	}
	orphans, err := t.orphanEntries(ctx, root, paths)
	if err != nil {
		return err
	}
	if err := t.verify(ctx, entries, nil); err != nil {
		return err
	}
	if err := validate(); err != nil {
		return err
	}
	_, after, err := readManifest(root, ".inir-manifest")
	if err != nil || after == nil || !sameEntry(info, after) {
		return errors.New("installed manifest changed during orphan scan")
	}
	if err := checkOrphans(root, orphans); err != nil {
		return err
	}
	return t.applyOrphans(ctx, root, orphans, remove, output)
}

func checkOrphans(root *os.Root, orphans []entry) error {
	for _, orphan := range orphans {
		if err := noLinkedParents(root, orphan.name); err != nil {
			return err
		}
		current, err := root.Lstat(orphan.name)
		if err != nil || !sameEntry(orphan.info, current) {
			return fmt.Errorf("installed orphan changed meanwhile: %s", orphan.name)
		}
	}
	return nil
}

func (t *Tree) applyOrphans(ctx context.Context, root *os.Root, orphans []entry, remove bool, output io.Writer) error {
	for _, orphan := range orphans {
		if remove {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := noLinkedParents(root, orphan.name); err != nil {
				return err
			}
			current, err := root.Lstat(orphan.name)
			if err != nil || !sameEntry(orphan.info, current) {
				return fmt.Errorf("installed orphan changed meanwhile: %s", orphan.name)
			}
			if err := root.Remove(orphan.name); err != nil {
				return err
			}
			for parent := path.Dir(orphan.name); parent != "." &&
				!slices.Contains(t.dirs, parent); parent = path.Dir(parent) {
				if !(strings.HasPrefix(parent, "modules/") || strings.HasPrefix(parent, "services/") || strings.HasPrefix(parent, "scripts/")) {
					break
				}
				if _, err := t.root.Lstat(parent); !os.IsNotExist(err) {
					break // a shipped (possibly empty) directory still belongs
				}
				if err := noLinkedParents(root, parent); err != nil {
					return err
				}
				if info, err := root.Lstat(parent); err != nil || !info.IsDir() {
					break
				}
				if err := root.Remove(parent); errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
					break
				} else if err != nil {
					return err
				}
			}
		}
		fmt.Fprintln(output, orphan.name)
	}
	return nil
}

func (t *Tree) ReconcileInstalled(ctx context.Context, target string, output io.Writer) error {
	root, validate, err := t.maintenanceTarget(target)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := t.scan(ctx, nil)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	var orphans []entry
	if real != t.name {
		orphans, err = t.orphanEntries(ctx, root, payloadPaths(entries))
		if err != nil {
			return err
		}
	}
	if err := t.writeInstalledManifest(ctx, root, ".inir-manifest", entries, func() error {
		if err := validate(); err != nil {
			return err
		}
		return checkOrphans(root, orphans)
	}); err != nil {
		return err
	}
	if err := validate(); err != nil {
		return err
	}
	return t.applyOrphans(ctx, root, orphans, true, output)
}

func MaintenanceCommand(ctx context.Context, args []string, output, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "modifications" {
		return modificationCommand(ctx, args[1:], output, stderr)
	}
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(output, "runtime-maintenance-v1")
		return 0
	}
	if !(len(args) == 3 && (args[0] == "write" || args[0] == "reconcile") || len(args) == 4 && (args[0] == "orphans" || args[0] == "clean")) {
		fmt.Fprintln(stderr, "runtime-maintenance: expected write SOURCE MANIFEST, reconcile SOURCE TARGET or orphans|clean SOURCE TARGET MANIFEST or modifications TARGET REPO")
		return 2
	}
	t, err := Open(args[1])
	if err == nil {
		defer t.Close()
		if args[0] == "write" {
			err = t.WriteInstalledManifest(ctx, args[2])
		} else if args[0] == "reconcile" {
			err = t.ReconcileInstalled(ctx, args[2], output)
		} else {
			err = t.MaintainOrphans(ctx, args[2], args[3], args[0] == "clean", output)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "runtime-maintenance:", err)
		return 1
	}
	return 0
}

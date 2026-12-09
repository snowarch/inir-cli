package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

type checkpoint struct {
	Schema         int               `json:"schema"`
	Registry       bool              `json:"registry"`
	RegistryDigest string            `json:"registryDigest,omitempty"`
	Items          map[string]string `json:"items"`
}

// treeDigest includes names, modes and exact file content. Managed package trees
// contain only regular files and directories; never follow an unowned link.
func treeDigest(root string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fail(ExitIntegrity, "unsupported file in managed package: %s", path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%d:%s:%o:", len(rel), rel, info.Mode())
		if info.IsDir() {
			return nil
		}
		fmt.Fprintf(hash, "%d:", info.Size())
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		n, err := io.Copy(hash, f)
		if err == nil && n != info.Size() {
			return fail(ExitIntegrity, "package changed during backup: %s", path)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyPackage(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		at := filepath.Join(dst, rel)
		st, err := d.Info()
		if err != nil {
			return err
		}
		if st.IsDir() {
			if err := os.Mkdir(at, st.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(at, st.Mode().Perm())
		}
		if !st.Mode().IsRegular() {
			return fail(ExitIntegrity, "unsupported file in managed package: %s", path)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(at, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Chmod(st.Mode().Perm()), out.Close())
	})
}

func checkpointIDs(records map[string]Record) []string {
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Checkpoint saves only the Hub-managed payload and exact registry, under the
// same lock as installs. The destination becomes visible only when complete.
func (e *Env) Checkpoint(dest string) error {
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return err
	}
	if exists(dest) {
		return fail(ExitConflict, "Hub checkpoint already exists: %s", dest)
	}
	records, err := e.loadRecords()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".hub-checkpoint-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	m := checkpoint{Schema: 1, Items: map[string]string{}}
	if b, err := os.ReadFile(filepath.Join(e.State, "installed.json")); err == nil {
		m.Registry = true
		m.RegistryDigest = packageDigest(b)
		if err = writeAtomic(filepath.Join(tmp, "installed.json"), b); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, id := range checkpointIDs(records) {
		r := records[id]
		src := e.target(r.Kind, id)
		dst := filepath.Join(tmp, id)
		if err = copyPackage(src, dst); err != nil {
			return fmt.Errorf("checkpoint %s: %w", id, err)
		}
		before, err := treeDigest(src)
		if err != nil {
			return err
		}
		after, err := treeDigest(dst)
		if err != nil {
			return err
		}
		if before != after {
			return fail(ExitIntegrity, "%s changed during checkpoint", id)
		}
		m.Items[id] = after
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err = writeAtomic(filepath.Join(tmp, "checkpoint.json"), data); err != nil {
		return err
	}
	if err = os.Rename(tmp, dest); err != nil {
		return err
	}
	return e.markRegistry()
}

func readCheckpoint(src string) (checkpoint, map[string]Record, []byte, error) {
	var m checkpoint
	b, err := os.ReadFile(filepath.Join(src, "checkpoint.json"))
	if err != nil {
		return m, nil, nil, err
	}
	if json.Unmarshal(b, &m) != nil || m.Schema != 1 || m.Items == nil {
		return m, nil, nil, fail(ExitIntegrity, "unreadable Hub checkpoint")
	}
	p := filepath.Join(src, "installed.json")
	records, err := loadRecordsFile(p)
	if err != nil {
		return m, nil, nil, err
	}
	var registry []byte
	if m.Registry {
		registry, err = os.ReadFile(p)
		if err != nil || packageDigest(registry) != m.RegistryDigest {
			return m, nil, nil, fail(ExitIntegrity, "checkpoint registry checksum mismatch")
		}
	} else if exists(p) {
		return m, nil, nil, fail(ExitIntegrity, "unexpected checkpoint registry")
	}
	if len(records) != len(m.Items) {
		return m, nil, nil, fail(ExitIntegrity, "checkpoint package list disagrees with registry")
	}
	for _, id := range checkpointIDs(records) {
		digest, err := treeDigest(filepath.Join(src, id))
		if err != nil || m.Items[id] != digest {
			return m, nil, nil, fail(ExitIntegrity, "checkpoint package %s is missing or corrupt", id)
		}
	}
	return m, records, registry, nil
}

// ValidateCheckpoint is the read-only rollback preflight. RestoreCheckpoint
// repeats these checks under the transaction lock before changing the registry.
func (e *Env) ValidateCheckpoint(src string) error {
	if err := e.checkExpectedRegistry(); err != nil {
		return err
	}
	_, _, _, err := readCheckpoint(src)
	return err
}

// RestoreCheckpoint restores all managed kinds, including newly installed items
// absent from the checkpoint. It does not touch user settings or untracked items.
func (e *Env) RestoreCheckpoint(src string) error {
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return err
	}
	m, want, registry, err := readCheckpoint(src)
	if err != nil {
		return err
	}
	records, err := e.loadRecords()
	if err != nil {
		return err
	}
	union := map[string]Record{}
	for id, r := range records {
		union[id] = r
	}
	for id, r := range want {
		if old, ok := union[id]; ok && old.Kind != r.Kind {
			return fail(ExitIntegrity, "%s changed kind since checkpoint", id)
		}
		union[id] = r
	}
	var entries []transaction
	defer func() {
		e.cleanupStaged(entries)
	}()
	for _, id := range checkpointIDs(union) {
		before, after := recordAt(records, id), recordAt(want, id)
		kind, _ := KindOf(union[id].Kind)
		target := e.target(kind.Name, id)
		if sameRecord(before, after) {
			// An identical record need not be replaced. Refuse a modified or missing
			// package rather than overwrite changes unrelated to the update.
			digest, err := treeDigest(target)
			if err != nil || digest != m.Items[id] {
				return fail(ExitConflict, "%s changed outside the checkpointed update; preserved", id)
			}
			continue
		}
		if err = os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(filepath.Dir(target), ".hub-"+id+"-")
		if err != nil {
			return err
		}
		tx, err := e.describeTransaction(id, kind, tmp, records, after)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
		entries = append(entries, tx)
		if after != nil {
			if err = os.Mkdir(filepath.Join(tmp, "item"), 0o755); err != nil {
				return err
			}
			dst := tx.staging()
			if dst == filepath.Join(tmp, "item") {
				if err = os.Remove(dst); err != nil {
					return err
				}
			}
			if err = copyPackage(filepath.Join(src, id), dst); err != nil {
				return err
			}
			digest, err := treeDigest(dst)
			if err != nil || digest != m.Items[id] {
				return fail(ExitIntegrity, "checkpoint copy failed validation: %s", id)
			}
		}
	}
	persist := func(map[string]Record) error {
		path := filepath.Join(e.State, "installed.json")
		if m.Registry {
			return writeAtomic(path, registry)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if len(entries) == 0 {
		if err := persist(records); err != nil {
			return err
		}
		return e.markRegistry()
	}
	if err = e.applyBatch(entries, records, persist); err != nil {
		return err
	}
	e.refreshShellFiles()
	return e.markRegistry()
}

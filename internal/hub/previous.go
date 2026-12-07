package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type previousEntry struct {
	Transaction transaction `json:"transaction"`
	Digest      string      `json:"digest"`
}

type previousBatch struct {
	Schema  int             `json:"schema"`
	Base    string          `json:"base"`
	Entries []previousEntry `json:"entries"`
}

func (e *Env) previousPath() string { return filepath.Join(e.State, "previous-update.json") }

func (e *Env) previous() (previousBatch, error) {
	var p previousBatch
	b, err := os.ReadFile(e.previousPath())
	if err != nil {
		return p, err
	}
	if json.Unmarshal(b, &p) != nil || p.Schema != 1 || len(p.Entries) == 0 {
		return p, fail(ExitIntegrity, "invalid previous Hub update; files preserved")
	}
	return p, nil
}

func (e *Env) validRetained(t transaction) bool {
	k, ok := KindOf(t.Kind)
	if !ok || !validID(k, t.ID) || (k.Plugin && slices.Contains(baseModules, t.ID)) {
		return false
	}
	if t.Target != e.target(t.Kind, t.ID) || filepath.Dir(t.Temp) != filepath.Dir(t.Target) || !strings.HasPrefix(filepath.Base(t.Temp), ".hub-"+t.ID+"-") {
		return false
	}
	info, err := os.Lstat(t.Temp)
	return err == nil && info.IsDir()
}

// Keep the immediately previous installed copy of each replaced item, as it was
// on disk. This reuses the same-filesystem transaction backup without another copy.
// Fresh installs and relinks do not displace a previous update.
func (e *Env) retainPrevious(entries []transaction) error {
	next := previousBatch{Schema: 1}
	for _, t := range entries {
		if !t.Retain || t.RelinkOnly || !t.HadTarget || t.Before == nil || t.After == nil {
			continue
		}
		if next.Base == "" {
			next.Base = t.Base
		}
		if next.Base == "" || next.Base != t.Base {
			return fail(ExitIntegrity, "previous Hub batch has inconsistent base identity")
		}
		digest, err := treeDigest(filepath.Join(t.Temp, "old"))
		if err != nil {
			return err
		}
		next.Entries = append(next.Entries, previousEntry{Transaction: t, Digest: digest})
	}
	if len(next.Entries) == 0 {
		return nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(e.previousPath()); err == nil && string(old) == string(data) {
		return nil
	}
	old, err := e.previous()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Do not destroy an unrecognised backup.
		return err
	}
	if err = writeAtomic(e.previousPath(), data); err != nil {
		return err
	}
	for _, entry := range old.Entries {
		t := entry.Transaction
		if e.validRetained(t) {
			if err = os.RemoveAll(t.Temp); err != nil {
				fmt.Fprintf(os.Stderr, "inir hub: previous copy retained at %s: %v\n", t.Temp, err)
			}
		}
	}
	return nil
}

func (e *Env) cleanupStaged(entries []transaction) {
	if exists(e.batchPath()) {
		return
	}
	keep := map[string]bool{}
	p, err := e.previous()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	for _, entry := range p.Entries {
		keep[entry.Transaction.Temp] = true
	}
	for _, t := range entries {
		if !keep[t.Temp] && e.validRetained(t) {
			if err = os.RemoveAll(t.Temp); err != nil {
				fmt.Fprintf(os.Stderr, "inir hub: staging retained at %s: %v\n", t.Temp, err)
			}
		}
	}
}

// UndoPrevious restores the most recent group of replaced packages, only if
// none of those installed records has since changed and the base is the same.
// Unrelated installed items and user settings are left alone.
func (e *Env) UndoPrevious() ([]Result, error) {
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, err := e.previous()
	if err != nil {
		return nil, err
	}
	if p.Base != e.Version {
		return nil, fail(ExitIncompatible, "previous Hub update belongs to iNiR %s; use the base snapshot instead", p.Base)
	}
	records, err := e.loadRecords()
	if err != nil {
		return nil, err
	}
	// Honour any moderation information already known; rollback never requires a download.
	e.Catalogue(Cached)
	seen := map[string]bool{}
	for _, entry := range p.Entries {
		t := entry.Transaction
		if seen[t.ID] || !e.validRetained(t) || t.Before == nil || t.After == nil || !t.HadTarget || t.RelinkOnly ||
			t.Before.Kind != t.Kind || t.After.Kind != t.Kind || !semverRE.MatchString(t.Before.Version) ||
			!sameRecord(recordAt(records, t.ID), t.After) {
			return nil, fail(ExitConflict, "previous Hub update is no longer the installed generation; preserved")
		}
		seen[t.ID] = true
		if why := e.pulledFor(t.Before.Source, t.ID, t.Before.Version); why != "" {
			return nil, fail(ExitPulled, "%s %s was withdrawn: %s", t.ID, t.Before.Version, why)
		}
		digest, err := treeDigest(filepath.Join(t.Temp, "old"))
		if err != nil || digest != entry.Digest {
			return nil, fail(ExitIntegrity, "previous copy of %s is missing or damaged", t.ID)
		}
	}
	for _, entry := range p.Entries {
		for _, id := range entry.Transaction.Before.Requires {
			if !e.builtIn(id) {
				return nil, fail(ExitIntegrity, "previous %s needs missing dependency %s", entry.Transaction.ID, id)
			}
		}
	}
	var staged []transaction
	var results []Result
	defer func() { e.cleanupStaged(staged) }()
	for _, entry := range p.Entries {
		old := entry.Transaction
		kind, _ := KindOf(old.Kind)
		tmp, err := os.MkdirTemp(filepath.Dir(old.Target), ".hub-"+old.ID+"-")
		if err != nil {
			return nil, err
		}
		t, err := e.describeTransaction(old.ID, kind, tmp, records, old.Before)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return nil, err
		}
		staged = append(staged, t)
		if t.staging() != filepath.Join(tmp, "item") {
			if err = os.Mkdir(filepath.Join(tmp, "item"), 0o755); err != nil {
				return nil, err
			}
		}
		if err = copyPackage(filepath.Join(old.Temp, "old"), t.staging()); err != nil {
			return nil, err
		}
		digest, err := treeDigest(t.staging())
		if err != nil || digest != entry.Digest {
			return nil, fail(ExitIntegrity, "previous copy could not be staged: %s", t.ID)
		}
		results = append(results, Result{ID: t.ID, Kind: t.Kind, Version: t.After.Version, Changed: true, From: t.Before.Version, Path: t.Target})
	}
	if err = e.applyBatch(staged, records, e.saveRecords); err != nil {
		return nil, err
	}
	e.refreshShellFiles()
	if err = e.markRegistry(); err != nil {
		return results, err
	}
	return results, nil
}

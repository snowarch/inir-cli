package hub

import (
	"encoding/json"
	"errors"
	"os"
)

func (e *Env) batchPath() string { return e.transactionPath() }

// One atomic registry write is the commit point for all staged package replacements.
// The journal survives process interruption; recovery sees either every old record
// or every new record, never treats a partial registry as success.
func (e *Env) applyBatch(entries []transaction, records map[string]Record, persist func(map[string]Record) error) (err error) {
	if len(entries) == 0 {
		return nil
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	for _, t := range entries {
		if err = e.validateTransaction(t); err != nil {
			return err
		}
	}
	if err = writeAtomic(e.batchPath(), data); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.recoverBatch()) }()
	for _, t := range entries {
		if err = e.applyFiles(t, records); err != nil {
			return err
		}
	}
	return persist(records)
}

func (e *Env) recoverBatch() error {
	b, err := os.ReadFile(e.batchPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var entries []transaction
	if json.Unmarshal(b, &entries) != nil || len(entries) == 0 {
		return fail(ExitIntegrity, "Hub batch journal is unreadable; retained for recovery")
	}
	records, err := e.loadRecords()
	if err != nil {
		return err
	}
	before, after := true, true
	seen := map[string]bool{}
	for _, t := range entries {
		if seen[t.ID] {
			return fail(ExitIntegrity, "invalid Hub batch identity; retained for recovery")
		}
		seen[t.ID] = true
		if err = e.validateTransaction(t); err != nil {
			return err
		}
		current := recordAt(records, t.ID)
		before = before && sameRecord(current, t.Before)
		after = after && sameRecord(current, t.After)
	}
	if !before && !after {
		return fail(ExitIntegrity, "Hub batch records disagree; retained for recovery")
	}
	// Reverse dependencies on rollback. Recovery never runs package code.
	linked := false
	for i := len(entries) - 1; i >= 0; i-- {
		linked = linked || entries[i].Link != ""
		if err = e.recoverFiles(entries[i], after); err != nil {
			return err
		}
	}
	if linked {
		e.refreshShellFiles()
	}
	if after {
		if err = e.retainPrevious(entries); err != nil {
			return err
		}
	}
	if err = os.Remove(e.batchPath()); err != nil {
		return err
	}
	e.cleanupStaged(entries)
	return nil
}

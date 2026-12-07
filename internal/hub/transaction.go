package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type transaction struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	Target     string  `json:"target"`
	Temp       string  `json:"temp"`
	Link       string  `json:"link,omitempty"`
	HadTarget  bool    `json:"hadTarget"`
	HadLink    bool    `json:"hadLink"`
	RelinkOnly bool    `json:"relinkOnly,omitempty"`
	Retain     bool    `json:"retain,omitempty"`
	Base       string  `json:"base,omitempty"`
	Before     *Record `json:"before"`
	After      *Record `json:"after"`
}

func (e *Env) transactionPath() string { return filepath.Join(e.State, "pending.json") }

func (e *Env) CheckState() error {
	if exists(e.transactionPath()) {
		unlock, err := e.lock()
		if err != nil {
			return err
		}
		defer unlock()
	}
	_, err := e.loadRecords()
	return err
}

func (t transaction) staging() string {
	if t.Kind == "theme" || t.Kind == "iris-theme" {
		return filepath.Join(t.Temp, "item", "theme.json")
	}
	return filepath.Join(t.Temp, "item")
}

func recordAt(records map[string]Record, id string) *Record {
	if r, ok := records[id]; ok {
		return &r
	}
	return nil
}

func sameRecord(a, b *Record) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

func (e *Env) describeTransaction(id string, kind Kind, temp string, records map[string]Record, after *Record) (transaction, error) {
	t := transaction{ID: id, Kind: kind.Name, Target: e.target(kind.Name, id), Temp: temp, Before: recordAt(records, id), After: after}
	t.HadTarget = exists(t.Target)
	if kind.Plugin && e.Shell != "" {
		t.Link = filepath.Join(e.Shell, "modules", id)
		if dest, err := os.Readlink(t.Link); err == nil && dest == t.Target {
			t.HadLink = true
		} else if after != nil && exists(t.Link) {
			return t, fail(ExitConflict, "%s has a local link or directory; iNiR leaves it alone", id)
		} else if after == nil {
			t.Link = ""
		}
	}
	if t.HadTarget {
		if t.Before == nil {
			return t, fail(ExitConflict, "%s already exists; iNiR leaves it alone", t.Target)
		}
		if st, err := os.Lstat(t.Target); err != nil || st.Mode()&os.ModeSymlink != 0 {
			return t, fail(ExitConflict, "%s is not a managed package path; iNiR leaves it alone", t.Target)
		}
	}
	if sameRecord(t.Before, t.After) {
		return t, fail(ExitIntegrity, "%s: identical transaction records", id)
	}
	return t, nil
}

func (e *Env) beginTransaction(id string, kind Kind, temp string, records map[string]Record, after *Record) (transaction, error) {
	t, err := e.describeTransaction(id, kind, temp, records, after)
	if err != nil {
		return t, err
	}
	data, err := json.Marshal(t)
	if err == nil {
		err = writeAtomic(e.transactionPath(), data)
	}
	return t, err
}

func (e *Env) validateTransaction(t transaction) error {
	kind, ok := KindOf(t.Kind)
	if !ok || !validID(kind, t.ID) || t.Target != e.target(t.Kind, t.ID) || filepath.Dir(t.Temp) != filepath.Dir(t.Target) || !strings.HasPrefix(filepath.Base(t.Temp), ".hub-"+t.ID+"-") {
		return fail(ExitIntegrity, "Hub pending transaction has an invalid path; preserved for recovery")
	}
	if t.Link != "" && (!kind.Plugin || e.Shell == "" || t.Link != filepath.Join(e.Shell, "modules", t.ID)) {
		return fail(ExitIntegrity, "Hub pending transaction refers to another runtime; preserved for recovery")
	}
	if t.RelinkOnly {
		if !kind.Plugin || t.Link == "" || t.HadLink || !t.HadTarget || t.Before == nil || !sameRecord(t.Before, t.After) {
			return fail(ExitIntegrity, "invalid Hub relink journal")
		}
	} else if sameRecord(t.Before, t.After) || (t.HadTarget && t.Before == nil) {
		return fail(ExitIntegrity, "Hub pending transaction has invalid records; preserved for recovery")
	}
	for _, r := range []*Record{t.Before, t.After} {
		if r != nil && (r.Kind != t.Kind || !semverRE.MatchString(r.Version) || !validEpoch(t.ID, r.Kind, r.Version, r.VersionEpoch) || (r.VersionEpoch != 0 && !officialSource(r.Source))) {
			return fail(ExitIntegrity, "Hub pending transaction has invalid identity; preserved for recovery")
		}
	}
	st, err := os.Lstat(t.Temp)
	if err != nil || !st.IsDir() {
		return fail(ExitIntegrity, "Hub pending transaction staging directory is missing: %s", t.Temp)
	}
	return nil
}

func (e *Env) recoverTransaction() error {
	data, err := os.ReadFile(e.transactionPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Older clients reject the batch array as an unreadable single-item journal.
	// Keep it at the same path so a downgrade cannot mutate a pending batch.
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		return e.recoverBatch()
	}
	var t transaction
	if json.Unmarshal(data, &t) != nil {
		return fail(ExitIntegrity, "Hub pending transaction is unreadable; preserved for recovery")
	}
	if err := e.validateTransaction(t); err != nil {
		return err
	}
	records, err := e.loadRecords()
	if err != nil {
		return err
	}
	current := recordAt(records, t.ID)
	committed := sameRecord(current, t.After)
	if !committed && !sameRecord(current, t.Before) {
		return fail(ExitIntegrity, "%s: Hub record changed during a pending transaction; preserved for recovery", t.ID)
	}
	if err := e.recoverFiles(t, committed); err != nil {
		return err
	}
	if t.Link != "" {
		e.refreshShellFiles()
	}
	if err := os.Remove(e.transactionPath()); err != nil {
		return err
	}
	if err := os.RemoveAll(t.Temp); err != nil {
		fmt.Fprintf(os.Stderr, "inir hub: retained transaction files in %s: %v\n", t.Temp, err)
	}
	return nil
}

// recoverFiles is idempotent while the journal and staging directory remain.
func (e *Env) recoverFiles(t transaction, committed bool) error {
	if t.RelinkOnly {
		if !exists(t.Target) {
			return fail(ExitIntegrity, "%s: relink target missing", t.ID)
		}
		if committed {
			if e.linkTaken(t.ID, "modules/"+t.ID) {
				return fail(ExitConflict, "%s: local override prevents recovery", t.ID)
			}
			if err := e.linkManaged(t.ID, "modules/"+t.ID, t.Target); err != nil {
				return err
			}
		} else if dest, err := os.Readlink(t.Link); err == nil && dest == t.Target {
			if err = os.Remove(t.Link); err != nil {
				return err
			}
		}
		return nil
	}
	if committed {
		if exists(t.Target) != (t.After != nil) {
			return fail(ExitIntegrity, "%s: Hub package and record disagree; previous files retained in %s", t.ID, t.Temp)
		}
	} else {
		old := filepath.Join(t.Temp, "old")
		if exists(old) {
			if exists(t.Target) {
				if exists(t.staging()) || t.After == nil {
					return fail(ExitConflict, "%s: unexpected file at package path; previous files retained in %s", t.ID, t.Temp)
				}
				if err := os.Rename(t.Target, filepath.Join(t.Temp, "failed")); err != nil {
					return err
				}
			}
			if err := os.Rename(old, t.Target); err != nil {
				return err
			}
		} else if t.HadTarget && !exists(t.Target) {
			return fail(ExitIntegrity, "%s: previous Hub package could not be recovered", t.ID)
		} else if !t.HadTarget && exists(t.Target) {
			if exists(t.staging()) || t.After == nil {
				return fail(ExitConflict, "%s: unexpected file at package path; pending transaction retained", t.ID)
			}
			if err := os.Rename(t.Target, filepath.Join(t.Temp, "failed")); err != nil {
				return err
			}
		}
		if t.Link != "" {
			dest, err := os.Readlink(t.Link)
			if t.HadLink {
				if errors.Is(err, os.ErrNotExist) {
					if err := os.Symlink(t.Target, t.Link); err != nil {
						return err
					}
				} else if err != nil || dest != t.Target {
					return fail(ExitConflict, "%s: managed link was replaced during recovery", t.ID)
				}
			} else if !t.HadLink && err == nil && dest == t.Target {
				if err := os.Remove(t.Link); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (e *Env) applyTransaction(t transaction, records map[string]Record, persist func(map[string]Record) error) (err error) {
	defer func() {
		if recoveryErr := e.recoverTransaction(); recoveryErr != nil {
			err = errors.Join(err, recoveryErr)
		}
	}()
	if err := e.applyFiles(t, records); err != nil {
		return err
	}
	return persist(records)
}

func (e *Env) applyFiles(t transaction, records map[string]Record) error {
	if t.RelinkOnly {
		if e.linkTaken(t.ID, "modules/"+t.ID) {
			return fail(ExitConflict, "%s: local override prevents relink", t.ID)
		}
		return e.linkManaged(t.ID, "modules/"+t.ID, t.Target)
	}
	if t.HadTarget {
		if err := os.Rename(t.Target, filepath.Join(t.Temp, "old")); err != nil {
			return err
		}
	}
	if t.After != nil {
		if err := os.Rename(t.staging(), t.Target); err != nil {
			return err
		}
		if t.Link != "" {
			if e.linkTaken(t.ID, "modules/"+t.ID) {
				return fail(ExitConflict, "%s has a local override; iNiR leaves it alone", t.ID)
			}
			if err := e.linkManaged(t.ID, "modules/"+t.ID, t.Target); err != nil {
				return err
			}
		}
		records[t.ID] = *t.After
	} else {
		if t.HadLink {
			if dest, err := os.Readlink(t.Link); err == nil && dest == t.Target {
				if err := os.Remove(t.Link); err != nil {
					return err
				}
			}
		}
		delete(records, t.ID)
	}
	return nil
}

func (e *Env) removeItem(id string, record Record, records map[string]Record) error {
	kind, _ := KindOf(record.Kind)
	parent := filepath.Dir(e.target(record.Kind, id))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".hub-"+id+"-")
	if err != nil {
		return err
	}
	defer func() {
		if !exists(e.transactionPath()) {
			os.RemoveAll(tmp)
		}
	}()
	t, err := e.beginTransaction(id, kind, tmp, records, nil)
	if err != nil {
		return err
	}
	return e.applyTransaction(t, records, e.saveRecords)
}

package prebuilt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const linksJournal = ".prebuilt.pending.json"

type linkChange struct{ Dest, Before, After string }
type linkTransaction struct {
	Schema    int
	Changes   []linkChange
	Committed bool
}

func validDestination(dest string) bool {
	return dest == "runtime" || dest == "accel" || dest == "files"
}

func currentLink(home *os.Root, dest string) (string, error) {
	if !validDestination(dest) {
		return "", fmt.Errorf("invalid prebuilt destination %q", dest)
	}
	if info, err := home.Lstat(dest); err == nil && !info.IsDir() {
		return "", fmt.Errorf("preserving linked prebuilt destination %s", dest)
	}
	name := filepath.Join(dest, "current")
	info, err := home.Lstat(name)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", fmt.Errorf("preserving non-link %s", name)
	}
	return home.Readlink(name)
}

func validLink(target string) bool {
	return target == "" || (!strings.ContainsAny(target, "\x00\r\n\t") && (filepath.IsAbs(target) || (validComponent(target) && target != "current")))
}

func validateTarget(home *os.Root, dest, target string) error {
	return validateTargetAt(home.Name(), dest, target)
}

func validateTargetAt(home string, dest, target string) error {
	if !validDestination(dest) || !validLink(target) {
		return fmt.Errorf("invalid runtime link %s -> %s", dest, target)
	}
	if target == "" {
		return nil
	}
	path := target
	if !filepath.IsAbs(path) {
		path = filepath.Join(home, dest, target)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("missing snapshot runtime %s: %w", path, err)
	}
	defer root.Close()
	exe := map[string]string{"runtime": "bin/qs", "accel": "inir-accel", "files": "bin/inir-files"}[dest]
	info, err := root.Stat(exe)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("runtime target lacks an executable %s: %s", exe, path)
	}
	return nil
}

func setLink(home *os.Root, change linkChange) error {
	before, err := currentLink(home, change.Dest)
	if err != nil || before != change.Before {
		return fmt.Errorf("runtime link changed concurrently: %s", change.Dest)
	}
	if change.Before == change.After {
		return nil
	}
	name := filepath.Join(change.Dest, "current")
	if change.After == "" {
		return home.Remove(name)
	}
	if err := home.MkdirAll(change.Dest, 0755); err != nil {
		return err
	}
	temp, err := nonceName("inir-link")
	if err != nil {
		return err
	}
	temp = filepath.Join(change.Dest, temp)
	if err := home.Symlink(change.After, temp); err != nil {
		return err
	}
	defer home.Remove(temp)
	return home.Rename(temp, name)
}

func syncLinks(home *os.Root, changes []linkChange) error {
	for _, change := range changes {
		dir, err := home.Open(change.Dest)
		if os.IsNotExist(err) && change.Before == "" && change.After == "" {
			continue
		}
		if err != nil {
			return err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}

func recoverLinks(home *os.Root) error {
	data, err := readRecord(home, linksJournal, 64*1024)
	if os.IsNotExist(err) {
		return nil
	}
	var tx linkTransaction
	if err != nil || json.Unmarshal(data, &tx) != nil || tx.Schema != 1 || len(tx.Changes) > 3 {
		return fmt.Errorf("invalid prebuilt recovery journal; preserving %s", linksJournal)
	}
	seen := map[string]bool{}
	// Preflight the entire recovery before modifying even the first link.
	for _, change := range tx.Changes {
		if !validDestination(change.Dest) || seen[change.Dest] || !validLink(change.Before) || !validLink(change.After) {
			return fmt.Errorf("invalid prebuilt recovery link")
		}
		seen[change.Dest] = true
		current, err := currentLink(home, change.Dest)
		if err != nil || (current != change.Before && current != change.After) || (tx.Committed && current != change.After) {
			return fmt.Errorf("foreign runtime change during recovery; preserving %s", change.Dest)
		}
	}
	if !tx.Committed {
		for i := len(tx.Changes) - 1; i >= 0; i-- {
			change := tx.Changes[i]
			current, err := currentLink(home, change.Dest)
			if err != nil {
				return err
			}
			if current == change.After {
				if err := setLink(home, linkChange{change.Dest, current, change.Before}); err != nil {
					return err
				}
			}
		}
		if err := syncLinks(home, tx.Changes); err != nil {
			return err
		}
	}
	return home.Remove(linksJournal)
}

func publishLinks(ctx context.Context, home *os.Root, changes []linkChange, guard func() error) (result error) {
	for _, change := range changes {
		if err := validateTarget(home, change.Dest, change.After); err != nil {
			return err
		}
		current, err := currentLink(home, change.Dest)
		if err != nil || current != change.Before {
			return fmt.Errorf("runtime changed before publication")
		}
	}
	tx := linkTransaction{Schema: 1, Changes: changes}
	write := func() error {
		data, err := json.Marshal(tx)
		if err != nil {
			return err
		}
		return writeRecord(filepath.Join(home.Name(), linksJournal), data, 0600)
	}
	if err := guard(); err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, recoverLinks(home)) }()
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := guard(); err != nil {
			return err
		}
		if err := setLink(home, change); err != nil {
			return err
		}
	}
	if err := syncLinks(home, changes); err != nil {
		return err
	}
	if err := guard(); err != nil {
		return err
	}
	tx.Committed = true
	return write()
}

func Activate(ctx context.Context, o Options) error {
	if o.Disabled {
		return nil
	}
	pins, data, err := ReadManifest(o.Pins)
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
	var changes []linkChange
	for _, part := range parts {
		root, packaged, err := openGeneration(home, part.Dest, part.Version)
		if err != nil {
			return err
		}
		if part.With != "" {
			marker, err := readSmall(root, "."+part.Name+".sha256")
			ready := err == nil && strings.TrimSpace(string(marker)) == part.Sha256 && filesPresent(root, part.Name)
			root.Close()
			if !ready {
				if packaged {
					if o.Out != nil {
						fmt.Fprintf(o.Out, "%s is unavailable in the package; preserving the package's runtime\n", part.Name)
					}
					continue
				}
				return fmt.Errorf("requested add-on %s is incomplete", part.Name)
			}
			continue
		}
		ready := bundleReady(root, part, packaged)
		root.Close()
		if !ready {
			return fmt.Errorf("%s %s has not been verified and prepared", part.Name, part.Version)
		}
		before, err := currentLink(home, part.Dest)
		if err != nil {
			return err
		}
		if before != part.Version {
			changes = append(changes, linkChange{part.Dest, before, part.Version})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return publishLinks(ctx, home, changes, func() error { return samePins(o.Pins, data) })
}

func Links(o Options) ([]string, error) {
	pins, _, err := ReadManifest(o.Pins)
	if err != nil {
		return nil, err
	}
	// A snapshot must not capture half of a concurrent multi-component
	// activation. Use the same lease as writers, without creating a data home.
	home, err := os.OpenRoot(filepath.Join(o.DataHome, "inir"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if home != nil {
		defer home.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lease, err := namedLock(ctx, home, ".prebuilt.lock")
		if err != nil {
			return nil, err
		}
		defer lease.Close()
		if _, err := home.Lstat(linksJournal); !os.IsNotExist(err) {
			return nil, fmt.Errorf("recover the runtime transaction before saving snapshot links")
		}
	}
	destinations := map[string]bool{}
	for _, part := range pins.Parts {
		if !validDestination(part.Dest) {
			return nil, fmt.Errorf("unsupported runtime destination %s", part.Dest)
		}
		destinations[part.Dest] = true
	}
	var lines []string
	for dest := range destinations {
		path := filepath.Join(o.DataHome, "inir", dest, "current")
		info, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		target := ""
		if info != nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return nil, fmt.Errorf("preserving non-link %s", path)
			}
			target, err = os.Readlink(path)
			if err != nil || !validLink(target) {
				return nil, fmt.Errorf("invalid current runtime link")
			}
		}
		lines = append(lines, dest+" "+target)
	}
	sort.Strings(lines)
	return lines, nil
}

func RestoreLinks(ctx context.Context, o Options, file string, validateOnly bool) error {
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !filepath.IsAbs(o.DataHome) {
		return fmt.Errorf("prebuilt data home must be absolute")
	}
	if validateOnly {
		// Validation is also used by read-only snapshot diagnostics. Do not
		// create a home, acquire a file lock or recover an interrupted write.
		home := filepath.Join(o.DataHome, "inir")
		if _, err := os.Lstat(filepath.Join(home, linksJournal)); err == nil {
			return fmt.Errorf("runtime transaction needs recovery before validating snapshot links")
		} else if !os.IsNotExist(err) {
			return err
		}
		seen := map[string]bool{}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			dest, target, _ := strings.Cut(line, " ")
			if seen[dest] {
				return fmt.Errorf("duplicate snapshot destination %s", dest)
			}
			seen[dest] = true
			if err := validateTargetAt(home, dest, target); err != nil {
				return err
			}
		}
		return nil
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
	seen := map[string]bool{}
	var changes []linkChange
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		dest, target, _ := strings.Cut(line, " ")
		if seen[dest] {
			return fmt.Errorf("duplicate snapshot destination %s", dest)
		}
		seen[dest] = true
		if err := validateTarget(home, dest, target); err != nil {
			return err
		}
		before, err := currentLink(home, dest)
		if err != nil {
			return err
		}
		if before != target {
			changes = append(changes, linkChange{dest, before, target})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return publishLinks(ctx, home, changes, func() error {
		current, err := os.ReadFile(file)
		if err != nil || string(current) != string(data) {
			return fmt.Errorf("snapshot links changed during restore")
		}
		return nil
	})
}

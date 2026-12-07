package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/snowarch/inir-cli/internal/buildinfo"
)

// The token identifies every candidate and the old registry, not a URL or a timestamp.
// Display metadata can change, but the version, bytes, source, declared reach and
// dependency requirements must be the ones checked before the base was switched.
func preparedToken(version string, plan []Item, records map[string]Record) string {
	type identity struct {
		ID, Kind, Version, Hash, Source, Provides, Minimum, Retained string
		VersionEpoch                                                 int
		Requires                                                     []string
		Reach                                                        *Reach
	}
	entries := make([]identity, 0, len(plan))
	for _, item := range plan {
		requires := slices.Clone(strs(item, "requires"))
		slices.Sort(requires)
		entries = append(entries, identity{str(item, "id"), str(item, "kind"), str(item, "version"), str(item, "sha256"),
			str(item, "source"), str(item, "provides"), str(item, "minInir"), str(item, "retainedDigest"), versionEpoch(item), requires, declaredReach(item)})
	}
	data, _ := json.Marshal(struct {
		Version string
		Entries []identity
		Records map[string]Record
	}{version, entries, records})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (e *Env) InstallPrepared(ids []string, token string) ([]Result, error) {
	e.CandidateBase = true
	unlock, err := e.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := e.checkExpectedRegistry(); err != nil {
		return nil, err
	}
	raw, _ := e.Catalogue(0)
	records, err := e.loadRecords()
	if err != nil {
		return nil, err
	}
	// The fetch plan includes transitive dependencies. Reconstruct that same plan,
	// then apply the installation checks to all its entries.
	plan, err := e.installPlan(ids, e.Annotate(raw), records, true)
	if err != nil {
		return nil, err
	}
	if token != preparedToken(e.Version, plan, records) {
		return nil, fail(ExitIntegrity, "Hub candidates or installed records changed after preflight; no package was installed")
	}
	for _, item := range plan {
		if item["conflict"] == true {
			return nil, fail(ExitConflict, "%s conflicts with a local item", str(item, "id"))
		}
	}
	// Even an unchanged candidate must still be the package fetched earlier.
	for _, item := range plan {
		if item["retainedDigest"] != nil {
			continue
		}
		kind, _ := KindOf(str(item, "kind"))
		if _, err := e.cachedPackage(item, kind); err != nil {
			return nil, err
		}
	}
	results, err := e.installItems(plan, records, true)
	if err == nil {
		err = e.markRegistry()
	}
	return results, err
}

func (e *Env) verifyFetched(item Item, kind Kind, data []byte) error {
	parent := filepath.Join(e.Cache, "packages")
	tmp, err := os.MkdirTemp(parent, ".verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = unpack(data, tmp, kind); err != nil {
		return err
	}
	return verifyNative(tmp, item, kind)
}

// retainHeldComponent never infers old permissions from a newer catalogue.
// Preserve only a real, recorded community component whose exact installed
// tree can be carried across the sync; required platform families still need
// their offered candidate. The base's normal smoke test must still pass.
func (e *Env) retainHeldComponent(item Item, record Record) (Item, error) {
	id := str(item, "id")
	if record.Kind != "component" || !sameOrigin(record, "component", str(item, "source")) || !pluginIDRE.MatchString(id) || record.Provides != "" && record.Provides != "modules/"+id {
		return nil, fail(ExitConsent, "%s cannot be retained safely during base update", id)
	}
	if why := e.pulledFor(record.Source, id, record.Version); why != "" {
		return nil, fail(ExitPulled, "%s installed version was withdrawn: %s", id, why)
	}
	target := e.target(record.Kind, id)
	if e.linkTaken(id, "modules/"+id) {
		return nil, fail(ExitConflict, "%s has a local override", id)
	}
	b, err := os.ReadFile(filepath.Join(target, "plugin.json"))
	var native Item
	if err != nil || json.Unmarshal(b, &native) != nil || str(native, "id") != id || str(native, "kind") != record.Kind || str(native, "version") != record.Version {
		return nil, fail(ExitIntegrity, "%s installed manifest does not match its record", id)
	}
	if p := str(native, "provides"); p != "" && p != "modules/"+id {
		return nil, fail(ExitIntegrity, "%s has invalid installed module path", id)
	}
	if min := str(native, "minInir"); min != "" && (!semverRE.MatchString(min) || buildinfo.Newer(min, e.Version)) {
		return nil, fail(ExitIncompatible, "%s retained version needs iNiR %s", id, min)
	}
	digest, err := treeDigest(target)
	if err != nil {
		return nil, fmt.Errorf("retain %s: %w", id, err)
	}
	requires := slices.Concat(record.Requires, strs(native, "requires"))
	slices.Sort(requires)
	return Item{"id": id, "kind": record.Kind, "version": record.Version, "installed": record.Version, "source": record.Source, "sha256": record.SHA256,
		"provides": "modules/" + id, "requires": slices.Compact(requires), "minInir": str(native, "minInir"), "retainedDigest": digest,
		"compatible": true, "update": false}, nil
}

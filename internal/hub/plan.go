package hub

import (
	"strings"
)

func (e *Env) installPlan(ids []string, items []Item, records map[string]Record, fetch bool) ([]Item, error) {
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	catalogue := make(map[string]Item, len(items))
	for _, item := range items {
		catalogue[str(item, "id")] = item
	}
	state := map[string]uint8{}
	var stack []string
	var plan []Item
	var visit func(string, bool) error
	visit = func(id string, dependency bool) error {
		if state[id] == 1 {
			return fail(ExitIntegrity, "circular Hub dependency: %s -> %s", strings.Join(stack, " -> "), id)
		}
		item := catalogue[id]
		kind, valid := KindOf(str(item, "kind"))
		r, recorded := records[id]
		selected := requested[id] || fetch
		if !selected {
			if recorded {
				kind, valid = KindOf(r.Kind)
				if why := e.pulledFor(r.Source, id, r.Version); why != "" {
					return fail(ExitPulled, "dependency %s %s was pulled: %s", id, r.Version, why)
				}
			}
			if !e.builtIn(id) || (recorded && (!valid || !kind.Plugin)) {
				return fail(ExitError, "%s needs %s: inir hub install %s", stack[len(stack)-1], id, id)
			}
		} else {
			if item == nil || !valid {
				return fail(ExitUnknown, "no item %q in the hub; try: inir hub search", id)
			}
			if item["orphan"] == true {
				return fail(ExitUnknown, "%s is no longer listed in any hub source; its installed copy was preserved", id)
			}
			if item["sourceOffline"] == true {
				return fail(ExitNetwork, "%s: its source could not be refreshed; the installed copy was preserved", id)
			}
			if !fetch && item["conflict"] == true {
				return fail(ExitConflict, "%s conflicts with a local item; iNiR leaves it alone", id)
			}
			if fetch && e.PreserveHeld && recorded && r.Kind == "component" && item["reachReview"] != nil && str(item, "installed") != "" {
				var err error
				item, err = e.retainHeldComponent(item, r)
				if err != nil {
					return err
				}
			}
			if item["compatible"] != true {
				return fail(ExitIncompatible, "%s needs iNiR %s (this is %s); run: inir update", id, str(item, "minInir"), e.Version)
			}
			if recorded && r.Version == str(item, "version") && (r.VersionEpoch != versionEpoch(item) || (r.SHA256 != "" && r.SHA256 != str(item, "sha256"))) {
				return fail(ExitIntegrity, "%s: the source changed the checksum of an installed version", id)
			}
			if why := str(item, "blocked"); why != "" {
				return fail(ExitPulled, "%s %s was pulled from the hub: %s", id, str(item, "version"), why)
			}
			// Check every requested replacement before any package is written, including setup's fetch phase.
			if !recorded && len(e.ReachApprovals) > 0 {
				return fail(ExitConsent, "%s: the installed record changed; refresh before approving again", id)
			}
			if recorded && (str(item, "installed") == "" || item["update"] == true || len(e.ReachApprovals) > 0) {
				if err := e.checkReach(item, r); err != nil {
					return err
				}
			}
			if dependency && !kind.Plugin {
				return fail(ExitIntegrity, "%s requires %s, which is not a shell plugin", stack[len(stack)-1], id)
			}
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		stack = append(stack, id)
		var requires []string
		if selected {
			requires = strs(item, "requires")
			if !fetch && recorded && str(item, "installed") != "" && item["update"] != true {
				requires = r.Requires
			}
		} else if recorded {
			requires = r.Requires
		}
		for _, need := range requires {
			if err := visit(need, true); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = 2
		if selected {
			plan = append(plan, item)
		}
		return nil
	}
	for _, id := range ids {
		if err := visit(id, false); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Reach records what a catalogue declared when the exact package was installed.
// A nil record is unknown (older clients did not keep it), never an empty permission set.
type Reach struct {
	Permissions []string `json:"permissions"`
	Hosts       []string `json:"hosts"`
	URL         string   `json:"url,omitempty"`
}

func reachList(item Item, key string, required bool) ([]string, bool) {
	value, exists := item[key]
	if !exists {
		return []string{}, !required
	}
	var out []string
	switch list := value.(type) {
	case []any:
		for _, v := range list {
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, false
			}
			out = append(out, s)
		}
	case []string:
		out = slices.Clone(list)
	default:
		return nil, false
	}
	for i, s := range out {
		if strings.TrimSpace(s) == "" {
			return nil, false
		}
		if key == "hosts" {
			s = strings.ToLower(s)
			if !hostRE.MatchString(s) {
				return nil, false
			}
			out[i] = s
		}
	}
	slices.Sort(out)
	return append([]string{}, slices.Compact(out)...), true
}

func declaredReach(item Item) *Reach {
	permissions, ok := reachList(item, "permissions", true)
	hosts, hostsOK := reachList(item, "hosts", false)
	if !ok || !hostsOK {
		return nil
	}
	url := ""
	if str(item, "kind") == "webapp" {
		url = str(item, "url")
		if url == "" {
			return nil
		}
	}
	return &Reach{Permissions: permissions, Hosts: hosts, URL: url}
}

// Only the core families from the paired official channels are the platform itself. Community items,
// including items with the owner's authorship, are reviewed independently of a base update.
func platformFamily(item Item) bool {
	return str(item, "kind") == "family" && slices.Contains([]string{"ii", "iris", "waffle", "nihil", "ansi"}, str(item, "id")) &&
		(str(item, "source") == Official || str(item, "source") == Prerelease)
}

type ReachReview struct {
	Reason      string   `json:"reason"`
	Permissions []string `json:"permissions"`
	Hosts       []string `json:"hosts"`
	URL         string   `json:"url,omitempty"`
	Token       string   `json:"token,omitempty"`
}

func reviewReach(item Item, installed Record) *ReachReview {
	if platformFamily(item) {
		return nil
	}
	next := declaredReach(item)
	if next == nil {
		return &ReachReview{Reason: "unknown-candidate", Permissions: []string{}, Hosts: []string{}}
	}
	before := installed.Reach
	if before == nil {
		before = &Reach{}
	}
	review := &ReachReview{Reason: "expanded", Permissions: []string{}, Hosts: []string{}}
	for _, p := range next.Permissions {
		if !slices.Contains(before.Permissions, p) {
			review.Permissions = append(review.Permissions, p)
		}
	}
	for _, host := range next.Hosts {
		if !slices.ContainsFunc(before.Hosts, func(old string) bool { return host == old || strings.HasSuffix(host, "."+old) }) {
			review.Hosts = append(review.Hosts, host)
		}
	}
	if next.URL != before.URL {
		review.URL = next.URL
	}
	if len(review.Permissions) == 0 && len(review.Hosts) == 0 && review.URL == "" {
		return nil
	}
	if installed.Reach == nil {
		review.Reason = "unknown-baseline"
	}
	// Bind the explicit approval to both the installed identity and the offered package and declarations.
	// An index or channel moving between review and install invalidates the approval.
	identity := struct {
		ID, Kind, Source, Version, SHA256 string
		OldSource, OldVersion, OldSHA256  string
		Old, New                          *Reach
	}{str(item, "id"), str(item, "kind"), str(item, "source"), str(item, "version"), str(item, "sha256"), installed.Source, installed.Version, installed.SHA256, installed.Reach, next}
	data, _ := json.Marshal(identity)
	sum := sha256.Sum256(data)
	review.Token = hex.EncodeToString(sum[:])
	return review
}

func (e *Env) checkReach(item Item, installed Record) error {
	review := reviewReach(item, installed)
	if review == nil && len(e.ReachApprovals) > 0 {
		return fail(ExitConsent, "%s: the reviewed candidate changed; refresh before approving again", str(item, "id"))
	}
	if review == nil || (review.Token != "" && e.ReachApprovals[review.Token]) {
		return nil
	}
	id := str(item, "id")
	if review.Token == "" {
		return fail(ExitConsent, "%s: the offered version has no valid permission declaration; the installed copy was preserved", id)
	}
	why := "additional declared permissions or destinations"
	if review.Reason == "unknown-baseline" {
		why = "the installed version's permissions are unknown"
	}
	return fail(ExitConsent, "%s: %s (permissions: %s; hosts: %s; URL: %s). Review `inir hub info %s` and explicitly approve with `%s`", id, why,
		strings.Join(review.Permissions, ", "), strings.Join(review.Hosts, ", "), review.URL, id,
		fmt.Sprintf("inir hub update %s --accept-reach %s", id, review.Token))
}

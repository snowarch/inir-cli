package hub

import "github.com/snowarch/inir-cli/internal/buildinfo"

// NiHiL's earlier experimental versions occupy 1.0.0 through 1.3.0 and
// the 2.x–4.x series. The official reset starts at unused 1.4.0.
// Keep the old package identities; the epoch only orders releases.
// The new base must first ship a CLI that understands this field.
const nihilResetBase = "3.2.1"

func versionEpoch(m map[string]any) int {
	v, exists := m["versionEpoch"]
	if !exists {
		return 0
	}
	switch n := v.(type) {
	case float64:
		if n == 1 {
			return 1
		}
	case int:
		if n == 1 {
			return 1
		}
	}
	return -1
}

func validEpoch(id, kind, version string, epoch int) bool {
	return epoch == 0 || epoch == 1 && id == "nihil" && kind == "family" &&
		semverRE.MatchString(version) && !buildinfo.Newer("1.4.0", version) && buildinfo.Newer("2.0.0", version)
}

func officialSource(source string) bool { return source == Official || source == Prerelease }

func validCatalogueEpoch(item Item, source string) bool {
	epoch := versionEpoch(item)
	return validEpoch(str(item, "id"), str(item, "kind"), str(item, "version"), epoch) &&
		(epoch == 0 || officialSource(source) && semverRE.MatchString(str(item, "minInir")) &&
			!buildinfo.Newer(nihilResetBase, str(item, "minInir")))
}

func newerRelease(a string, ae int, b string, be int) bool {
	if ae != be {
		return ae > be
	}
	return buildinfo.Newer(a, b)
}

func newerManifest(a, b map[string]any) bool {
	return newerRelease(str(a, "version"), versionEpoch(a), str(b, "version"), versionEpoch(b))
}

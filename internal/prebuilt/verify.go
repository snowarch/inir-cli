package prebuilt

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Behind is read-only. A native receipt verifies the current bytes, so an
// unchanged marker alone cannot hide damaged files from an otherwise no-op update.
func Behind(o Options) ([]string, error) {
	pins, _, err := ReadManifest(o.Pins)
	if err != nil {
		return nil, err
	}
	parts, err := Selected(o, pins)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(o.DataHome) {
		return nil, fmt.Errorf("prebuilt data home must be absolute")
	}
	home, err := os.OpenRoot(filepath.Join(o.DataHome, "inir"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if home != nil {
		defer home.Close()
	}
	var lines []string
	for _, part := range parts {
		have := "none"
		if home != nil {
			current, err := currentLink(home, part.Dest)
			if err != nil {
				return nil, err
			}
			if current != "" {
				have = filepath.Base(current)
			}
			_, linkPending := home.Lstat(linksJournal)
			_, stagePending := home.Lstat(filepath.Join(part.Dest, ".inir-stage-"+part.Version+".json"))
			if linkPending == nil || stagePending == nil {
				have = "interrupted"
			} else {
				root, packaged, err := openGeneration(home, part.Dest, part.Version)
				if err == nil {
					ready := false
					if part.With != "" {
						marker, err := readSmall(root, "."+part.Name+".sha256")
						ready = err == nil && strings.TrimSpace(string(marker)) == part.Sha256 && filesPresent(root, part.Name)
					} else {
						ready = bundleReady(root, part, packaged)
					}
					root.Close()
					if o.Store != "" && part.With == "" {
						target, _ := home.Readlink(filepath.Join(part.Dest, part.Version))
						ready = ready && target == filepath.Join(o.Store, part.Dest, part.Version)
					}
					if ready && (part.With != "" || current == part.Version) {
						continue
					}
					if !ready && have == part.Version {
						have = "unverified"
					}
				}
			}
		}
		lines = append(lines, part.Name+"\t"+have+"\t"+part.Version)
	}
	return lines, nil
}

// VerifyActive checks generations published by this provider. Historical or
// package-owned trees have no native receipt; their existing runtime/package
// diagnostics remain authoritative until a verified acquisition adopts them.
func VerifyActive(dataHome string) error {
	for _, dest := range []string{"runtime", "accel", "files"} {
		path := filepath.Join(dataHome, "inir", dest, "current")
		root, err := os.OpenRoot(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		data, err := readRecord(root, bundleRecord, 16*1024*1024)
		if os.IsNotExist(err) {
			root.Close()
			continue
		}
		var receipt bundleReceipt
		valid := err == nil && json.Unmarshal(data, &receipt) == nil && matchesBundle(root, receipt)
		root.Close()
		if !valid {
			return fmt.Errorf("active %s files do not match their verified installation receipt", dest)
		}
	}
	return nil
}

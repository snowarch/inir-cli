package deps

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDistributionIdentity(t *testing.T) {
	for _, tc := range []struct {
		release, group, id string
		immutable          bool
	}{
		{"ID=pika\nID_LIKE=\"ubuntu debian\"\n", "ubuntu", "pika", false},
		{"ID=void\nPRETTY_NAME=\"Void, with tools for Arch Linux\"\n", "void", "void", false},
		{"ID=fedora\nVARIANT_ID=silverblue\n", "fedora", "silverblue", true},
		{"ID=aerynos\n", "aerynos", "aerynos", false},
		{"ID=debian\nNAME=\"$(touch /must-not-exist)\"\n", "debian", "debian", false},
		{"ID=unknown\nPRETTY_NAME=\"Includes Fedora and Arch tools\"\n", "unknown", "unknown", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "usr/lib"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "usr/lib/os-release"), []byte(tc.release), 0644); err != nil {
				t.Fatal(err)
			}
			d, err := DetectDistribution(root)
			if err != nil || d.Group != tc.group || d.ID != tc.id || d.Immutable != tc.immutable {
				t.Fatalf("%+v %v", d, err)
			}
		})
	}
}

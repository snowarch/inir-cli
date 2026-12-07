package hub

import "testing"

func TestSubmissionTarget(t *testing.T) {
	for _, tc := range []struct {
		base, want string
	}{
		{"origin/main", "main"},
		{"hub-upstream/prerelease", "prerelease"},
		{"refs/remotes/upstream/prerelease", "prerelease"},
		{"main", "main"},
		{"HEAD", ""},
		{"origin/other", ""},
		{"1234567", ""},
	} {
		t.Run(tc.base, func(t *testing.T) {
			got, err := submissionTarget(tc.base)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("target(%q) = %q, %v; want %q", tc.base, got, err, tc.want)
			}
		})
	}
}

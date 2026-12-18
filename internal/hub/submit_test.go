package hub

import (
	"strings"
	"testing"
)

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

func TestForkForSubmission(t *testing.T) {
	var calls []string
	run := func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return "author", nil
	}
	for _, repo := range []string{"", "unrelated/repo"} {
		if _, err := forkForSubmission(repo, "fork", run); err == nil || len(calls) != 0 {
			t.Fatalf("unexpected fork for %q", repo)
		}
	}
	owner, err := forkForSubmission(HubRepo, "fork", run)
	if err != nil || owner != "author" || len(calls) != 2 || calls[1] != "gh repo fork --remote --remote-name fork" {
		t.Fatalf("owner %q, err %v, calls %v", owner, err, calls)
	}
}

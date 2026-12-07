package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Keep payload selection, exclusions, link checks and hashing in the
// installer's canonical policy. Doctor owns the diagnosis and publication,
// not another implementation of the distribution rules.
func (c *checker) manifest(s *step) {
	target, ok := c.runtimeOr(s, "File manifest")
	if !ok {
		return
	}
	if c.e.Version().UpdateStrategy() == "package-manager" {
		s.pass("File manifest not required for externally managed install")
		return
	}
	path := filepath.Join(target, ".inir-manifest")
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() || info.Size() == 0 {
			s.fail("File manifest is not a non-empty regular file")
			s.hint("Restore the installed manifest from a verified backup or reinstall the runtime")
			return
		}
	case errors.Is(err, os.ErrNotExist):
		if isFile(filepath.Join(c.e.ConfDir, "installed_true")) {
			root := realpath(target)
			s.mend("File manifest missing", "Created file manifest from installed runtime", func() error {
				return c.createManifest(target, root)
			})
			return
		}
	default:
		s.fail("Cannot inspect file manifest: " + err.Error())
		return
	}
	s.pass("File manifest OK")
}

var shellManifestEntry = regexp.MustCompile(`(?m)^shell\.qml:[a-f0-9]{64}$`)

func (c *checker) createManifest(target, root string) error {
	stillInstalled := func() bool {
		return realpath(target) == root && c.e.Version().UpdateStrategy() != "package-manager" &&
			isFile(filepath.Join(c.e.ConfDir, "installed_true"))
	}
	if !stillInstalled() {
		return errors.New("runtime identity changed meanwhile")
	}
	helper := filepath.Join(root, "sdata", "lib", "runtime-payload.sh")
	if !isFile(helper) {
		return errors.New("runtime payload policy is missing; reinstall the runtime")
	}
	// Pass the path as an argument, never interpolate it into shell code.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", `source "$1" && runtime_payload manifest --root "$2"`, "_", helper, root)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	entries, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("runtime payload manifest: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if !shellManifestEntry.Match(entries) || !bytes.HasSuffix(entries, []byte("\n")) {
		return errors.New("runtime payload policy returned an incomplete manifest")
	}
	commit := "unknown"
	if isCheckout(root) {
		if value, code := stdout(5*time.Second, "git", "-C", root, "rev-parse", "--short", "HEAD"); code == 0 {
			commit = strings.TrimSpace(value)
		}
	}
	tmp, err := os.CreateTemp(root, ".inir-manifest.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = fmt.Fprintf(tmp, "# inir-manifest v2\n# generated: %s\n# commit: %s\n", time.Now().Format(time.RFC3339), commit)
	if err == nil {
		_, err = tmp.Write(entries)
	}
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	if !stillInstalled() {
		return errors.New("runtime identity changed meanwhile")
	}
	// Publish atomically without replacing a manifest that appeared during
	// hashing, including a symlink or a concurrent install/update's record.
	return os.Link(tmp.Name(), filepath.Join(root, ".inir-manifest"))
}

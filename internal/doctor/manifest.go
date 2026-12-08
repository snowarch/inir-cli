package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/snowarch/inir-cli/internal/hub"
	"github.com/snowarch/inir-cli/internal/payload"
)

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

func (c *checker) createManifest(target, root string) error {
	stillInstalled := func() bool {
		return realpath(target) == root && c.e.Version().UpdateStrategy() != "package-manager" &&
			isFile(filepath.Join(c.e.ConfDir, "installed_true"))
	}
	if !stillInstalled() {
		return errors.New("runtime identity changed meanwhile")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tree, err := payload.Open(root)
	if err != nil {
		return err
	}
	defer tree.Close()
	plugins := &hub.Env{Shell: root, State: filepath.Join(c.e.StateHome, "inir", "hub"), Plugins: filepath.Join(c.e.DataHome, "inir", "plugins")}
	links, err := plugins.PayloadLinks()
	if err != nil {
		return err
	}
	commit := "unknown"
	if isCheckout(root) {
		if value, code := stdout(5*time.Second, "git", "-C", root, "rev-parse", "--short", "HEAD"); code == 0 {
			commit = strings.TrimSpace(value)
		}
	}
	return tree.CreateManifest(ctx, links, commit, stillInstalled)
}

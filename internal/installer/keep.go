package installer

import (
	"encoding/json"
	"os"

	"github.com/snowarch/inir-cli/internal/buildinfo"
	"github.com/snowarch/inir-cli/internal/doctor"
)

func KeepCLI() {
	env := doctor.NewEnv()
	if dir := SetupDir(env); dir != "" {
		keepCLI(env.Checkout(dir))
	}
}

func keepCLI(repo string) {
	if repo == "" || !pinsOlder(repo, "HEAD") {
		return
	}
	branch := git(repo, "rev-parse", "--abbrev-ref", "HEAD")
	if gitOK(repo, "fetch", "--quiet", "origin", branch) && !pinsOlder(repo, "FETCH_HEAD") {
		return
	}
	os.Setenv("INIR_FETCH_CLI", "0")
}

func pinsOlder(repo, ref string) bool {
	var pins struct {
		CLI struct{ Version string } `json:"cli"`
	}
	if json.Unmarshal([]byte(git(repo, "show", ref+":sdata/prebuilt.json")), &pins) != nil || pins.CLI.Version == "" {
		return false
	}
	return buildinfo.Newer(buildinfo.Version, pins.CLI.Version)
}

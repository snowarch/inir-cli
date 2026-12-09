package deps

import (
	"context"
	"fmt"
	"io"
	"os"
)

// Command is setup's capability-probed provider boundary. Its failure is final;
// callers may choose the old implementation only when the probe is unavailable.
func Command(ctx context.Context, args []string, in *os.File, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "dependency-provider-v1")
		return 0
	}
	if len(args) == 1 && args[0] == "distro" {
		d, err := DetectDistribution("/")
		if err != nil {
			fmt.Fprintln(errOut, "dependency provider:", err)
			return 1
		}
		fmt.Fprintf(out, "%s\n%s\n%s\n%s\n%s\n%t\n", d.Group, d.ID, d.Version, d.Name, d.Manager, d.Immutable)
		return 0
	}
	if len(args) >= 2 && args[0] == "classify" {
		entries, err := ClassifyRepository(RealSystem(), args[1], args[2:])
		if err != nil {
			fmt.Fprintln(errOut, "dependency provider:", err)
			return 1
		}
		for _, entry := range entries {
			fmt.Fprintf(out, "%s\t%s\n", entry.State, entry.Package)
		}
		return 0
	}
	if len(args) >= 4 && args[0] == "run" {
		return RunPackageCommand(ctx, args[1], args[2:], in, out, errOut)
	}
	fmt.Fprintln(errOut, "dependency provider: expected distro, classify DISTRO [PACKAGE...], or run auto|sudo MANAGER ARGS...")
	return 2
}

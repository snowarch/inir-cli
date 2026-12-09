package deps

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/snowarch/inir-cli/internal/prebuilt"
)

// ExternalCommand keeps version and checksum policy in the installed setup
// payload while the native provider owns acquisition and safe publication.
func ExternalCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "third-party-v1")
		return 0
	}
	var o prebuilt.FileOptions
	switch {
	case len(args) == 5 && args[0] == "archive":
		strip, err := strconv.Atoi(args[4])
		if err != nil {
			fmt.Fprintln(errOut, "third-party: invalid archive strip count")
			return 2
		}
		if err := prebuilt.PrepareArchive(ctx, args[1], args[2], args[3], strip); err != nil {
			fmt.Fprintln(errOut, "third-party:", err)
			return 1
		}
		return 0
	case len(args) == 5 && args[0] == "font":
		o = prebuilt.FileOptions{URL: args[1], SHA256: args[2], Target: args[3], Member: "@sha256", MemberSHA256: args[4], Mode: 0644}
	case len(args) >= 4 && len(args) <= 6 && args[0] == "file":
		o = prebuilt.FileOptions{URL: args[1], SHA256: args[2], Target: args[3], Mode: 0644}
		if len(args) >= 5 {
			o.Member = args[4]
		}
		if len(args) == 6 {
			o.MemberSHA256 = args[5]
		}
	case (len(args) == 5 || len(args) == 6) && args[0] == "binary":
		name := args[1]
		if !packageName.MatchString(name) || strings.ContainsAny(name, "/:<>=()") || name == "." || name == ".." {
			fmt.Fprintln(errOut, "third-party: invalid binary name")
			return 2
		}
		bin, data := os.Getenv("XDG_BIN_HOME"), os.Getenv("XDG_DATA_HOME")
		if bin == "" {
			bin = filepath.Join(os.Getenv("HOME"), ".local/bin")
		}
		if data == "" {
			data = filepath.Join(os.Getenv("HOME"), ".local/share")
		}
		o = prebuilt.FileOptions{URL: args[3], SHA256: args[4], Target: filepath.Join(bin, name), Mode: 0755,
			Marker: filepath.Join(data, "inir/providers", name), Identity: args[2] + ":" + args[4]}
		if len(args) == 6 {
			o.Member = args[5]
		}
	default:
		fmt.Fprintln(errOut, "third-party: expected file URL SHA256 TARGET [MEMBER [MEMBER_SHA256]], font URL SHA256 TARGET CONTENT_SHA256, archive URL SHA256 TARGET STRIP or binary NAME VERSION URL SHA256 [MEMBER]")
		return 2
	}
	if _, err := prebuilt.InstallFile(ctx, o); err != nil {
		fmt.Fprintln(errOut, "third-party:", err)
		return 1
	}
	return 0
}

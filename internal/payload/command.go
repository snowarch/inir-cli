package payload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func Command(ctx context.Context, args []string, input io.Reader, output, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(output, "runtime-payload-v1")
		return 0
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "runtime payload: expected manifest, filters, filter-installed, copy or retire-checkout")
		return 2
	}
	op, root, target, subdir, format := args[0], ".", "", "", ""
	remove := false
	for i := 1; i < len(args); i++ {
		key, value, equal := strings.Cut(args[i], "=")
		if key == "--delete" && !equal {
			remove = true
			continue
		}
		if !equal {
			i++
			if i == len(args) {
				fmt.Fprintf(stderr, "runtime payload: %s needs a value\n", key)
				return 2
			}
			value = args[i]
		}
		switch key {
		case "--root":
			root = value
		case "--target":
			target = value
		case "--subdir":
			subdir = value
		case "--out-format":
			format = value
		default:
			fmt.Fprintf(stderr, "runtime payload: unknown argument: %s\n", key)
			return 2
		}
	}
	t, err := Open(root)
	if err != nil {
		fmt.Fprintln(stderr, "runtime payload:", err)
		return 1
	}
	defer t.Close()
	var data []byte
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = filepath.Join(os.Getenv("HOME"), ".local", "state")
	}
	switch op {
	case "manifest":
		data, err = t.Manifest(ctx, nil)
	case "filters":
		if _, err = t.scan(ctx, nil); err == nil {
			var filters []string
			filters, err = t.Filters(subdir)
			if len(filters) != 0 {
				data = []byte(strings.Join(filters, "\n") + "\n")
			}
		}
	case "filter-installed":
		data, err = t.FilterInstalled(input)
	case "retire-checkout":
		err = t.RetireCheckout(ctx, target, stateHome, output)
	case "copy":
		err = t.Copy(ctx, target, stateHome, remove, format, output, stderr)
	default:
		fmt.Fprintf(stderr, "runtime payload: unknown operation: %s\n", op)
		return 2
	}
	if err == nil && len(data) != 0 {
		_, err = output.Write(data)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "runtime payload:", err)
		}
		return 1
	}
	return 0
}

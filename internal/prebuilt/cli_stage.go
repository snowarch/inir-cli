package prebuilt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const cliStageReceipt = ".cli-stage.json"

type cliStage struct {
	Previous          string
	Before, Candidate entryState
	PreviousHash      string
}

// Follow an explicitly selected installed CLI, but not a snapshot member or
// prepared executable. The opened source remains the authority while copying.
func previousCLI(path string) (*os.Root, string, entryState, error) {
	if !filepath.IsAbs(path) {
		return nil, "", entryState{}, fmt.Errorf("invalid previous CLI path")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", entryState{}, err
	}
	root, err := os.OpenRoot(filepath.Dir(real))
	if err != nil {
		return nil, "", entryState{}, err
	}
	name := filepath.Base(real)
	state, err := inspect(root, name)
	if err != nil || !state.Mode.IsRegular() || state.Inode == 0 || state.Mode.Perm()&0111 == 0 {
		root.Close()
		return nil, "", entryState{}, fmt.Errorf("previous CLI is unavailable: %s", path)
	}
	return root, name, state, nil
}

func cliStageHash(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid snapshot executable path")
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer root.Close()
	state, err := inspect(root, filepath.Base(path))
	if err != nil || state.Inode == 0 || !state.Mode.IsRegular() || state.Mode.Perm()&0111 == 0 {
		return "", fmt.Errorf("invalid snapshot executable: %s", path)
	}
	return state.Hash, nil
}

func cliPublicationLease(ctx context.Context, root *os.Root) (*os.File, error) {
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Same lock as InstallFile for the installed executable.
	return namedLock(wait, root, ".inir.inir.lock")
}

func StageCLI(ctx context.Context, pins, dest, previous, releases string, warnings io.Writer) (string, error) {
	if !filepath.IsAbs(pins) {
		return "", fmt.Errorf("invalid CLI pin path")
	}
	return stageCLI(ctx, dest, previous, func(stage string) error {
		return InstallCLI(ctx, pins, stage, releases)
	}, warnings)
}

// StageSnapshotCLI prepares the exact old executable before any rollback
// mutation. It uses the normal receipt and publication lock, but never falls
// back to the current CLI when the saved executable is missing or invalid.
func StageSnapshotCLI(ctx context.Context, source, target string) (string, string, error) {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target || filepath.Base(target) != "inir" {
		return "", "", fmt.Errorf("invalid snapshot CLI target")
	}
	digest, err := cliStageHash(source)
	if err != nil {
		return "", "", err
	}
	previous := target
	if info, err := os.Lstat(target); os.IsNotExist(err) {
		previous = ""
	} else if err != nil || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("preserving nonregular installed CLI: %s", target)
	}
	raw := (&url.URL{Scheme: "file", Path: source}).String()
	stage, err := stageCLI(ctx, filepath.Dir(target), previous, func(stage string) error {
		_, err := InstallFile(ctx, FileOptions{URL: raw, SHA256: digest, Target: filepath.Join(stage, "inir"), Mode: 0755,
			Verify: func(candidate string) error {
				_, err := cliVersion(ctx, candidate)
				return err
			}})
		return err
	}, nil)
	return stage, previous, err
}

func stageCLI(ctx context.Context, dest, previous string, prepare func(string) error, warnings io.Writer) (string, error) {
	if !filepath.IsAbs(dest) || filepath.Clean(dest) != dest {
		return "", fmt.Errorf("invalid CLI staging paths")
	}
	if err := os.MkdirAll(dest, 0755); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return "", err
	}
	defer root.Close()
	lease, err := cliPublicationLease(ctx, root)
	if err != nil {
		return "", err
	}
	defer lease.Close()
	before, err := inspect(root, "inir")
	if err != nil {
		return "", err
	}
	if before.Inode != 0 && previous != filepath.Join(dest, "inir") {
		return "", fmt.Errorf("installed CLI conflicts with selected previous executable")
	}
	stage, err := os.MkdirTemp(dest, ".inir-preflight-native-")
	if err != nil {
		return "", err
	}
	name := filepath.Base(stage)
	complete := false
	defer func() {
		if !complete {
			root.RemoveAll(name)
		}
	}()
	staged, err := root.OpenRoot(name)
	if err != nil {
		return "", err
	}
	defer staged.Close()
	receipt := cliStage{Previous: previous, Before: before}
	if previous != "" {
		src, source, state, err := previousCLI(previous)
		if err != nil {
			return "", err
		}
		info, err := src.Lstat(source)
		if err == nil {
			err = cloneFileTo(ctx, src, staged, source, "previous", info)
		}
		src.Close()
		if err != nil {
			return "", err
		}
		copy, err := inspect(staged, "previous")
		if err != nil || copy.Hash != state.Hash {
			return "", fmt.Errorf("previous CLI changed during staging")
		}
		receipt.PreviousHash = copy.Hash
		info, err = staged.Lstat("previous")
		if err != nil {
			return "", err
		}
		if err := cloneFile(ctx, staged, "previous", "inir", info); err != nil {
			return "", err
		}
	}
	// Network and archive work is private to the stage; do not block other
	// writers. Activation revalidates the captured installed generation.
	lease.Close()
	if err := prepare(stage); err != nil {
		candidate, inspectErr := inspect(staged, "inir")
		if warnings == nil || receipt.PreviousHash == "" || inspectErr != nil || candidate.Hash != receipt.PreviousHash {
			return "", err
		}
		fmt.Fprintf(warnings, "CLI download failed; retaining the previous usable executable: %v\n", err)
	}
	if _, err := cliVersion(ctx, filepath.Join(stage, "inir")); err != nil {
		return "", err
	}
	receipt.Candidate, err = inspect(staged, "inir")
	if err != nil || receipt.Candidate.Inode == 0 || !receipt.Candidate.Mode.IsRegular() {
		return "", fmt.Errorf("invalid staged CLI")
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	if err := writeRecord(filepath.Join(stage, cliStageReceipt), data, 0600); err != nil {
		return "", err
	}
	complete = true
	return stage, nil
}

func ActivateCLIStage(ctx context.Context, stage, dest, previous, snapshot string) error {
	name := filepath.Base(stage)
	if !filepath.IsAbs(dest) || filepath.Clean(dest) != dest || filepath.Join(dest, name) != stage || !strings.HasPrefix(name, ".inir-preflight-") || name == ".inir-preflight-" {
		return fmt.Errorf("invalid CLI stage")
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	lease, err := cliPublicationLease(ctx, root)
	if err != nil {
		return err
	}
	defer lease.Close()
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("CLI stage is not a directory")
	}
	staged, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer staged.Close()
	candidate, err := inspect(staged, "inir")
	if err != nil || candidate.Inode == 0 || !candidate.Mode.IsRegular() || candidate.Mode.Perm()&0111 == 0 {
		return fmt.Errorf("invalid staged executable")
	}
	before, err := inspect(root, "inir")
	if err != nil {
		return err
	}
	if before.Inode != 0 && previous != filepath.Join(dest, "inir") {
		return fmt.Errorf("another installed CLI appeared during preflight")
	}
	var oldHash string
	if previous != "" {
		old, _, state, err := previousCLI(previous)
		if err != nil {
			return err
		}
		old.Close()
		oldHash = state.Hash
		backup, err := inspect(staged, "previous")
		if err != nil || !backup.Mode.IsRegular() || backup.Hash != oldHash {
			return fmt.Errorf("installed CLI changed during preflight")
		}
		if hash, err := cliStageHash(snapshot); err != nil || hash != oldHash {
			return fmt.Errorf("snapshot does not retain previous CLI bytes")
		}
	}
	// An older CLI can prepare a stage before downloading this new CLI. Its
	// immutable previous bytes and snapshot still provide the legacy contract.
	if data, err := readRecord(staged, cliStageReceipt, 64*1024); err == nil {
		var receipt cliStage
		if json.Unmarshal(data, &receipt) != nil || receipt.Previous != previous || receipt.PreviousHash != oldHash || !sameEntry(receipt.Before, before) || !sameEntry(receipt.Candidate, candidate) {
			return fmt.Errorf("CLI stage changed after preparation")
		}
	} else if !os.IsNotExist(err) || strings.HasPrefix(name, ".inir-preflight-native-") {
		return fmt.Errorf("missing or invalid CLI stage receipt: %w", err)
	}
	if _, err := cliVersion(ctx, filepath.Join(stage, "inir")); err != nil {
		return err
	}
	if err := syncPrepared(staged, "inir"); err != nil {
		return err
	}
	if current, err := inspect(staged, "inir"); err != nil || !sameEntry(current, candidate) {
		return fmt.Errorf("prepared executable changed")
	}
	if current, err := inspect(root, "inir"); err != nil || !sameEntry(current, before) {
		return fmt.Errorf("installed CLI changed before publication")
	}
	if current, err := root.Lstat(name); err != nil || !os.SameFile(info, current) {
		return fmt.Errorf("CLI stage was replaced")
	}
	if current, err := os.Stat(dest); err != nil {
		return err
	} else if opened, err := root.Stat("."); err != nil || !os.SameFile(current, opened) {
		return fmt.Errorf("CLI destination was replaced")
	}
	if previous != "" {
		old, _, state, err := previousCLI(previous)
		if err != nil {
			return err
		}
		old.Close()
		if state.Hash != oldHash {
			return fmt.Errorf("previous CLI changed before publication")
		}
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if before.Inode == 0 {
		err = unix.Renameat2(int(dir.Fd()), filepath.Join(name, "inir"), int(dir.Fd()), "inir", unix.RENAME_NOREPLACE)
	} else {
		err = root.Rename(filepath.Join(name, "inir"), "inir")
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}

func CLIStageCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(out, "cli-stage-v1")
		return 0
	}
	var err error
	switch {
	case len(args) == 4 && args[0] == "prepare":
		var stage string
		stage, err = StageCLI(ctx, args[1], args[2], args[3], os.Getenv("INIR_CLI_RELEASES"), errOut)
		if err == nil {
			fmt.Fprintln(out, stage)
		}
	case len(args) == 5 && args[0] == "activate":
		err = ActivateCLIStage(ctx, args[1], args[2], args[3], args[4])
	default:
		fmt.Fprintln(errOut, "cli-stage: expected prepare PINS DEST PREVIOUS or activate STAGE DEST PREVIOUS SNAPSHOT")
		return 2
	}
	if err != nil {
		fmt.Fprintln(errOut, "cli-stage:", err)
		return 1
	}
	return 0
}

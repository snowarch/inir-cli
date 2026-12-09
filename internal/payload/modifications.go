package payload

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type gitBlob struct {
	mode string
	id   string
}

// Read HEAD once instead of invoking git show and two hash pipelines per
// checksum-less manifest entry. Blob IDs include Git's size/type header.
func gitBlobs(ctx context.Context, repo string) (map[string]gitBlob, error) {
	if repo == "" {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	data, err := exec.CommandContext(ctx, "git", "-C", repo, "ls-tree", "-r", "-z", "--full-tree", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("read repository HEAD: %w", err)
	}
	blobs := make(map[string]gitBlob)
	for _, record := range strings.Split(string(data), "\x00") {
		if record == "" {
			continue
		}
		header, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return nil, errors.New("invalid Git tree record")
		}
		if fields[1] == "blob" {
			blobs[name] = gitBlob{mode: fields[0], id: fields[2]}
		}
	}
	return blobs, nil
}

func blobDigest(id string, size int64) (hash.Hash, error) {
	var sum hash.Hash
	switch len(id) {
	case 40:
		sum = sha1.New() // Git object identity, not artifact authentication.
	case 64:
		sum = sha256.New()
	default:
		return nil, errors.New("unsupported Git object format")
	}
	fmt.Fprintf(sum, "blob %d\x00", size)
	return sum, nil
}

// InstalledModifications is read-only and compares the installed generation's
// manifest, not the newer source payload policy. Missing files and entries
// without a known baseline are not local modifications. Never follow links
// out of the installed tree (including Hub-owned plugin directories).
func InstalledModifications(ctx context.Context, target, repo string) ([]string, error) {
	root, err := os.OpenRoot(target)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, original, err := readManifest(root, ".inir-manifest")
	if err != nil {
		return nil, err
	}
	result := []string{}
	if original == nil {
		return result, nil
	}
	var blobs map[string]gitBlob
	loadedGit := false
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, checksum, _ := strings.Cut(line, ":")
		if !relative(name) || seen[name] {
			return nil, fmt.Errorf("invalid installed manifest entry: %q", name)
		}
		seen[name] = true
		if checksum != "" {
			if decoded, err := hex.DecodeString(checksum); err != nil || len(decoded) != sha256.Size {
				return nil, fmt.Errorf("invalid installed checksum: %s", name)
			}
		}
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var sum hash.Hash
		expected := checksum
		if checksum != "" {
			// Manifest code-file hashes follow only internal safe aliases.
			info, err = root.Stat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			sum = sha256.New()
		} else {
			if !loadedGit {
				blobs, err = gitBlobs(ctx, repo)
				if err != nil {
					return nil, err
				}
				loadedGit = true
			}
			blob, ok := blobs[name]
			if !ok {
				continue
			}
			expected = blob.id
			// Git records symlink targets, not the bytes behind them.
			if blob.mode == "120000" {
				if info.Mode()&os.ModeSymlink == 0 {
					result = append(result, name)
					continue
				}
				link, err := root.Readlink(name)
				if err != nil {
					return nil, err
				}
				sum, err = blobDigest(expected, int64(len(link)))
				if err != nil {
					return nil, err
				}
				sum.Write([]byte(link))
				if fmt.Sprintf("%x", sum.Sum(nil)) != expected {
					result = append(result, name)
				}
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				result = append(result, name)
				continue
			}
			sum, err = blobDigest(expected, info.Size())
			if err != nil {
				return nil, err
			}
		}
		if !info.Mode().IsRegular() {
			continue
		}
		actual, err := digestFile(root, name, info, sum)
		if err != nil {
			return nil, err
		}
		if actual != strings.ToLower(expected) {
			result = append(result, name)
		}
	}
	_, after, err := readManifest(root, ".inir-manifest")
	if err != nil || after == nil || !sameEntry(original, after) {
		return nil, errors.New("installed manifest changed during comparison")
	}
	return result, nil
}

func modificationCommand(ctx context.Context, args []string, output, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--probe" {
		fmt.Fprintln(output, "manifest-modifications-v1")
		return 0
	}
	if len(args) != 2 {
		fmt.Fprintln(stderr, "runtime-maintenance modifications: expected TARGET REPO")
		return 2
	}
	paths, err := InstalledModifications(ctx, args[0], args[1])
	if err == nil {
		err = json.NewEncoder(output).Encode(paths)
	}
	if err != nil {
		fmt.Fprintln(stderr, "runtime-maintenance modifications:", err)
		return 1
	}
	return 0
}

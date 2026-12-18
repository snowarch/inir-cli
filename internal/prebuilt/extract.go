package prebuilt

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// PrepareArchive is the acquisition boundary for existing upstream build
// recipes. The destination must be absent: failed downloads or extraction
// cannot leave a tree that a recipe might mistake for a prepared source.
func PrepareArchive(ctx context.Context, raw, sha, target string, strip int) (result error) {
	if !filepath.IsAbs(target) || !checksum.MatchString(sha) || strip < 0 || strip > 1 {
		return fmt.Errorf("invalid source archive request")
	}
	parent, name := filepath.Dir(target), filepath.Base(target)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	location, err := root.Stat(".")
	if err != nil {
		return err
	}
	if _, err := root.Lstat(name); !os.IsNotExist(err) {
		return fmt.Errorf("preserving existing archive destination: %s", target)
	}
	temp, err := nonceName("inir-source")
	if err != nil {
		return err
	}
	if err := root.Mkdir(temp, 0700); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.RemoveAll(temp)) }()
	archive, unpacked := filepath.Join(temp, "download"), filepath.Join(temp, "unpacked")
	if err := download(ctx, root, raw, archive, sha); err != nil {
		return err
	}
	if err := root.Mkdir(unpacked, 0755); err != nil {
		return err
	}
	stage, err := root.OpenRoot(unpacked)
	if err != nil {
		return err
	}
	_, err = unpackArchive(ctx, filepath.Join(parent, archive), stage, strip, true)
	stage.Close()
	if err != nil {
		return err
	}
	if err := syncPrepared(root, unpacked); err != nil {
		return err
	}
	now, err := os.Stat(parent)
	if err != nil || !os.SameFile(location, now) {
		return fmt.Errorf("archive destination changed during preparation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Renameat2(int(dir.Fd()), unpacked, int(dir.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return dir.Sync()
}

// extractArchive stages only confined regular files, directories and relative
// links. Links are created last, so no archive entry can redirect later writes.
// Both source builds and prebuilt bundles use this validation boundary.
func extractArchive(ctx context.Context, archive string, root *os.Root, strip int) ([]archiveEntry, error) {
	return unpackArchive(ctx, archive, root, strip, false)
}

func unpackArchive(ctx context.Context, archive string, root *os.Root, strip int, source bool) ([]archiveEntry, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular archive")
	}
	header := make([]byte, 6)
	n, _ := f.ReadAt(header, 0)
	header = header[:n]
	seen := map[string]bool{}
	var entries []archiveEntry
	var links []struct {
		name, target string
		hard         bool
	}
	var total int64
	top := ""
	normalize := func(raw string) (string, error) {
		for strings.HasPrefix(raw, "./") {
			raw = strings.TrimPrefix(raw, "./")
		}
		raw = strings.TrimSuffix(raw, "/")
		if raw == "." || raw == "" {
			return "", nil
		}
		if path.IsAbs(raw) || strings.ContainsAny(raw, "\\\x00\r\n") {
			return "", fmt.Errorf("invalid archive path %q", raw)
		}
		parts := strings.Split(raw, "/")
		for _, part := range parts {
			if part == ".." || part == "." || part == "" {
				return "", fmt.Errorf("invalid archive path %q", raw)
			}
		}
		if strip > 0 {
			if top == "" {
				top = parts[0]
			}
			if parts[0] != top {
				return "", fmt.Errorf("archive has multiple roots")
			}
		}
		if len(parts) <= strip {
			return "", nil
		}
		return strings.Join(parts[strip:], "/"), nil
	}
	add := func(raw string, mode os.FileMode, size int64, link string, hard bool, reader io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := normalize(raw)
		if err != nil {
			return err
		}
		if name == "" {
			if !mode.IsDir() {
				return fmt.Errorf("archive root is not a directory")
			}
			return nil
		}
		if seen[name] {
			return fmt.Errorf("duplicate archive path: %s", name)
		}
		seen[name] = true
		if len(seen) > 200000 || size < 0 || size > 1024*1024*1024 || total > 4*1024*1024*1024-size {
			return fmt.Errorf("archive exceeds extraction limits")
		}
		if mode.IsDir() {
			return root.MkdirAll(name, 0755)
		}
		if mode&os.ModeSymlink != 0 || hard {
			if hard {
				link, err = normalize(link)
				if err != nil || link == "" {
					return fmt.Errorf("invalid hard link: %s", name)
				}
			} else {
				if link == "" || path.IsAbs(link) || strings.ContainsAny(link, "\\\x00\r\n") {
					return fmt.Errorf("invalid archive link: %s", name)
				}
				target := path.Clean(path.Join(path.Dir(name), link))
				if target == ".." || strings.HasPrefix(target, "../") {
					return fmt.Errorf("escaping archive link: %s", name)
				}
			}
			links = append(links, struct {
				name, target string
				hard         bool
			}{name, link, hard})
			entries = append(entries, archiveEntry{name})
			return nil
		}
		if !mode.IsRegular() {
			return fmt.Errorf("unsupported archive entry: %s", name)
		}
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		perm := os.FileMode(0644)
		if mode.Perm()&0111 != 0 {
			perm = 0755
		}
		out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return err
		}
		count, copyErr := io.Copy(out, io.LimitReader(contextReader{ctx, reader}, size+1))
		err = errors.Join(copyErr, out.Sync(), out.Close())
		if err != nil {
			return err
		}
		if count != size {
			return fmt.Errorf("incomplete archive file: %s", name)
		}
		total += count
		entries = append(entries, archiveEntry{name})
		return nil
	}
	if bytes.HasPrefix(header, []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(f, info.Size())
		if err != nil {
			return nil, err
		}
		for _, member := range zr.File {
			if member.UncompressedSize64 > 1024*1024*1024 {
				return nil, fmt.Errorf("zip entry too large")
			}
			body, err := member.Open()
			if err != nil {
				return nil, err
			}
			link := ""
			if member.Mode()&os.ModeSymlink != 0 {
				data, readErr := io.ReadAll(io.LimitReader(body, 4097))
				if readErr != nil || len(data) > 4096 {
					body.Close()
					return nil, fmt.Errorf("invalid zip link")
				}
				link = string(data)
			}
			err = add(member.Name, member.Mode(), int64(member.UncompressedSize64), link, false, body)
			closeErr := body.Close()
			if err != nil || closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
		}
	} else {
		var reader io.Reader = f
		finish := func() error { return archiveTail(ctx, f) }
		if bytes.HasPrefix(header, []byte{0x1f, 0x8b}) {
			gz, err := gzip.NewReader(f)
			if err != nil {
				return nil, err
			}
			defer gz.Close()
			reader, finish = gz, func() error { return archiveTail(ctx, gz) }
		} else if bytes.Equal(header, []byte{0xfd, '7', 'z', 'X', 'Z', 0}) {
			// xz is the existing distro decompressor. There is no shell command
			// string or extraction subprocess; Go validates every tar entry.
			child, cancel := context.WithCancel(ctx)
			defer cancel()
			cmd := exec.CommandContext(child, "xz", "-dc")
			cmd.Stdin = f
			pipe, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			waited := false
			defer func() {
				if !waited {
					cancel()
					pipe.Close()
					cmd.Wait()
				}
			}()
			reader = pipe
			finish = func() error {
				readErr := archiveTail(ctx, pipe)
				if readErr != nil {
					cancel()
				}
				pipe.Close()
				err := cmd.Wait()
				waited = true
				return errors.Join(readErr, err)
			}
		}
		tr := tar.NewReader(contextReader{ctx, reader})
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			// git archive writes the revision as global PAX metadata, outside the payload tree.
			if h.Typeflag == tar.TypeXGlobalHeader {
				continue
			}
			if err := add(h.Name, h.FileInfo().Mode(), h.Size, h.Linkname, h.Typeflag == tar.TypeLink, tr); err != nil {
				return nil, err
			}
		}
		if finish != nil {
			if err := finish(); err != nil {
				return nil, err
			}
		}
	}
	for _, link := range links {
		if err := root.MkdirAll(path.Dir(link.name), 0755); err != nil {
			return nil, err
		}
		if link.hard {
			err = root.Link(link.target, link.name)
		} else {
			err = root.Symlink(link.target, link.name)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, link := range links {
		if _, err := root.Stat(link.name); err != nil {
			// Source recipes can assemble icons and aliases from separate trees.
			// Keep runtime bundles strict and reject escapes and loops everywhere.
			if source && !link.hard && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("unconfined or broken archive link %s: %w", link.name, err)
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("archive contains no payload")
	}
	return entries, nil
}

// Tar allows zero padding after its end marker. Bound this drain as well as the
// payload: an ignored second compressed stream must not consume unbounded work.
func archiveTail(ctx context.Context, reader io.Reader) error {
	const limit = 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, reader}, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit || len(bytes.Trim(data, "\x00")) != 0 {
		return fmt.Errorf("unexpected data after tar end marker")
	}
	return nil
}

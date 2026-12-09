package prebuilt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type FileOptions struct {
	URL, SHA256, Target, Member, MemberSHA256 string
	Marker, Identity                          string
	Mode                                      os.FileMode
	ReplaceLink, AllowUnmarked                bool
	Verify                                    func(string) error
}

type fileReceipt struct{ SHA256, Member, ContentSHA256, Target string }

func nonceName(prefix string) (string, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf(".%s-%x", prefix, nonce), nil
}

// writeRecord publishes metadata without following a final symlink. Records
// are hints checked against actual content, never proof by themselves.
func writeRecord(path string, data []byte, mode os.FileMode) error {
	parent, name := filepath.Dir(path), filepath.Base(path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	before, err := inspect(root, name)
	if err != nil || (before.Inode != 0 && !before.Mode.IsRegular()) {
		return fmt.Errorf("preserving nonregular record: %s", path)
	}
	if before.Inode != 0 {
		if current, err := readRecord(root, name, 1024*1024); err == nil && bytes.Equal(current, data) {
			return nil
		}
	}
	temp, err := nonceName("inir-record")
	if err != nil {
		return err
	}
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	after, err := inspect(root, name)
	if err != nil || !sameEntry(before, after) {
		return fmt.Errorf("record changed while preparing: %s", path)
	}
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// InstallFile verifies the complete download before an atomic file replacement.
// Archive receipts include the extracted file's hash; a legacy marker alone
// cannot hide a missing or corrupted program. On failure before publication the
// previous bytes remain; interrupted metadata publication is repaired on retry.
func InstallFile(ctx context.Context, o FileOptions) (bool, error) {
	if !filepath.IsAbs(o.Target) || !checksum.MatchString(o.SHA256) || (o.MemberSHA256 != "" && !checksum.MatchString(o.MemberSHA256)) || o.Mode&^0777 != 0 {
		return false, fmt.Errorf("invalid verified file request")
	}
	if o.Mode == 0 {
		o.Mode = 0644
	}
	if o.Member != "" && (!filepath.IsLocal(o.Member) || strings.ContainsAny(o.Member, "\\\x00\r\n") || filepath.Clean(o.Member) != o.Member) {
		return false, fmt.Errorf("invalid archive member")
	}
	if o.Member == "@sha256" && o.MemberSHA256 == "" {
		return false, fmt.Errorf("archive content selection requires a checksum")
	}
	if o.Marker != "" && (!filepath.IsAbs(o.Marker) || o.Identity == "" || strings.ContainsAny(o.Identity, "\x00\r\n")) {
		return false, fmt.Errorf("invalid provider marker")
	}
	parent, name := filepath.Dir(o.Target), filepath.Base(o.Target)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return false, err
	}
	location, err := os.Stat(parent)
	if err != nil {
		return false, err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return false, err
	}
	defer root.Close()
	lease, err := namedLock(ctx, root, "."+name+".inir.lock")
	if err != nil {
		return false, err
	}
	defer lease.Close()
	before, err := inspect(root, name)
	if err != nil || (before.Inode != 0 && !before.Mode.IsRegular() && !(o.ReplaceLink && before.Mode&os.ModeSymlink != 0)) {
		return false, fmt.Errorf("preserving nonregular provider target: %s", o.Target)
	}
	var marker []byte
	if o.Marker != "" {
		if st, err := os.Lstat(o.Marker); err == nil && !st.Mode().IsRegular() {
			return false, fmt.Errorf("preserving nonregular provider marker")
		}
		marker, err = os.ReadFile(o.Marker)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
	}
	want := o.SHA256
	if o.Member != "" {
		want = o.MemberSHA256
		if o.Marker != "" && o.MemberSHA256 == "" {
			data, _ := os.ReadFile(o.Marker + ".json")
			var receipt fileReceipt
			if json.Unmarshal(data, &receipt) == nil && receipt.SHA256 == o.SHA256 && receipt.Member == o.Member && receipt.Target == o.Target && checksum.MatchString(receipt.ContentSHA256) {
				want = receipt.ContentSHA256
			}
		}
	}
	record := func(hash string) error {
		if o.Marker == "" {
			return nil
		}
		receipt, err := json.Marshal(fileReceipt{o.SHA256, o.Member, hash, o.Target})
		if err != nil {
			return err
		}
		if err := writeRecord(o.Marker+".json", append(receipt, '\n'), 0644); err != nil {
			return err
		}
		return writeRecord(o.Marker, []byte(o.Identity+"\n"), 0644)
	}
	if before.Inode != 0 && want != "" && before.Hash == want && before.Mode.Perm() == o.Mode {
		if o.Verify != nil {
			if err := o.Verify(o.Target); err != nil {
				return false, err
			}
		}
		return false, record(before.Hash)
	}
	// A binary installed by a package or the user is not ours to replace.
	if before.Inode != 0 && o.Marker != "" && !o.AllowUnmarked {
		_, sha, ok := strings.Cut(strings.TrimSpace(string(marker)), ":")
		if !ok || !checksum.MatchString(sha) {
			return false, fmt.Errorf("preserving unowned provider executable: %s", o.Target)
		}
	}
	temp, err := nonceName("inir-file")
	if err != nil {
		return false, err
	}
	if err := root.Mkdir(temp, 0700); err != nil {
		return false, err
	}
	defer root.RemoveAll(temp)
	archive := filepath.Join(temp, "download")
	if err := download(ctx, root, o.URL, archive, o.SHA256); err != nil {
		return false, err
	}
	prepared := archive
	if o.Member != "" {
		unpacked := filepath.Join(temp, "unpacked")
		if err := root.Mkdir(unpacked, 0700); err != nil {
			return false, err
		}
		r, err := root.OpenRoot(unpacked)
		if err != nil {
			return false, err
		}
		_, err = extractArchive(ctx, filepath.Join(parent, archive), r, 0)
		member := o.Member
		if err == nil && member == "@sha256" {
			member, err = memberByHash(r, o.MemberSHA256)
		}
		r.Close()
		if err != nil {
			return false, err
		}
		prepared = filepath.Join(unpacked, member)
	}
	data, err := inspect(root, prepared)
	if err != nil || !data.Mode.IsRegular() || data.Size == 0 || (o.MemberSHA256 != "" && data.Hash != o.MemberSHA256) {
		return false, fmt.Errorf("invalid or missing verified member: %s", o.Member)
	}
	if err := root.Chmod(prepared, o.Mode); err != nil {
		return false, err
	}
	if o.Verify != nil {
		if err := o.Verify(filepath.Join(parent, prepared)); err != nil {
			return false, err
		}
	}
	// Raw executables do not pass through the archive extractor's fsync.
	// Persist both bytes and executable mode before publishing the filename
	// and its verification record.
	if err := syncPrepared(root, prepared); err != nil {
		return false, err
	}
	current, err := inspect(root, name)
	now, statErr := os.Stat(parent)
	if err != nil || !sameEntry(before, current) || statErr != nil || !os.SameFile(location, now) {
		return false, fmt.Errorf("provider target changed during download")
	}
	if o.Marker != "" {
		current, err := os.ReadFile(o.Marker)
		if (err != nil && !os.IsNotExist(err)) || !bytes.Equal(current, marker) {
			return false, fmt.Errorf("provider ownership changed during download")
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := root.Rename(prepared, name); err != nil {
		return false, err
	}
	dir, err := root.Open(".")
	if err != nil {
		return true, err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return true, err
	}
	if err := record(data.Hash); err != nil {
		return true, err
	}
	return true, nil
}

func memberByHash(root *os.Root, hash string) (string, error) {
	found := ""
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		file, err := inspect(root, name)
		if err != nil {
			return err
		}
		if file.Hash == hash {
			if found != "" {
				return fmt.Errorf("ambiguous verified archive member")
			}
			found = name
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("verified file is absent from archive")
	}
	return found, nil
}

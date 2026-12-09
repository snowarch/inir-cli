package prebuilt

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestArchiveFormatsAndVerifiedFont(t *testing.T) {
	var zipped bytes.Buffer
	writer := zip.NewWriter(&zipped)
	member, err := writer.Create("upstream/fonts/variable/Font[axes].ttf")
	if err != nil {
		t.Fatal(err)
	}
	font := []byte("verified font bytes")
	if _, err := member.Write(font); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "font.zip")
	target := filepath.Join(dir, "fonts/font.ttf")
	put(t, archive, zipped.Bytes(), 0644)
	o := FileOptions{URL: "file://" + archive, SHA256: fmtHash(zipped.Bytes()), Target: target, Member: "@sha256", MemberSHA256: fmtHash(font), Mode: 0644}
	if changed, err := InstallFile(context.Background(), o); err != nil || !changed {
		t.Fatalf("font: %v %v", changed, err)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	if changed, err := InstallFile(context.Background(), o); err != nil || changed {
		t.Fatalf("offline font: %v %v", changed, err)
	}

	tarGZ := runtimeArchive(t, testEntry{name: "source/main.txt", body: "source content"})
	gz, err := gzip.NewReader(bytes.NewReader(tarGZ))
	if err != nil {
		t.Fatal(err)
	}
	tarBytes, err := io.ReadAll(gz)
	gz.Close()
	if err != nil {
		t.Fatal(err)
	}
	formats := map[string][]byte{"tar": tarBytes, "gzip": tarGZ, "zip": zipped.Bytes()}
	if xz, err := exec.LookPath("xz"); err == nil {
		cmd := exec.Command(xz, "-c")
		cmd.Stdin = bytes.NewReader(tarBytes)
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		formats["xz"] = data
	}
	for name, data := range formats {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			archive := filepath.Join(base, "archive")
			dest := filepath.Join(base, "source")
			put(t, archive, data, 0644)
			if err := PrepareArchive(context.Background(), "file://"+archive, fmtHash(data), dest, 1); err != nil {
				t.Fatal(err)
			}
			if err := PrepareArchive(context.Background(), "file://"+archive, fmtHash(data), dest, 1); err == nil {
				t.Fatal("overwrote an existing source tree")
			}
			if err := PrepareArchive(context.Background(), "file://"+archive, fmtHash([]byte("wrong")), filepath.Join(base, "bad"), 1); err == nil {
				t.Fatal("accepted incorrect checksum")
			}
			if _, err := os.Lstat(filepath.Join(base, "bad")); !os.IsNotExist(err) {
				t.Fatal("published failed source")
			}
		})
	}
}

func TestArchiveTrailingDataAndTruncation(t *testing.T) {
	valid := runtimeArchive(t, testEntry{name: "source/file", body: "source"})
	var tail bytes.Buffer
	gz := gzip.NewWriter(&tail)
	if _, err := gz.Write(bytes.Repeat([]byte{0}, 1024*1024+1)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{valid[:len(valid)-4], append(append([]byte{}, valid...), tail.Bytes()...)} {
		dir := t.TempDir()
		archive := filepath.Join(dir, "archive")
		target := filepath.Join(dir, "result")
		put(t, archive, data, 0644)
		if err := PrepareArchive(context.Background(), "file://"+archive, fmtHash(data), target, 1); err == nil {
			t.Fatal("accepted incomplete or unbounded trailing stream")
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatal("published invalid source")
		}
	}
}

func TestSnapshotValidationDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "links")
	o := Options{DataHome: filepath.Join(dir, "absent"), Pins: filepath.Join(dir, "pins")}
	put(t, snapshot, []byte("runtime \naccel \nfiles \n"), 0600)
	if err := RestoreLinks(context.Background(), o, snapshot, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(o.DataHome); !os.IsNotExist(err) {
		t.Fatal("read-only validation created a data home")
	}
	journal := filepath.Join(o.DataHome, "inir", linksJournal)
	put(t, journal, []byte("pending"), 0600)
	if err := RestoreLinks(context.Background(), o, snapshot, true); err == nil {
		t.Fatal("ignored pending recovery")
	}
	if data, _ := os.ReadFile(journal); string(data) != "pending" {
		t.Fatal("validation modified recovery state")
	}
}

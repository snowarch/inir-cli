package prebuilt

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

type archiveEntry struct {
	name string
}

func addonPath(name string, directory bool) bool {
	for _, prefix := range []string{"qml/QtWebEngine", "qml/QtWebChannel", "translations/qtwebengine_locales", "share/licenses"} {
		if strings.HasPrefix(name, prefix+"/") || (directory && (name == prefix || strings.HasPrefix(prefix, name+"/"))) {
			return true
		}
	}
	if directory {
		return name == "lib" || name == "libexec" || name == "resources"
	}
	switch name {
	case "lib/libQt6Positioning.so.6", "lib/libQt6WebChannel.so.6", "lib/libQt6WebChannelQuick.so.6",
		"lib/libQt6WebEngineCore.so.6", "lib/libQt6WebEngineQuick.so.6", "lib/libQt6WebEngineQuickDelegatesQml.so.6",
		"libexec/QtWebEngineProcess", "libexec/qt.conf",
		"resources/icudtl.dat", "resources/qtwebengine_devtools_resources.pak", "resources/qtwebengine_resources.pak",
		"resources/qtwebengine_resources_100p.pak", "resources/qtwebengine_resources_200p.pak", "resources/v8_context_snapshot.bin":
		return true
	}
	return false
}

func unpack(ctx context.Context, parent *os.Root, archive, dest string) ([]archiveEntry, error) {
	file, err := parent.Open(archive)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	root, err := parent.OpenRoot(dest)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	tr := tar.NewReader(contextReader{ctx, gz})
	seen := map[string]bool{}
	var entries []archiveEntry
	var total int64
	top := ""
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		raw := strings.TrimSuffix(h.Name, "/")
		if path.IsAbs(raw) || strings.ContainsAny(raw, "\\\x00\r\n") {
			return nil, fmt.Errorf("invalid add-on archive path: %q", h.Name)
		}
		for _, segment := range strings.Split(raw, "/") {
			if segment == ".." || segment == "" {
				return nil, fmt.Errorf("invalid add-on archive path: %q", h.Name)
			}
		}
		prefix, name, nested := strings.Cut(raw, "/")
		if top == "" {
			top = prefix
		}
		if prefix != top {
			return nil, fmt.Errorf("add-on archive has multiple roots")
		}
		if !nested {
			if h.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("add-on archive has no containing directory")
			}
			continue
		}
		if name != path.Clean(name) || seen[name] || !addonPath(name, h.Typeflag == tar.TypeDir) {
			return nil, fmt.Errorf("unexpected or duplicate add-on path: %s", name)
		}
		seen[name] = true
		if len(seen) > 10000 || h.Size < 0 || h.Size > 1024*1024*1024 || total > 2*1024*1024*1024-h.Size {
			return nil, fmt.Errorf("add-on archive exceeds its size limit")
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0755); err != nil {
				return nil, err
			}
		case tar.TypeReg, tar.TypeRegA:
			total += h.Size
			if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
				return nil, err
			}
			mode := os.FileMode(0644)
			if h.Mode&0111 != 0 {
				mode = 0755
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return nil, err
			}
			count, copyErr := io.Copy(f, contextReader{ctx, tr})
			err = errors.Join(copyErr, f.Sync(), f.Close())
			if err != nil || count != h.Size {
				return nil, fmt.Errorf("incomplete add-on file %s: %w", name, err)
			}
			entries = append(entries, archiveEntry{name})
		default:
			return nil, fmt.Errorf("unsupported add-on entry type at %s", name)
		}
	}
	if _, err := io.Copy(io.Discard, contextReader{ctx, gz}); err != nil {
		return nil, err
	}
	if !filesPresent(root, "qs-rs-webengine") {
		return nil, fmt.Errorf("incomplete WebEngine add-on archive")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries, nil
}

func filesPresent(root *os.Root, name string) bool {
	if name != "qs-rs-webengine" {
		return false
	}
	for _, file := range []string{"qml/QtWebEngine/qmldir", "qml/QtWebChannel/qmldir", "lib/libQt6WebEngineCore.so.6", "libexec/qt.conf", "resources/qtwebengine_resources.pak", "libexec/QtWebEngineProcess"} {
		info, err := root.Stat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || (file == "libexec/QtWebEngineProcess" && info.Mode().Perm()&0111 == 0) {
			return false
		}
	}
	return true
}

func FilesPresent(name, dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	if _, err := root.Lstat(journalName); !os.IsNotExist(err) {
		return false
	}
	return filesPresent(root, name)
}

func identity(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !os.SameFile(a, b) || a.Mode() != b.Mode() || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	x, xok := a.Sys().(*syscall.Stat_t)
	y, yok := b.Sys().(*syscall.Stat_t)
	return !xok || !yok || x.Ctim == y.Ctim
}

func realParents(root *os.Root, name string) error {
	for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.IsDir() {
			return fmt.Errorf("preserving linked or non-directory runtime path: %s", dir)
		}
	}
	return nil
}

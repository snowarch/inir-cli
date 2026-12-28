package prebuilt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/snowarch/inir-cli/internal/events"
	"github.com/snowarch/inir-cli/internal/netdown"
)

var ErrDownload = errors.New("could not download or verify the pinned artifact")

type Part struct {
	Repo, Dest, Version, File, Sha256, With, Arch, When, Title string
}

type Manifest struct {
	Manifest, Fallback string
	Parts              map[string]Part
	CLI                struct {
		Version string
		Sha256  map[string]string
	}
}

type Options struct {
	Pins, DataHome, From, Store string
	Config, Want                string
	// Preparing allows a base update to add files to its verified staged parent.
	// Interactive add-on repair always requires the active parent.
	Preparing bool
	Disabled  bool
	Out       io.Writer
}

var component = regexp.MustCompile("^[A-Za-z0-9._+-]+$")
var checksum = regexp.MustCompile("^[0-9a-f]{64}$")

func validComponent(value string) bool {
	return component.MatchString(value) && value != "." && value != ".."
}

func ReadManifest(path string) (Manifest, []byte, error) {
	var pins Manifest
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return pins, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1024*1024 {
		return pins, nil, fmt.Errorf("not a regular runtime pin manifest: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 1024*1024+1))
	if err == nil && len(data) > 1024*1024 {
		err = fmt.Errorf("runtime pin manifest is too large")
	}
	if err == nil {
		err = json.Unmarshal(data, &pins)
	}
	return pins, data, err
}

func (pins Manifest) addon(name string) (Part, Part, error) {
	part, ok := pins.Parts[name]
	parent := pins.Parts[part.With]
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if part.Arch == "" {
		part.Arch = "x86_64"
	}
	if !ok || name != "qs-rs-webengine" || part.With != "qs-rs" || part.Dest != "runtime" ||
		parent.Dest != part.Dest || !validComponent(parent.Version) || !validComponent(part.File) ||
		!checksum.MatchString(part.Sha256) || !checksum.MatchString(parent.Sha256) || arch == "" || part.Arch != arch {
		return part, parent, fmt.Errorf("no compatible pinned %s add-on", name)
	}
	return part, parent, nil
}

func openURL(ctx context.Context, raw string) (io.ReadCloser, bool, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false, err
	}
	if u.Scheme == "file" && (u.Host == "" || u.Host == "localhost") && u.RawQuery == "" && u.Fragment == "" {
		if !filepath.IsAbs(u.Path) {
			return nil, false, fmt.Errorf("expected an absolute mirror file")
		}
		f, err := os.OpenFile(u.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			info, statErr := f.Stat()
			if statErr != nil || !info.Mode().IsRegular() {
				f.Close()
				return nil, false, fmt.Errorf("not a regular mirror file")
			}
		}
		return f, false, err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, false, fmt.Errorf("unsupported runtime download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", "inir-cli")
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		message := netdown.Cause(resp)
		if message == "" {
			message = fmt.Sprintf("HTTP %d from %s", resp.StatusCode, u.Hostname())
		}
		return nil, resp.StatusCode >= 500 || resp.StatusCode == 429, errors.New(message)
	}
	return sizedBody{resp.Body, resp.ContentLength}, true, nil
}

// sizedBody is an answer whose server said how long it is, for whoever shows progress.
type sizedBody struct {
	io.ReadCloser
	size int64
}

func (o Options) addonURL(ctx context.Context, pins Manifest, name string, part, parent Part) (string, error) {
	if o.From != "" {
		from := o.From
		if filepath.IsAbs(from) {
			from = (&url.URL{Scheme: "file", Path: from}).String()
		}
		return url.JoinPath(from, part.File)
	}
	template := pins.Fallback
	if pins.Manifest != "" {
		child, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if body, _, err := openURL(child, pins.Manifest); err == nil {
			data, err := io.ReadAll(io.LimitReader(body, 256*1024+1))
			body.Close()
			var locations struct{ Parts map[string]string }
			if err == nil && len(data) <= 256*1024 && json.Unmarshal(data, &locations) == nil && locations.Parts[name] != "" {
				template = locations.Parts[name]
			}
		}
	}
	if template == "" {
		return "", fmt.Errorf("no download location for %s", name)
	}
	return strings.NewReplacer("{repo}", part.Repo, "{version}", parent.Version, "{file}", part.File).Replace(template), nil
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func download(ctx context.Context, root *os.Root, raw, target, want string) error {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		f, err := root.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		body, retry, err := openURL(ctx, raw)
		sum := sha256.New()
		if err == nil {
			var count, size int64
			if s, ok := body.(sizedBody); ok {
				size = s.size
			}
			meter, end := events.Download(ctx, partName(ctx, raw), size)
			count, err = io.Copy(io.MultiWriter(f, sum, meter), io.LimitReader(contextReader{ctx, body}, 1024*1024*1024+1))
			body.Close()
			end(err == nil)
			if count > 1024*1024*1024 {
				err, retry = fmt.Errorf("runtime archive is too large"), false
			}
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil && fmt.Sprintf("%x", sum.Sum(nil)) != want {
			return fmt.Errorf("%w: checksum mismatch", ErrDownload)
		}
		if err == nil {
			return nil
		}
		last = err
		if !retry || ctx.Err() != nil || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrDownload, ctx.Err())
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}
	return fmt.Errorf("%w: %w", ErrDownload, last)
}

type partKey struct{}

// partName is how a download is called on screen: the part it is, or its file.
func partName(ctx context.Context, raw string) string {
	if name, ok := ctx.Value(partKey{}).(string); ok {
		return name
	}
	return path.Base(raw)
}

func samePins(path string, before []byte) error {
	_, after, err := ReadManifest(path)
	if err != nil || !bytes.Equal(before, after) {
		return fmt.Errorf("installed runtime pins changed during add-on installation")
	}
	return nil
}

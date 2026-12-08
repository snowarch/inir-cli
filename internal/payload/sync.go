package payload

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func (t *Tree) FilterInstalled(input io.Reader) ([]byte, error) {
	var out bytes.Buffer
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF && len(data) != 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for scanner.Scan() {
		line := scanner.Text()
		kind, name := byte(0), line
		if len(line) > 1 && line[1] == '\t' {
			kind, name = line[0], line[2:]
		}
		if name == "" {
			continue
		}
		if !relative(name) {
			return nil, fmt.Errorf("invalid installed runtime path: %q", name)
		}
		if kind != 'd' && !t.rules.excludes(name, true) {
			fmt.Fprintln(&out, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if err := t.unchanged(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func resolveMissing(name string) (string, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	parent := filepath.Dir(name)
	if parent == name {
		return "", err
	}
	resolved, err = resolveMissing(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(name)), nil
}

func (t *Tree) separate(target string) (string, bool, error) {
	if target == "" {
		return "", false, errors.New("--target is required")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", false, err
	}
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", false, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	abs, err = resolveMissing(abs)
	if err != nil {
		return "", false, err
	}
	return abs, abs != "/" && !beneath(abs, t.name) && !beneath(t.name, abs), nil
}

func (t *Tree) RetireCheckout(ctx context.Context, target, stateHome string, output io.Writer) error {
	target, separate, err := t.separate(target)
	if err != nil || !separate {
		return err
	}
	if err := t.unchanged(); err != nil {
		return err
	}
	git := filepath.Join(target, ".git")
	if _, err := os.Lstat(git); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !filepath.IsAbs(stateHome) {
		return errors.New("checkout archive requires an absolute state directory")
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	destination := filepath.Join(stateHome, "quickshell", "backups", fmt.Sprintf("runtime-git-%s-%x", time.Now().Format("20060102-150405"), suffix))
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "mv", "--no-clobber", "--no-target-directory", "--", git, destination)
	if out, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("cannot archive installed checkout: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if _, err := os.Lstat(git); !errors.Is(err, os.ErrNotExist) {
		return errors.New("installed checkout was not archived")
	}
	if _, err := os.Lstat(destination); err != nil {
		return fmt.Errorf("cannot verify archived checkout: %w", err)
	}
	_, err = fmt.Fprintf(output, "Moved the installed copy's old .git to %s; updates now come from %s\n", destination, t.name)
	return err
}

func (t *Tree) Copy(ctx context.Context, target, stateHome string, delete bool, format string, output, stderr io.Writer) error {
	entries, err := t.scan(ctx, nil)
	if err != nil {
		return err
	}
	target, separate, err := t.separate(target)
	if err != nil {
		return err
	}
	if !separate {
		return errors.New("destination must be a separate installed directory")
	}
	args := []string{"-a", "--chmod=u+w"}
	modules := filepath.Join(target, "modules")
	err = filepath.WalkDir(modules, func(name string, item fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && name == modules {
			return nil
		}
		if err != nil {
			return err
		}
		if name == modules || item.Type()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(target, name)
		if err != nil || !relative(rel) {
			return fmt.Errorf("invalid installed plugin link: %s", name)
		}
		if _, err := t.root.Lstat(rel); errors.Is(err, os.ErrNotExist) {
			args = append(args, "--filter=P /"+escapeFilter(rel))
		} else if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	filters, err := t.Filters("")
	if err != nil {
		return err
	}
	args = append(args, filters...)
	if info, err := t.root.Stat("shell.qml"); err == nil && info.ModTime().Unix() == 1 {
		args = append(args, "--checksum")
	}
	if delete {
		args = append(args, "--delete")
	}
	if format != "" {
		args = append(args, "--out-format="+format)
	}
	for _, e := range entries {
		if !strings.Contains(e.name, "/") && !e.info.IsDir() && strings.HasSuffix(e.name, ".qml") {
			args = append(args, "--include=/"+escapeFilter(e.name))
		}
	}
	for _, file := range t.files {
		args = append(args, "--include=/"+escapeFilter(file))
	}
	for _, dir := range t.dirs {
		args = append(args, "--include=/"+escapeFilter(dir)+"/***")
	}
	args = append(args, "--exclude=/*", "--", t.name+"/", target+"/")
	if err := t.verify(ctx, entries, nil); err != nil {
		return err
	}
	if err := t.RetireCheckout(ctx, target, stateHome, output); err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "rsync", args...)
	command.Stdout, command.Stderr = output, stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("runtime sync: %w", err)
	}
	return t.verify(ctx, entries, nil)
}

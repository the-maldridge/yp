package template

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/the-maldridge/yp/internal/command"
	"github.com/the-maldridge/yp/internal/config"
)

const (
	checkTimeout  = 30 * time.Second
	reloadTimeout = time.Minute
	maxCrashes    = 3
)

// file is the destination of a template.
type file struct {
	config.Template
	// path is Dest with symbolic links followed, so that a link stays one.
	path string
}

func newFile(t config.Template) *file {
	f := &file{Template: t, path: t.Dest}
	if p, err := filepath.EvalSymlinks(t.Dest); err == nil {
		f.path = p
	}
	// Left by an agent that was killed while writing.
	old, _ := filepath.Glob(f.hidden("new-*"))
	for _, p := range old {
		os.Remove(p)
	}
	return f
}

// hidden names a file of ours beside the destination.
func (f *file) hidden(what string) string {
	dir, base := filepath.Split(f.path)
	return dir + ".yp-" + base + "-" + what
}

// write makes the destination hold text, and reports whether it had to change.
// The new file is checked before it takes the old one's place.
func (f *file) write(ctx context.Context, text string) (changed bool, err error) {
	mode, uid, gid := fs.FileMode(0o644), -1, -1
	info, err := os.Stat(f.path)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("%s is not a regular file", f.path)
		}
		mode = info.Mode().Perm()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if m, ok := f.FileMode(); ok {
		mode = m
	}
	if info != nil {
		old, err := os.ReadFile(f.path)
		if err == nil && string(old) == text {
			if info.Mode().Perm() != mode {
				return false, os.Chmod(f.path, mode)
			}
			return false, nil
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), filepath.Base(f.hidden("new-*")))
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name()) // fails once it has been renamed
	_, err = tmp.WriteString(text)
	if err == nil && uid >= 0 && (uid != os.Geteuid() || gid != os.Getegid()) {
		err = tmp.Chown(uid, gid)
	}
	if err == nil {
		err = tmp.Chmod(mode) // after chown, which can clear bits
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if len(f.Check) > 0 {
		argv := make([]string, len(f.Check))
		for i, a := range f.Check {
			argv[i] = strings.ReplaceAll(a, config.CheckFile, tmp.Name())
		}
		if err := run(ctx, "check", argv, checkTimeout); err != nil {
			return false, err
		}
	}
	if len(f.Reload) > 0 {
		// Survives the agent, so that one that stops before the reload has
		// worked leaves it to the next.
		if err := os.WriteFile(f.hidden("reload"), nil, 0o600); err != nil {
			return false, err
		}
	}
	return true, os.Rename(tmp.Name(), f.path)
}

// reloadDue reports whether the file has changed since the last reload worked.
func (f *file) reloadDue() bool {
	_, err := os.Stat(f.hidden("reload"))
	return err == nil && len(f.Reload) > 0
}

func (f *file) reload(ctx context.Context) error {
	if err := run(ctx, "reload", f.Reload, reloadTimeout); err != nil {
		return err
	}
	return os.Remove(f.hidden("reload"))
}

func run(ctx context.Context, what string, argv []string, timeout time.Duration) error {
	// An agent that stops lets a reload finish.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if code, out := command.Run(ctx, argv, 2048); code != 0 {
		if ctx.Err() != nil {
			out = strings.TrimSpace(fmt.Sprintf("timed out after %v %s", timeout, out))
		}
		return fmt.Errorf("%s command failed: %s", what, out)
	}
	return nil
}

// begin records that a source is about to be rendered, and end that it has
// been. Some mistakes in a template still kill the process. The record lets
// the next agent see that, and after maxCrashes in a row leave the template
// alone until it is edited, so that the host does not stay out of the catalog.
func (f *file) begin(source string) error {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
	crashes := 0
	if b, err := os.ReadFile(f.hidden("rendering")); err == nil {
		var was string
		fmt.Sscan(string(b), &was, &crashes)
		if was != sum {
			crashes = 0
		}
	}
	if crashes >= maxCrashes {
		return fmt.Errorf("the agent died %d times while rendering this template; it will not be tried again until it is edited (or %s is removed)",
			crashes, f.hidden("rendering"))
	}
	return os.WriteFile(f.hidden("rendering"), fmt.Appendf(nil, "%s %d\n", sum, crashes+1), 0o600)
}

func (f *file) end() { os.Remove(f.hidden("rendering")) }

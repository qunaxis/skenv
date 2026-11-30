package skills

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/qunaxis/skenv/internal/features/skills/state"
	"github.com/qunaxis/skenv/internal/model/agents"
)

// isClaudeSynced reports whether p is ~/.claude/skills/synced (or the same
// under $CLAUDE_CONFIG_DIR), which skenv never touches (N1).
func (e *UserScope) isClaudeSynced(p string) bool {
	for _, a := range agents.Table(e.env.Home, e.env.Getenv) {
		if a.Name == "claude" && p == filepath.Join(a.Skills, "synced") {
			return true
		}
	}
	return false
}

// owned reports whether p is recorded in the state and still is what skenv
// created there: a symlink for links, a directory with a .skenv marker for
// vendored skills. Anything else put there since is the user's (N1).
func (e *UserScope) owned(p string) bool {
	entry, ok := e.state.Managed[p]
	if !ok {
		return false
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	switch entry.Kind {
	case state.Link, state.File:
		return fi.Mode()&fs.ModeSymlink != 0
	case state.VendorDir:
		return fi.IsDir() && fileExists(filepath.Join(p, markerName))
	}
	return false
}

// claim makes p available for a managed path of skill. It returns false
// when p is an unmanaged path that may not be replaced (a conflict,
// reported as an error), and true when p is absent, managed, or was moved
// to the backup directory under --adopt.
func (e *UserScope) claim(p, skill string) bool {
	if e.isClaudeSynced(p) {
		e.errorf("%s is managed by Claude and never touched by skenv", e.displayPath(p))
		return false
	}
	if e.manifest.IsUnmanaged(filepath.Base(p)) {
		e.errorf("%s matches user.unmanaged and is never touched by skenv", e.displayPath(p))
		return false
	}
	return e.claimPath(p, fmt.Sprintf("skill %q", skill))
}

// claimPath is claim without the rules of the skill directories; what
// names the managed path in the conflict error.
func (e *UserScope) claimPath(p, what string) bool {
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) || e.owned(p) {
		return true
	}
	if !e.opts.Adopt {
		e.errorf("conflict: %s exists and is not managed by skenv (%s); inspect it, then rerun with --adopt to move it to %s and replace it",
			e.displayPath(p), what, e.displayPath(e.layout.Backup()))
		return false
	}
	if err := e.backup(p); err != nil {
		e.errorf("adopt %s: %v", e.displayPath(p), err)
		return false
	}
	return true
}

// backup moves p to its backupPath.
func (e *scope) backup(p string) error {
	dst := e.backupPath(p)
	e.changef("adopt %s (old content → %s)", e.displayPath(p), e.displayPath(dst))
	if e.opts.DryRun {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(p, dst); err != nil {
		return fmt.Errorf("move to backup: %w", err)
	}
	return nil
}

// placeSymlink creates or replaces the managed symlink p → dest atomically
// (temporary name + rename, N2) and records it as entry. The caller has
// claimed p.
func (e *UserScope) placeSymlink(p, dest string, entry state.Entry) error {
	fi, err := os.Lstat(p)
	if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if cur, _ := os.Readlink(p); cur == dest {
			e.manage(p, entry)
			return nil
		}
	}
	e.changef("link %s → %s", e.displayPath(p), dest)
	if e.opts.DryRun {
		return nil
	}
	if err := symlinkAtomic(p, dest); err != nil {
		return err
	}
	e.manage(p, entry)
	return nil
}

// symlinkAtomic makes p a symlink to dest: a temporary name, then a rename
// over whatever is at p (a directory is swapped out and removed).
func symlinkAtomic(p, dest string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), fmt.Sprintf(".skenv-tmp-%s-%d", filepath.Base(p), os.Getpid()))
	_ = os.Remove(tmp)
	if err := os.Symlink(dest, tmp); err != nil {
		return err
	}
	if err := replace(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// replace renames src over dst. A directory at dst (a previously vendored
// skill), or anything at dst when src is a directory, cannot be renamed
// over, so it is moved aside first and removed after the swap.
func replace(src, dst string) error {
	fi, err := os.Lstat(dst)
	if err != nil {
		return os.Rename(src, dst)
	}
	if !fi.IsDir() {
		// A symlink or a file can be renamed over, except by a directory
		// (a copy replacing a link, after storage.dir moved).
		if si, serr := os.Lstat(src); serr != nil || !si.IsDir() {
			return os.Rename(src, dst)
		}
	}
	old := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".skenv-old-%s-%d", filepath.Base(dst), os.Getpid()))
	_ = os.RemoveAll(old)
	if err := os.Rename(dst, old); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	return os.RemoveAll(old)
}

// removeManaged deletes a managed path after checking it still looks like
// something skenv created; otherwise it only forgets it.
func (e *UserScope) removeManaged(p string, entry state.Entry) {
	if e.manifest.IsUnmanaged(filepath.Base(p)) {
		e.warnf("%s matches user.unmanaged; leaving it in place and forgetting it", e.displayPath(p))
		if !e.opts.DryRun {
			e.unmanage(p)
		}
		return
	}
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		if !e.opts.DryRun {
			e.unmanage(p)
		}
		return
	}
	if err != nil {
		e.errorf("remove %s: %v", e.displayPath(p), err)
		return
	}
	if !e.owned(p) {
		e.warnf("%s was recorded as managed but has been replaced by something else; leaving it in place and forgetting it", e.displayPath(p))
		if !e.opts.DryRun {
			e.unmanage(p)
		}
		return
	}
	if entry.Kind == state.File {
		e.changef("remove %s (no longer in user.files)", e.displayPath(p))
	} else {
		why := "is no longer in the manifest"
		if r, ok := e.unselected[entry.Skill]; ok {
			why = "is " + r
		}
		e.changef("remove %s (skill %q %s)", e.displayPath(p), entry.Skill, why)
	}
	if e.opts.DryRun {
		return
	}
	if err := os.RemoveAll(p); err != nil {
		e.errorf("remove %s: %v", e.displayPath(p), err)
		return
	}
	e.unmanage(p)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// copyTree copies the directory src to dst (which must not exist), keeping
// file modes and symlinks and skipping .git.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if d.Name() == ".git" && p != src {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			return copyFile(p, target, info.Mode().Perm())
		}
		return nil
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

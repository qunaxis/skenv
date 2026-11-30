package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"

	"github.com/qunaxis/skenv/internal/features/skills/state"
)

// FileLink is an entry of user.files resolved on this machine.
type FileLink struct {
	Link   string // where the symlink goes
	Source string // the absolute path of the file it points to
}

// files lists user.files with resolved paths, sorted by link path.
func (e *UserScope) files() []FileLink {
	out := make([]FileLink, 0, len(e.manifest.Files))
	for _, link := range slices.Sorted(maps.Keys(e.manifest.Files)) {
		out = append(out, FileLink{
			Link:   e.manifest.Path(e.env.Home, link),
			Source: e.manifest.Path(e.env.Home, e.manifest.Files[link]),
		})
	}
	return out
}

// linkFiles makes each link of user.files a symlink to its file. The
// destination is absolute: the link lives outside the repository, so a
// relative one would only obscure where it points.
func (e *UserScope) linkFiles() {
	for _, f := range e.files() {
		if fi, err := os.Stat(f.Source); err != nil || fi.IsDir() {
			why := "is a directory"
			if err != nil {
				why = "does not exist"
				if !errors.Is(err, fs.ErrNotExist) {
					why = err.Error()
				}
			}
			e.errorf("link %s: %s %s (user.files)", e.displayPath(f.Link), e.displayPath(f.Source), why)
			continue
		}
		if !e.claimPath(f.Link, "file link of user.files") {
			continue
		}
		if err := e.placeSymlink(f.Link, f.Source, state.Entry{Kind: state.File}); err != nil {
			e.errorf("link %s: %v", e.displayPath(f.Link), err)
		}
	}
}

// doctorFiles reports the links of user.files that are missing, not
// managed, or not pointing at their file.
func (e *UserScope) doctorFiles(add func(class, skill, p, detail string)) {
	for _, f := range e.files() {
		if _, err := os.Lstat(f.Link); err != nil {
			add(ClassMissing, "", f.Link, fmt.Sprintf("file link to %s is missing; run `skenv sync`", e.displayPath(f.Source)))
			continue
		}
		e.checkLink(f.Link, f.Source, "", add)
	}
}

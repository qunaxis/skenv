package cli

import (
	"os"
	"strings"
	"testing"
)

const filesManifest = `
[user.files]
"~/.claude/CLAUDE.md"   = "global/AGENTS.md"
"~/.pi/agent/AGENTS.md" = "global/AGENTS.md"
`

// standardWithFiles is the standard world whose manifest links
// global/AGENTS.md of the skills repository into two places. It returns
// the vendor HEAD.
func (w *world) standardWithFiles() string {
	w.t.Helper()
	rev := w.standard(filesManifest)
	w.push("me/skills", map[string]string{"global/AGENTS.md": "# rules\n"}, "feat: global rules")
	return rev
}

// sync links each entry of user.files to its file with an absolute path,
// records it, and a second sync changes nothing.
func TestSyncLinksFiles(t *testing.T) {
	w := newWorld(t)
	w.standardWithFiles()
	out, _ := w.cloneSync("me/skills", "~/"+ownPath)
	src := w.path(ownPath + "/global/AGENTS.md")
	for _, link := range []string{".claude/CLAUDE.md", ".pi/agent/AGENTS.md"} {
		if got := w.readlink(link); got != src {
			t.Errorf("%s -> %s, want %s", link, got, src)
		}
		if !strings.Contains(out, "link ~/"+link+" → "+src) {
			t.Errorf("sync does not report the link of %s:\n%s", link, out)
		}
	}
	if st := readFile(t, w.path(".local/state/skenv/state.json")); !strings.Contains(st, `"kind": "file"`) {
		t.Errorf("state does not record the file links:\n%s", st)
	}
	if out, _ := w.mustRun(0, "sync"); strings.TrimSpace(out) != "sync: up to date" {
		t.Errorf("second sync:\n%s", out)
	}
	if out, _ := w.mustRun(0, "doctor"); !strings.Contains(out, "and 2 files match") {
		t.Errorf("doctor:\n%s", out)
	}
}

// A file already at a link path is a conflict until --adopt moves it to
// the backup directory; doctor reports it meanwhile.
func TestSyncFileConflict(t *testing.T) {
	w := newWorld(t)
	w.standardWithFiles()
	writeFile(t, w.path(".claude/CLAUDE.md"), "my own rules\n")
	w.mustRun(0, "clone", "me/skills", "~/"+ownPath)
	_, errOut := w.mustRun(1, "sync")
	if !strings.Contains(errOut, "conflict: ~/.claude/CLAUDE.md exists and is not managed by skenv (file link of user.files)") {
		t.Errorf("sync stderr:\n%s", errOut)
	}
	if got := readFile(t, w.path(".claude/CLAUDE.md")); got != "my own rules\n" {
		t.Errorf("the file was changed: %q", got)
	}
	out, _ := w.mustRun(1, "doctor")
	if !strings.Contains(out, "conflict") || !strings.Contains(out, "~/.claude/CLAUDE.md") {
		t.Errorf("doctor:\n%s", out)
	}
	w.mustRun(0, "sync", "--adopt")
	if got := w.readlink(".claude/CLAUDE.md"); got != w.path(ownPath+"/global/AGENTS.md") {
		t.Errorf("after --adopt: -> %s", got)
	}
	w.mustRun(0, "doctor")
}

// doctor reports a missing or redirected file link; a file that left the
// manifest is removed by sync, a missing source is an error.
func TestFilesDoctorAndPrune(t *testing.T) {
	w := newWorld(t)
	rev := w.standardWithFiles()
	w.cloneSync("me/skills", "~/"+ownPath)
	if err := os.Remove(w.path(".pi/agent/AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	out, _ := w.mustRun(1, "doctor")
	if !strings.Contains(out, "missing") || !strings.Contains(out, "~/.pi/agent/AGENTS.md") {
		t.Errorf("doctor after removing a link:\n%s", out)
	}
	w.mustRun(0, "link")
	w.push("me/skills", map[string]string{
		"skenv.toml": manifestText(rev, "") + `
[user.files]
"~/.claude/CLAUDE.md" = "global/AGENTS.md"
"~/.codex/AGENTS.md"  = "global/MISSING.md"
`,
	}, "chore: change files")
	out, errOut := w.mustRun(1, "sync")
	if !strings.Contains(out, "remove ~/.pi/agent/AGENTS.md (no longer in user.files)") {
		t.Errorf("sync does not remove the dropped link:\n%s", out)
	}
	if w.exists(".pi/agent/AGENTS.md") {
		t.Error("the dropped link is still there")
	}
	if !strings.Contains(errOut, "global/MISSING.md does not exist") {
		t.Errorf("sync stderr:\n%s", errOut)
	}
}

// A link path must be in the home directory or absolute.
func TestFilesRelativeLinkIsAnError(t *testing.T) {
	w := newWorld(t)
	w.standard(`
[user.files]
"notes/AGENTS.md" = "global/AGENTS.md"
`)
	_, errOut := w.mustRun(2, "clone", "me/skills", "~/"+ownPath)
	if !strings.Contains(errOut, `user.files."notes/AGENTS.md": the link path must start with "~/" or be absolute`) {
		t.Errorf("stderr:\n%s", errOut)
	}
}

package skills

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/qunaxis/skenv/internal/features/skills/state"
	"github.com/qunaxis/skenv/internal/model/skenvfile"
	"github.com/qunaxis/skenv/internal/platform/gitx"
)

// Discrepancy classes reported by doctor.
const (
	ClassMissing       = "missing"
	ClassExtraManaged  = "extra-managed"
	ClassUnmanaged     = "unmanaged"
	ClassWrongRev      = "wrong-rev"
	ClassBrokenLink    = "broken-link"
	ClassConflict      = "conflict"
	ClassDirty         = "dirty"
	ClassUnpushed      = "unpushed"
	ClassBehind        = "behind"
	ClassAgentMismatch = "agent-mismatch"
	// The manifest checkout is not the working copy its checkout names.
	ClassManifestCheckout = "manifest-checkout"
	// A checkout_dir that is not a working copy of the declared repo.
	ClassWrongOrigin = "wrong-origin"
	// A checkout on another branch than the one sync keeps it on.
	ClassWrongBranch = "wrong-branch"
	// In a project.
	ClassModified     = "modified"
	ClassBrokenMirror = "broken-mirror"
	ClassMirrorDrift  = "mirror-drift"
)

// Issue is one discrepancy between the machine and the manifest.
type Issue struct {
	Class  string `json:"class"`
	Skill  string `json:"skill,omitempty"`
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

// DoctorReport is the result of Doctor.
type DoctorReport struct {
	OK       bool     `json:"ok"`
	Manifest string   `json:"manifest"`
	Store    string   `json:"store"`
	Targets  []string `json:"targets"`
	Skills   int      `json:"skills"`
	Files    int      `json:"files"`
	Issues   []Issue  `json:"issues"`
	Warnings []string `json:"warnings"`
}

// Doctor compares the machine with the manifest. It changes no skill, link
// or file, but runs `git fetch` in the checkouts.
func (e *UserScope) Doctor(asJSON bool) (int, error) {
	r := &DoctorReport{Manifest: e.displayPath(e.manifestPath), Store: e.displayPath(e.store), Issues: []Issue{}, Warnings: []string{}}
	for _, t := range e.targets {
		r.Targets = append(r.Targets, e.displayPath(t))
	}
	add := func(class, skill, p, detail string) {
		r.Issues = append(r.Issues, Issue{Class: class, Skill: skill, Path: e.displayPath(p), Detail: detail})
	}
	warn := func(format string, args ...any) {
		r.Warnings = append(r.Warnings, gitx.Mask(fmt.Sprintf(format, args...)))
	}

	e.doctorOwn(add, warn)
	if root, details := e.manifestElsewhere(); len(details) > 0 {
		for _, d := range details {
			add(ClassManifestCheckout, "", root, d)
		}
	}
	skills, err := e.skills()
	if err != nil {
		return ExitFatal, err
	}
	r.Skills = len(skills)
	want := e.desired(skills)

	e.doctorLinks(skills, add)
	e.doctorFiles(add)
	r.Files = len(e.manifest.Files)
	e.doctorExtra(want, add)
	e.doctorUnmanaged(want, add)

	r.OK = len(r.Issues) == 0
	return e.printDoctor(r, asJSON)
}

// doctorLinks reports, per skill, the links of the agent directories.
func (e *UserScope) doctorLinks(skills []Skill, add func(class, skill, p, detail string)) {
	for _, s := range skills {
		e.doctorStore(s, add)
		var present, absent []string
		for _, t := range e.targets {
			p := filepath.Join(t, s.Name)
			if _, err := os.Lstat(p); err != nil {
				absent = append(absent, p)
				continue
			}
			present = append(present, p)
			e.checkLink(p, e.linkDest(t, s.Name), s.Name, add)
		}
		switch {
		case len(present) == 0 && len(absent) > 0:
			add(ClassMissing, s.Name, absent[0], fmt.Sprintf("not linked into any agent directory (%d targets); run `skenv sync`", len(absent)))
		case len(absent) > 0:
			for _, p := range absent {
				add(ClassAgentMismatch, s.Name, p, "linked for some agents but not this one; run `skenv link`")
			}
		}
	}
}

// doctorExtra reports the paths skenv manages that the manifest no longer
// wants.
func (e *UserScope) doctorExtra(want map[string]state.Entry, add func(class, skill, p, detail string)) {
	for _, p := range e.state.Paths() {
		if _, ok := want[p]; ok {
			continue
		}
		if _, err := os.Lstat(p); err == nil {
			skill := e.state.Managed[p].Skill
			detail := "managed by skenv but no longer in the manifest; `skenv sync` removes it"
			if why, ok := e.unselected[skill]; ok {
				detail = why + "; `skenv sync` removes it"
			}
			add(ClassExtraManaged, skill, p, detail)
		}
	}
}

// doctorUnmanaged reports the entries of the store and the agent
// directories that skenv does not manage.
func (e *UserScope) doctorUnmanaged(want map[string]state.Entry, add func(class, skill, p, detail string)) {
	e.foreignEntries(func(name, p string) {
		if _, ok := want[p]; ok {
			return // reported as conflict by doctorLinks
		}
		add(ClassUnmanaged, name, p, "not from the manifest (installed manually or by another tool); left alone")
	})
}

func (e *UserScope) doctorOwn(add func(class, skill, p, detail string), warn func(string, ...any)) {
	for _, c := range e.manifest.CheckoutList() {
		dir := e.checkoutPath(c)
		if _, err := os.Stat(dir); err != nil {
			remote, _ := e.manifest.Remote(c.Repo)
			add(ClassMissing, "", dir, fmt.Sprintf("checkout %s (%s) is not cloned; run `skenv sync`", c.ID, e.showRepo(c.Repo, remote)))
			continue
		}
		if why := e.checkoutBlocked(c); why != "" {
			add(ClassWrongOrigin, "", dir, gitx.Mask(why)+"; its skills are not linked: fix checkout_dir or repo of checkout "+c.ID)
			continue
		}
		switch v, ok, err := skenvfile.RepositoryVersion(dir); {
		case err != nil:
			warn("%s: %v", e.displayPath(dir), err)
		case ok && skenvfile.CompareVersions(v, skenvfile.LatestTemplates) < 0:
			warn("%s: template_version %s is older than %s of this skenv; run `skenv repo upgrade` there", e.displayPath(dir), v, skenvfile.LatestTemplates)
		}
		if out, err := e.env.Git.Run(e.ctx, dir, "status", "--porcelain"); err == nil && out != "" {
			n := len(strings.Split(out, "\n"))
			add(ClassDirty, "", dir, fmt.Sprintf("%d uncommitted changes", n))
		}
		if _, err := e.env.Git.Run(e.ctx, dir, "fetch", "--quiet"); err != nil {
			warn("%s: git fetch failed, ahead/behind may be stale: %v", e.displayPath(dir), err)
		}
		if target, err := e.targetBranch(dir, c); err != nil {
			warn("%s: the default branch of origin is unknown; set branch of checkout %s", e.displayPath(dir), c.ID)
		} else if cur := e.currentBranch(dir); cur != target {
			add(ClassWrongBranch, "", dir, fmt.Sprintf("on %s; sync keeps it on %s and does not update it now: switch back (git switch %s) or set branch of checkout %s", onBranch(cur), target, target, c.ID))
		}
		out, err := e.env.Git.Run(e.ctx, dir, "rev-list", "--left-right", "--count", "HEAD...@{upstream}")
		if err != nil {
			warn("%s: no upstream branch, cannot compare with origin", e.displayPath(dir))
			continue
		}
		f := strings.Fields(out)
		if len(f) != 2 {
			continue
		}
		ahead, _ := strconv.Atoi(f[0])
		behind, _ := strconv.Atoi(f[1])
		if ahead > 0 {
			add(ClassUnpushed, "", dir, fmt.Sprintf("%d commits ahead of upstream; push them", ahead))
		}
		if behind > 0 {
			add(ClassBehind, "", dir, fmt.Sprintf("%d commits behind upstream; run `skenv sync`", behind))
		}
	}
}

func (e *UserScope) doctorStore(s Skill, add func(class, skill, p, detail string)) {
	p := e.storePath(s.Name)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		add(ClassMissing, s.Name, p, "not in the store; run `skenv sync`")
		return
	}
	if err != nil {
		add(ClassMissing, s.Name, p, err.Error())
		return
	}
	if !e.owned(p) {
		add(ClassConflict, s.Name, p, "exists but is not managed by skenv (or was replaced since); `skenv sync --adopt` backs it up and replaces it")
		return
	}
	if s.CheckoutDir != "" {
		e.checkLink(p, s.CheckoutDir, s.Name, add)
		return
	}
	if !fi.IsDir() {
		add(ClassBrokenLink, s.Name, p, "expected a copied directory; run `skenv sync`")
		return
	}
	mk, err := readMarker(p)
	if err != nil {
		add(ClassWrongRev, s.Name, p, "marker .skenv is missing or unreadable; run `skenv sync`")
		return
	}
	d := s.Dependency
	remote, _ := e.manifest.Remote(d.Repo)
	if !mk.matches(remote, d.SkillDir, d.Commit) {
		add(ClassWrongRev, s.Name, p, fmt.Sprintf("store has %s@%.12s (%s), manifest wants %s@%.12s (%s); run `skenv sync`",
			gitx.Mask(mk.Repo), mk.Rev, mk.Path, gitx.Mask(remote.URL), d.Commit, d.SkillDir))
	}
}

// checkLink verifies that p is a managed symlink to dest that resolves.
func (e *UserScope) checkLink(p, dest, skill string, add func(class, skill, p, detail string)) {
	if !e.owned(p) {
		add(ClassConflict, skill, p, "exists but is not managed by skenv (or was replaced since); `skenv sync --adopt` backs it up and replaces it")
		return
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		add(ClassBrokenLink, skill, p, "expected a symlink; run `skenv link`")
		return
	}
	cur, _ := os.Readlink(p)
	if cur != dest {
		add(ClassBrokenLink, skill, p, fmt.Sprintf("points to %s, expected %s; run `skenv link`", cur, dest))
		return
	}
	if _, err := os.Stat(p); err != nil {
		add(ClassBrokenLink, skill, p, fmt.Sprintf("dangling symlink to %s", cur))
	}
}

func (e *UserScope) printDoctor(r *DoctorReport, asJSON bool) (int, error) {
	files := ""
	if r.Files > 0 {
		files = fmt.Sprintf(" and %d files", r.Files)
	}
	ok := fmt.Sprintf("ok: %d skills%s match %s (store %s, targets %s)", r.Skills, files, r.Manifest, r.Store, strings.Join(r.Targets, ", "))
	return e.printReport(r, asJSON, r.Warnings, r.Issues, ok)
}

// printReport prints a doctor report: as JSON, or the warnings on stderr
// and okLine or a table of the issues on stdout. It sorts issues in place
// and returns ExitProblems if any remain, ExitOK otherwise.
func (e *scope) printReport(report any, asJSON bool, warnings []string, issues []Issue, okLine string) (int, error) {
	sortIssues(issues)
	out := e.env.Stdout
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return ExitFatal, err
		}
		if len(issues) == 0 {
			return ExitOK, nil
		}
		return ExitProblems, nil
	}
	for _, w := range warnings {
		fmt.Fprintf(e.env.Stderr, "warning: %s\n", w)
	}
	if len(issues) == 0 {
		fmt.Fprintln(out, okLine)
		return ExitOK, nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CLASS\tSKILL\tPATH\tDETAIL")
	for _, is := range issues {
		skill := is.Skill
		if skill == "" {
			skill = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", is.Class, skill, is.Path, is.Detail)
	}
	if err := tw.Flush(); err != nil {
		return ExitFatal, err
	}
	fmt.Fprintf(out, "%d discrepancies\n", len(issues))
	return ExitProblems, nil
}

// sortIssues orders issues by class, then path.
func sortIssues(issues []Issue) {
	slices.SortStableFunc(issues, func(a, b Issue) int {
		if a.Class != b.Class {
			if a.Class < b.Class {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
}

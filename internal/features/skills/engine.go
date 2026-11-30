// Package skills implements the skenv commands: sync, link, doctor, list,
// vendor, init, clone, use and import.
package skills

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/qunaxis/skenv/internal/features/skills/state"
	"github.com/qunaxis/skenv/internal/model/agents"
	"github.com/qunaxis/skenv/internal/model/config"
	"github.com/qunaxis/skenv/internal/model/skenvfile"
	"github.com/qunaxis/skenv/internal/platform/gitx"
	"github.com/qunaxis/skenv/internal/platform/paths"
)

// Env is everything the engine takes from the outside world.
type Env struct {
	Home     string
	Getenv   func(string) string
	Hostname string
	Stdout   io.Writer
	Stderr   io.Writer
	Git      gitx.Git
	Now      func() time.Time
}

// Options are the flags shared by the mutating commands.
type Options struct {
	Manifest string // --manifest
	DryRun   bool   // N3
	Adopt    bool   // B2
	Quiet    bool   // sync --quiet
	ReadOnly bool   // doctor: no lock, no writes
	// Keep names skills whose installed copies sync leaves as they are,
	// even under --adopt: the import --sync of skills pinned without a
	// matching commit.
	Keep []string
}

// Exit codes shared by all commands.
const (
	ExitOK       = 0
	ExitProblems = 1 // discrepancies (doctor) or conflicts/errors in the report
	ExitFatal    = 2 // the command could not run
)

// scope is what every command shares: the outside world, the flags, the
// output with its counters and the vendor cache.
type scope struct {
	env       Env
	opts      Options
	layout    paths.Layout
	ctx       context.Context
	lockFile  *os.File
	backupDir string
	// hosts resolve the repo values of the skenv file: the declared hosts
	// of the manifest, or of [project]; a relative local path resolves
	// against hostsDir, the directory of the skenv file. hostsSection
	// names which one, for an unknown-host-prefix error.
	hosts        skenvfile.Hosts
	hostsDir     string
	hostsSection string
	// pending is the edited skenv file under --dry-run, which is never
	// written: the next edit of the same command builds on it.
	pending []byte

	// fetched maps a repository to its clone cache, fetched once per
	// import.
	fetched map[string]string

	changes  int
	warnings int
	errs     int
	// unresolved counts what a command could not bring into the desired
	// state and left as it is (a checkout on another branch, say).
	unresolved int
}

func newBase(ctx context.Context, env Env, opts Options) scope {
	if env.Now == nil {
		env.Now = time.Now
	}
	return scope{env: env, opts: opts, layout: paths.Layout{Home: env.Home}, ctx: ctx}
}

// readSkenvFile returns the skenv file at file as the command sees it: with
// the edits it made so far under --dry-run.
func (e *scope) readSkenvFile(file string) ([]byte, error) {
	if e.pending != nil {
		return e.pending, nil
	}
	return os.ReadFile(file)
}

// writeSkenvFile writes the edited skenv file, or keeps it in memory
// under --dry-run.
func (e *scope) writeSkenvFile(file string, data []byte) error {
	if e.opts.DryRun {
		e.pending = data
		return nil
	}
	return skenvfile.WriteFile(file, data)
}

// editFile reads file, transforms it with edit and stamps the result to
// this skenv's schema version, then hands the stamped bytes to apply, which
// validates them and commits them (write, and whatever state that depends
// on the parsed result, with a rollback on failure).
func (e *scope) editFile(file string, edit func([]byte) ([]byte, error), apply func([]byte) error) error {
	data, err := e.readSkenvFile(file)
	if err != nil {
		return err
	}
	out, err := edit(data)
	if err != nil {
		return err
	}
	if out, err = skenvfile.Stamp(out, filepath.Ext(file), false); err != nil {
		return err
	}
	return apply(out)
}

// UserScope is one command invocation over a loaded manifest and state.
type UserScope struct {
	scope
	manifestPath string
	manifest     *skenvfile.Manifest
	store        string
	targets      []string
	state        *state.State
	stateDirty   bool

	// machine is the name of this machine, machineFrom where it came
	// from, and rules its user.machines entry (hasRules false: none).
	machine     string
	machineFrom string
	rules       skenvfile.Machine
	hasRules    bool

	// checkoutUnavailable is set when a checkout could not be listed or is
	// blocked; pruning is skipped then so its links are not mistaken for
	// stale ones.
	checkoutUnavailable bool
	// blocked caches, by checkout ID, why a working copy is not the
	// declared repository ("" when it is, or is missing). Reset by
	// setManifest.
	blocked map[string]string
	// unselected says why a skill that exists is not installed here: not
	// selected by include/exclude of its checkout, or by the rules of this
	// machine. Set by skills.
	unselected map[string]string
}

// ErrNoManifest means no manifest location is configured. skenv does not
// guess one: the skills repository can live anywhere and have any name.
var ErrNoManifest = errors.New("no manifest configured: start one with `skenv init` in a git repository, " +
	"connect an existing one with `skenv clone <repo>` or, for a checkout you already have, `skenv use <path>`; " +
	"or pass --manifest FILE (or set $SKENV_MANIFEST)")

// ResolveManifest picks the manifest, the skenv file with [user]:
// --manifest, $SKENV_MANIFEST, then `manifest` in the config file
// (~/.config/skenv/config.{toml,yaml,yml,json}). Each may name the file or
// the directory that holds it. Without any of them it returns ErrNoManifest.
func ResolveManifest(ctx context.Context, env Env, flag string) (string, error) {
	path, _, err := ManifestSource(ctx, env, flag)
	return path, err
}

// noManifest is ErrNoManifest, pointing at `skenv use .` when the git
// repository of the current directory holds a manifest: the likely case
// of a checkout that was never recorded.
func noManifest(ctx context.Context, env Env) error {
	cwd, err := os.Getwd()
	if err != nil {
		return ErrNoManifest
	}
	root, err := env.Git.Run(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return ErrNoManifest
	}
	file, err := skenvfile.Find(root)
	if err != nil || file == "" {
		return ErrNoManifest
	}
	if doc, err := skenvfile.Read(file); err != nil || !doc.Has(skenvfile.SectionUser) {
		return ErrNoManifest
	}
	return fmt.Errorf("%w\nthis repository has a manifest (%s): run `skenv use .` to use it on this machine", ErrNoManifest, filepath.Base(file))
}

// OpenUser loads the manifest and state.
func OpenUser(ctx context.Context, env Env, opts Options) (*UserScope, error) {
	if err := gitx.Available(); err != nil {
		return nil, err
	}
	mp, err := ResolveManifest(ctx, env, opts.Manifest)
	if err != nil {
		return nil, err
	}
	m, err := skenvfile.LoadManifest(mp)
	if err != nil {
		return nil, err
	}
	return open(ctx, env, opts, mp, m)
}

// open takes the lock and loads the state for the manifest m of the skenv
// file mp, which need not exist yet (`init --import`).
func open(ctx context.Context, env Env, opts Options, mp string, m *skenvfile.Manifest) (*UserScope, error) {
	e := &UserScope{scope: newBase(ctx, env, opts), manifestPath: mp}
	if !opts.ReadOnly && !opts.DryRun {
		if err := e.acquireLock(); err != nil {
			return nil, err
		}
	}
	// Load the state under the lock so a concurrent run cannot be lost.
	st, err := state.Load(e.layout.StateFile())
	if err != nil {
		e.Close()
		return nil, err
	}
	e.state = st
	if err := e.setManifest(m); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// setManifest resolves m on this machine: the machine and its rules, the
// store and the agent directories.
func (e *UserScope) setManifest(m *skenvfile.Manifest) error {
	e.manifest = m
	e.hosts = m.GitHosts
	e.hostsDir = m.Dir
	e.hostsSection = skenvfile.SectionUser
	e.blocked = map[string]string{}
	e.store = e.layout.DefaultStore()
	if m.Storage.Dir != "" {
		e.store = m.Path(e.env.Home, m.Storage.Dir)
	}
	e.targets = agents.Targets(e.env.Home, e.env.Getenv, e.agentSelection(), e.store)
	return e.resolveMachine()
}

// agentSelection is user.agents with its paths resolved.
func (e *UserScope) agentSelection() agents.Selection {
	a := e.manifest.Agents
	sel := agents.Selection{Enabled: a.Enabled, Paths: map[string]string{}}
	for name, p := range a.Paths {
		sel.Paths[name] = e.manifest.Path(e.env.Home, p)
	}
	for _, d := range a.ExtraDirs {
		sel.ExtraDirs = append(sel.ExtraDirs, e.manifest.Path(e.env.Home, d))
	}
	return sel
}

// resolveMachine sets the machine of e and its rules (see machineOf).
func (e *UserScope) resolveMachine() error {
	mc, err := machineOf(e.env, e.manifest)
	if err != nil {
		return fmt.Errorf("%w (manifest %s)", err, e.displayPath(e.manifestPath))
	}
	e.machine, e.machineFrom, e.rules, e.hasRules = mc.name, mc.from, mc.rules, mc.has
	return nil
}

// machine is the machine of a run and its rules.
type machine struct {
	name, from string
	rules      skenvfile.Machine
	has        bool
}

// machineOf picks the name of this machine and its rules in m: the tool
// config `machine` (or $SKENV_MACHINE), which m must know; otherwise the
// rules of the full hostname, else of the short hostname, never both.
func machineOf(env Env, m *skenvfile.Manifest) (machine, error) {
	name, src, err := config.Resolve(env.Home, env.Getenv, "machine", "", "")
	if err != nil {
		return machine{}, err
	}
	if name != "" {
		mc := machine{name: name, from: "tool config `machine`"}
		if src == config.FromEnv {
			mc.from = "$" + config.EnvVar("machine")
		}
		rules, ok := m.Machines[name]
		if !ok {
			known := slices.Sorted(maps.Keys(m.Machines))
			if len(known) == 0 {
				known = []string{"none"}
			}
			return machine{}, fmt.Errorf("machine %q (%s) has no user.machines.%s entry; add one (it may be empty) or fix the name (known: %s)",
				name, mc.from, name, strings.Join(known, ", "))
		}
		mc.rules, mc.has = rules, true
		return mc, nil
	}
	mc := machine{name: env.Hostname, from: "hostname"}
	if rules, ok := m.Machines[env.Hostname]; ok {
		mc.rules, mc.has = rules, true
		return mc, nil
	}
	if short, _, ok := strings.Cut(env.Hostname, "."); ok {
		if rules, ok := m.Machines[short]; ok {
			return machine{name: short, from: "short hostname", rules: rules, has: true}, nil
		}
	}
	return mc, nil
}

// checkoutPathOf returns the resolved working copy path of a checkout of
// m on this machine: its checkout_dir, or the override of the machine's
// rules.
func checkoutPathOf(env Env, m *skenvfile.Manifest, mc machine) func(*skenvfile.Checkout) string {
	return func(c *skenvfile.Checkout) string {
		if p, ok := mc.rules.CheckoutDirs[c.ID]; ok && mc.has {
			return m.Path(env.Home, p)
		}
		return m.Path(env.Home, c.CheckoutDir)
	}
}

// Skill is a manifest skill resolved against the file system: Checkout
// and CheckoutDir for a skill of a checkout, Dependency for a pinned one.
type Skill struct {
	Name        string
	Checkout    *skenvfile.Checkout
	CheckoutDir string // <checkout_dir>/<skills_dir>/<name>
	Dependency  *skenvfile.Dependency
}

// checkoutPath is the resolved working copy path of c: its checkout_dir,
// or the override of this machine.
func (e *UserScope) checkoutPath(c *skenvfile.Checkout) string {
	return checkoutPathOf(e.env, e.manifest, machine{name: e.machine, rules: e.rules, has: e.hasRules})(c)
}

// checkoutSkillsDir is <checkout path>/<skills_dir> of c.
func (e *UserScope) checkoutSkillsDir(c *skenvfile.Checkout) string {
	return filepath.Join(e.checkoutPath(c), filepath.FromSlash(c.SkillsDir))
}

// checkoutFound lists the skills in dir, the skills directory of a
// checkout: its subdirectories with a SKILL.md. It fails when dir cannot
// be read, as before the repository is cloned.
func checkoutFound(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, de := range entries {
		if strings.HasPrefix(de.Name(), ".") || !de.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, de.Name(), "SKILL.md")); err != nil {
			continue
		}
		found = append(found, de.Name())
	}
	return found, nil
}

// checkoutSkills lists the skills of the checkout c. A working copy
// without its skills directory has no skills yet; only a working copy that
// is missing (not cloned yet) or unreadable is an error.
func (e *UserScope) checkoutSkills(c *skenvfile.Checkout) ([]string, error) {
	found, err := checkoutFound(e.checkoutSkillsDir(c))
	if errors.Is(err, fs.ErrNotExist) {
		if fi, serr := os.Stat(e.checkoutPath(c)); serr == nil && fi.IsDir() {
			return nil, nil
		}
	}
	return found, err
}

// machineRule names the rules of this machine in messages.
func (e *UserScope) machineRule() string {
	if bareKey.MatchString(e.machine) {
		return "user.machines." + e.machine
	}
	return fmt.Sprintf("user.machines.%q", e.machine)
}

// bareKey is a key TOML writes without quotes.
var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// skills lists every skill of the manifest that this machine installs.
// Checkouts that are not cloned yet contribute no skills.
func (e *UserScope) skills() ([]Skill, error) {
	selected := map[string][]string{}
	e.checkoutUnavailable = false
	e.unselected = map[string]string{}
	for _, c := range e.manifest.CheckoutList() {
		dir := e.checkoutSkillsDir(c)
		if e.checkoutBlocked(c) != "" {
			// Not the declared repository: none of its skills, and no
			// pruning of the links it had.
			e.checkoutUnavailable = true
			continue
		}
		found, err := e.checkoutSkills(c)
		if err != nil {
			e.checkoutUnavailable = true
			continue
		}
		// include and exclude select from the repository; M1 is checked on
		// the selection, before the machine rules, so the manifest is valid
		// or not the same way on every machine.
		sel, err := c.Select(found, e.displayPath(dir))
		if err != nil {
			return nil, fmt.Errorf("manifest %s: %w", e.displayPath(e.manifestPath), err)
		}
		for _, name := range sel {
			if err := skenvfile.ValidName(name); err != nil {
				e.warnf("skipping %s: %v", e.displayPath(filepath.Join(dir, name)), err)
				continue
			}
			selected[c.ID] = append(selected[c.ID], name)
		}
		for _, name := range found {
			if !c.Selects(name) {
				e.unselected[name] = fmt.Sprintf("not selected by checkout %s (include/exclude)", c.ID)
			}
		}
	}
	refs, err := e.manifest.CheckNames(selected)
	if err != nil {
		return nil, fmt.Errorf("manifest %s: %w", e.displayPath(e.manifestPath), err)
	}
	var out []Skill
	for _, r := range refs {
		// A name that another checkout or a dependency installs is not
		// "unselected".
		delete(e.unselected, r.Name)
	}
	for _, r := range refs {
		if e.hasRules && !e.rules.Selects(r.Name) {
			e.unselected[r.Name] = fmt.Sprintf("excluded on this machine (%s)", e.machineRule())
			continue
		}
		s := Skill{Name: r.Name, Dependency: r.Dependency, Checkout: r.Checkout}
		if r.Checkout != nil {
			s.CheckoutDir = filepath.Join(e.checkoutSkillsDir(r.Checkout), r.Name)
		}
		out = append(out, s)
	}
	return out, nil
}

// storePath is store/<name>.
func (e *UserScope) storePath(name string) string { return filepath.Join(e.store, name) }

// linkDest is the relative symlink destination from target/<name> to the
// store entry.
func (e *UserScope) linkDest(target, name string) string {
	rel, err := filepath.Rel(target, e.storePath(name))
	if err != nil {
		return e.storePath(name)
	}
	return rel
}

// desired maps each path skenv should manage to its kind: the skills and
// the file links.
func (e *UserScope) desired(skills []Skill) map[string]state.Entry {
	out := map[string]state.Entry{}
	for _, s := range skills {
		kind := state.Link
		if s.Dependency != nil {
			kind = state.VendorDir
		}
		out[e.storePath(s.Name)] = state.Entry{Kind: kind, Skill: s.Name}
		for _, t := range e.targets {
			out[filepath.Join(t, s.Name)] = state.Entry{Kind: state.Link, Skill: s.Name}
		}
	}
	for _, f := range e.files() {
		out[f.Link] = state.Entry{Kind: state.File}
	}
	return out
}

// Output helpers. Changes go to stdout (suppressed by --quiet); warnings and
// errors go to stderr.

func (e *scope) displayPath(p string) string { return paths.Collapse(e.env.Home, p) }

func (e *scope) changef(format string, args ...any) {
	e.changes++
	if e.opts.Quiet {
		return
	}
	prefix := ""
	if e.opts.DryRun {
		prefix = "would "
	}
	fmt.Fprintf(e.env.Stdout, "%s%s\n", prefix, gitx.Mask(fmt.Sprintf(format, args...)))
}

func (e *scope) infof(format string, args ...any) {
	if e.opts.Quiet {
		return
	}
	fmt.Fprintf(e.env.Stdout, "%s\n", gitx.Mask(fmt.Sprintf(format, args...)))
}

func (e *scope) warnf(format string, args ...any) {
	e.warnings++
	e.diag("warning", fmt.Sprintf(format, args...))
}

func (e *scope) errorf(format string, args ...any) {
	e.errs++
	e.diag("error", fmt.Sprintf(format, args...))
}

// diag prints msg, masked, as a diagnostic of level.
func (e *scope) diag(level, msg string) {
	fmt.Fprintf(e.env.Stderr, "%s: %s\n", level, gitx.Mask(msg))
}

func (e *UserScope) saveState() error {
	if e.opts.DryRun || !e.stateDirty {
		return nil
	}
	return e.state.Save(e.layout.StateFile())
}

func (e *UserScope) manage(p string, entry state.Entry) {
	if cur, ok := e.state.Managed[p]; ok && cur == entry {
		return
	}
	e.state.Managed[p] = entry
	e.stateDirty = true
}

func (e *UserScope) unmanage(p string) {
	if _, ok := e.state.Managed[p]; ok {
		delete(e.state.Managed, p)
		e.stateDirty = true
	}
}

// finish saves state and prints the summary; it returns the exit code.
func (e *UserScope) finish(cmd string) (int, error) {
	if err := e.saveState(); err != nil {
		return ExitFatal, fmt.Errorf("save state %s: %w", e.displayPath(e.layout.StateFile()), err)
	}
	return e.summary(cmd), nil
}

// unresolvedf reports what the command leaves as it is, not in the
// desired state: an error when the declared state cannot be reached
// (exit code 1), a warning for local development state.
func (e *scope) unresolvedf(isErr bool, format string, args ...any) {
	e.unresolved++
	if isErr {
		e.errs++
	}
	fmt.Fprintf(e.env.Stderr, "unresolved: %s\n", gitx.Mask(fmt.Sprintf(format, args...)))
}

// summary prints the one-line result of cmd and returns its exit code.
func (e *scope) summary(cmd string) int {
	if !e.opts.Quiet {
		switch {
		case e.changes == 0 && e.warnings == 0 && e.errs == 0 && e.unresolved == 0:
			fmt.Fprintf(e.env.Stdout, "%s: up to date\n", cmd)
		default:
			verb := "changes"
			if e.opts.DryRun {
				verb = "planned changes"
			}
			unresolved := ""
			if e.unresolved > 0 {
				unresolved = fmt.Sprintf(", %d unresolved", e.unresolved)
			}
			fmt.Fprintf(e.env.Stdout, "%s: %d %s%s, %d warnings, %d errors\n", cmd, e.changes, verb, unresolved, e.warnings, e.errs)
		}
	}
	if e.errs > 0 {
		return ExitProblems
	}
	return ExitOK
}

// CheckoutDir is a checkout of the manifest resolved on this machine.
type CheckoutDir struct {
	ID        string
	Repo      string
	Path      string // resolved working copy path
	SkillsDir string
	Checkout  skenvfile.Checkout
}

// CheckoutDirs lists the checkouts of the manifest.
func (e *UserScope) CheckoutDirs() []CheckoutDir {
	out := make([]CheckoutDir, 0, len(e.manifest.Checkouts))
	for _, c := range e.manifest.CheckoutList() {
		out = append(out, CheckoutDir{ID: c.ID, Repo: c.Repo, Path: e.checkoutPath(c), SkillsDir: c.SkillsDir, Checkout: *c})
	}
	return out
}

// checkoutBlocked says why the working copy of c is not the repository the
// manifest declares, "" when it is or is not there yet: a directory that
// is not a git working copy, one without an origin, or one whose origin is
// another repository. Its skills are then not used, and nothing in it is
// changed.
func (e *UserScope) checkoutBlocked(c *skenvfile.Checkout) string {
	if why, ok := e.blocked[c.ID]; ok {
		return why
	}
	why := ""
	dir := e.checkoutPath(c)
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		why = e.originMismatch(dir, c)
	}
	e.blocked[c.ID] = why
	return why
}

// originMismatch compares the origin of the working copy at dir with the
// repo of c: the same after NormalizeURL, as written or after
// url.<base>.insteadOf (git ls-remote --get-url, which does not touch the
// network).
func (e *UserScope) originMismatch(dir string, c *skenvfile.Checkout) string {
	if !e.env.Git.OK(e.ctx, dir, "rev-parse", "--is-inside-work-tree") {
		return "exists but is not a git working copy"
	}
	origin, err := e.env.Git.Run(e.ctx, dir, "config", "--get", "remote.origin.url")
	remote, _ := e.manifest.Remote(c.Repo) // Validate resolved it already
	if err != nil || strings.TrimSpace(origin) == "" {
		return fmt.Sprintf("has no origin remote, and the manifest names %s", remote.URL)
	}
	if skenvfile.NormalizeURL(origin) == skenvfile.NormalizeURL(remote.URL) {
		return ""
	}
	// The ssh and https forms of a repository on a known host.
	if so, ok := e.manifest.GitHosts.ShortForm(origin); ok {
		if sr, ok := e.manifest.GitHosts.ShortForm(remote.URL); ok && so == sr {
			return ""
		}
	}
	a, errA := e.env.Git.Run(e.ctx, dir, "ls-remote", "--get-url", origin)
	b, errB := e.env.Git.Run(e.ctx, dir, "ls-remote", "--get-url", remote.URL)
	if errA == nil && errB == nil && skenvfile.NormalizeURL(a) == skenvfile.NormalizeURL(b) {
		return ""
	}
	return fmt.Sprintf("is a working copy of %s, not of %s (repo of checkout %s)", origin, remote.URL, c.ID)
}

// targetBranch is the branch sync keeps the working copy at dir on: the
// branch of c, else the default branch of origin (origin/HEAD, else asked
// from the remote).
func (e *UserScope) targetBranch(dir string, c *skenvfile.Checkout) (string, error) {
	if c.Branch != "" {
		return c.Branch, nil
	}
	if ref, err := e.env.Git.Run(e.ctx, dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && strings.HasPrefix(ref, "origin/") {
		return strings.TrimPrefix(ref, "origin/"), nil
	}
	out, err := e.env.Git.Run(e.ctx, dir, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if ref, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			if name, _, ok := strings.Cut(ref, "\t"); ok {
				return name, nil
			}
		}
	}
	return "", errors.New("origin has no default branch")
}

// currentBranch is the branch checked out at dir, "" for a detached HEAD.
func (e *UserScope) currentBranch(dir string) string {
	cur, err := e.env.Git.Run(e.ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return cur
}

// onBranch describes the branch of a working copy for a message.
func onBranch(cur string) string {
	if cur == "" {
		return "a detached HEAD"
	}
	return "branch " + cur
}

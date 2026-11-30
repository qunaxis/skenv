# Share global instructions between agents

Claude Code, Codex and pi each read global instructions, the rules that
apply in every project, from a file of their own. Keep one such file in
your manifest repository, and `skenv sync` links it into the place each
agent reads, on every machine. The manifest key is
[`[user.files]`](manifest.md#files).

- [Where each agent reads them](#where-each-agent-reads-them)
- [Keep the file self-contained](#keep-the-file-self-contained)
- [1. Add the file to the manifest repository](#1-add-the-file-to-the-manifest-repository)
- [2. List the links in the manifest](#2-list-the-links-in-the-manifest)
- [3. Apply](#3-apply)
- [4. Verify](#4-verify)
- [Edit the instructions](#edit-the-instructions)
- [Add another agent](#add-another-agent)
- [Stop linking a file](#stop-linking-a-file)

## Where each agent reads them

| Agent       | File                    |
| ----------- | ----------------------- |
| Claude Code | `~/.claude/CLAUDE.md`, or `CLAUDE.md` in `$CLAUDE_CONFIG_DIR` when it is set |
| Codex       | `~/.codex/AGENTS.md`, or `AGENTS.md` in `$CODEX_HOME` when it is set |
| pi          | `~/.pi/agent/AGENTS.md` |

Without skenv the three files are copied by hand and drift apart. With it,
all three are symlinks to one file in a git repository you own.

## Keep the file self-contained

Claude Code expands `@path` imports in `CLAUDE.md`; Codex and pi read the
file as plain text. A line such as `@~/rules/secrets.md` gives Claude Code
the rules of that file and gives the other two agents only the line
itself. Put every rule into the shared file instead of importing it.

## 1. Add the file to the manifest repository

Put the file into the repository that holds your manifest, for example as
`global/AGENTS.md`. To start from what you have, copy the current file
of one agent and merge in the rules of the others:

```sh
mkdir -p global
cp ~/.claude/CLAUDE.md global/AGENTS.md
```

The repository must be a checkout of the manifest (`checkout_dir = "."`,
which `skenv init` writes): `sync` pulls a checkout, so a change you push
reaches every machine on its next `sync`.

## 2. List the links in the manifest

Each key of `[user.files]` is where a link goes, each value the file it
points to, relative to the skenv file:

```toml
[user.files]
"~/.claude/CLAUDE.md"   = "global/AGENTS.md"
"~/.codex/AGENTS.md"    = "global/AGENTS.md"
"~/.pi/agent/AGENTS.md" = "global/AGENTS.md"
```

A key starts with `~/` or is an absolute path; skenv does not expand
`$CLAUDE_CONFIG_DIR` or `$CODEX_HOME`, so write the resulting path when
you set them. The key needs skenv 0.9.0 or newer. Commit and push the
manifest and the file together.

## 3. Apply

Preview first:

```sh
skenv sync --dry-run
```

If an agent already has its own file at a key, skenv does not overwrite
it. `sync` reports a conflict, links the other keys and exits 1:

```text
error: conflict: ~/.claude/CLAUDE.md exists and is not managed by skenv (file link of user.files); inspect it, then rerun with --adopt to move it to ~/.local/state/skenv/backup and replace it
link ~/.codex/AGENTS.md → /home/me/src/skills/global/AGENTS.md
link ~/.pi/agent/AGENTS.md → /home/me/src/skills/global/AGENTS.md
```

Once the rules of that file are in `global/AGENTS.md`, let skenv replace
it:

```sh
skenv sync --dry-run --adopt
skenv sync --adopt
```

```text
adopt ~/.claude/CLAUDE.md (old content → ~/.local/state/skenv/backup/20261130T085823Z/.claude/CLAUDE.md)
link ~/.claude/CLAUDE.md → /home/me/src/skills/global/AGENTS.md
```

`--adopt` moves the old file to the backup directory rather than deleting
it; [Restore a backup](conflicts.md#restore-a-backup) brings it back. On a
machine where no agent has a file yet, plain `skenv sync` links all three.
It creates missing parent directories, so the link is in place before the
agent is installed. A value that names a missing file is an error, and
that link is not created.

## 4. Verify

`skenv doctor` counts the files next to the skills:

```text
ok: 14 skills and 3 files match ~/src/skills/skenv.toml (store ~/.agents/skills, targets ~/.claude/skills, ~/.pi/agent/skills)
```

A link that is gone is `missing`, a link that points elsewhere or dangles
is `broken-link`, and a regular file in its place is `conflict`:

```text
CLASS     SKILL  PATH                   DETAIL
conflict  -      ~/.pi/agent/AGENTS.md  exists but is not managed by skenv (or was replaced since); `skenv sync --adopt` backs it up and replaces it
missing   -      ~/.codex/AGENTS.md     file link to ~/src/skills/global/AGENTS.md is missing; run `skenv sync`
2 discrepancies
```

If a tool saved a regular file in place of a link, move its changes into
`global/AGENTS.md`, then run `skenv sync --adopt`.

## Edit the instructions

The links point into your working copy, so a change saved through
`~/.claude/CLAUDE.md` is a change of `global/AGENTS.md` in the repository.
Commit and push it like any other change; the other machines get it on
their next `sync`.

## Add another agent

Add one line per path the agent reads. Gemini CLI, for example, reads
`~/.gemini/GEMINI.md`:

```toml
[user.files]
"~/.claude/CLAUDE.md"   = "global/AGENTS.md"
"~/.codex/AGENTS.md"    = "global/AGENTS.md"
"~/.pi/agent/AGENTS.md" = "global/AGENTS.md"
"~/.gemini/GEMINI.md"   = "global/AGENTS.md"
```

Commit, push and run `skenv sync` on each machine. For rules that only one
agent should see, point its key at a file of its own instead.

## Stop linking a file

Remove the key from `[user.files]`. The next `sync` removes the link it
created and leaves the file in the repository:

```text
remove ~/.pi/agent/AGENTS.md (no longer in user.files)
```

The agent then has no global instructions at that path until you put a
file there.

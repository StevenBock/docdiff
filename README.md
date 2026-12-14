# docdiff

docdiff tells you which documentation a code change has made out of date.

You link source code to the doc that describes it with a comment, `@doc docs/API.md`. docdiff reads those links and your git history, and reports a doc as **stale** when linked code has changed since the doc was last committed. It works on any language it can find comments in, and it keeps no state of its own: git history is the record.

## Why

Documentation goes stale without anyone deciding it should. A code change carries no pointer to the prose that describes it, so the author does not know which doc to reread and the reviewer cannot see that one was missed. The doc keeps describing what the code used to do.

That costs more when coding agents do the work. An agent is told to read the docs before it starts, acts on what they say, and changes code faster than anyone rereads prose. It needs a question it can answer mechanically: have I dealt with the docs for this change? `docdiff check` answers it with an exit code.

The design follows from that:

- **The link is a comment in the code.** It sits beside what it describes, moves with the file, and shows up in review. Finding it takes a comment pattern per language, not a parser.
- **Git is the only state.** A doc counts as reviewed as of its own last commit. Commit code and its doc together and the doc is fresh. There is no metadata file to update, forget, or merge.
- **Reading a doc and finding it still true is recorded.** `docdiff ack` stores that review with a reason, so "checked, no edit needed" can be told apart from "never looked".
- **A link can cover part of a file.** A registry or routing table touches many subsystems. A scoped link makes a change to one part flag only the doc that owns that part.
- **The links are checked too.** `docdiff lint` finds links that have stopped meaning anything: a scope that swallows a whole file, a doc that never names the code linked to it, a path in a doc that no longer exists.

## How it works

### Links

```go
// @doc docs/API.md
func HandleRequest(w http.ResponseWriter, r *http.Request) {
```

The path is relative to the project root. A link written like this covers the whole file, wherever in the file the comment sits. A file can link to several docs, and a doc can live anywhere in the repo (`README.md` works), not only under `docs/`.

### Staleness

A doc's review point is its own last commit. The doc is stale when a file linked to it has changed since that commit.

- Change code and its doc **in the same commit**, and the doc is fresh.
- Change code alone, and the doc is stale until you edit it or ack it.

A diff that only adds, moves or retargets `@doc` lines does not make a doc stale. The link map changed; the code did not.

### Scopes

```go
package src

// @doc docs/API.md #routes
var Routes = []string{"/a", "/b"}

// @doc docs/AUTH.md #auth
var AuthProviders = []string{"password"}

// @doc -
var internalOnly = 1
```

A `#name` after the path narrows the link: it owns the lines from the annotation down to the next annotation. `@doc -` ends a region without starting another, so the code below it belongs to no doc. Here, editing `AuthProviders` flags `docs/AUTH.md` and leaves `docs/API.md` alone.

Scopes apply wherever docdiff has a diff to match against regions: `check`, `report`, `explain`, `changes` and `graph`. Where there are no changed lines to match (`check --files`, a new or untracked file, a file that was added, deleted or renamed), the link counts for the whole file.

### Acks

Sometimes linked code changes and the doc is still right. `docdiff ack <doc>` records a **floor**: a commit up to which the doc has been reviewed. Changes that commit contains stop counting against the doc. Floors live in an ack file at the repo root, which you commit. See [`docdiff ack`](#docdiff-ack).

## Install

docdiff needs Go 1.25 or newer to build, and `git` on the `PATH` to run.

```bash
go install github.com/StevenBock/docdiff/cmd/docdiff@main
```

Use `@main`, not `@latest`. `@latest` resolves to v1.0.0, which predates most of this README: the v2.0.0 tag is not a version Go will install, because the module path has no `/v2` suffix.

From a clone:

```bash
git clone https://github.com/StevenBock/docdiff.git
cd docdiff
go build -o docdiff ./cmd/docdiff     # or ./install.sh, which builds into ~/.local/bin
```

Tagged releases attach binaries for Linux and macOS (amd64, arm64) and Windows (amd64). The newest, v2.0.0, predates `lint`, `stats`, `ack --required` and the `.docdiff-acks.jsonl` ack file, so build from `main` for everything described here.

## Quick start

1. Add a link in each source file to the doc that describes it, as in [Links](#links) above. The comment style is the language's own: `//`, `#`, `/** */`, `<!-- -->`.

2. See where the repo stands. No setup step and no config file are needed.

   ```bash
   docdiff report
   ```

3. Change some code, then ask which docs the change affects. With the scoped file above, after editing `AuthProviders` and a handler in a second file:

   ```
   $ docdiff check
   Required for working tree changes (2):
     docs/API.md: needs update
       via src/api.go:3 whole-file @doc
     docs/AUTH.md: needs update
       via src/registry.go:6 scoped @doc #auth
         lines 7–7 hit #auth
           > var AuthProviders = []string{"password", "oauth"}
   ```

   The exit code is non-zero while anything is listed under Required.

4. Read what changed for a doc, then settle it one of two ways.

   ```bash
   docdiff changes docs/AUTH.md --working-tree

   # The doc is now wrong: fix it and commit it with the code.
   git add src/ docs/AUTH.md && git commit -m "Add OAuth provider"

   # The doc is still right: commit the code, then record the review.
   git commit -am "Add OAuth provider"
   docdiff ack docs/AUTH.md --reason "provider list is not enumerated in the doc"
   git add .docdiff-acks.jsonl && git commit -m "Ack AUTH.md"
   ```

## Commands

| Command | What it answers |
|---------|-----------------|
| [`check`](#docdiff-check) | Which docs do my current changes affect, and have I dealt with them? |
| [`report`](#docdiff-report) | What is stale or unlinked across the whole repo? |
| [`explain <doc>`](#docdiff-explain) | Why is this doc stale, or why is it not? |
| [`changes <doc>`](#docdiff-changes) | What code changed since this doc was reviewed? |
| [`ack <doc>...`](#docdiff-ack) | Record that a doc was reviewed and needed no edit. |
| [`lint`](#docdiff-lint) | Are the links themselves still meaningful? |
| [`suggest`](#docdiff-suggest) | Which doc should each unlinked file point to? |
| [`stats`](#docdiff-stats) | Which docs are acked far more often than edited? |
| [`graph`](#docdiff-graph) | What links to what, as a diagram? |
| [`onboard`](#docdiff-onboard) | What should a coding agent know to use docdiff? |

Every command takes `--dir <path>` to run against a project root other than the current directory.

### `docdiff check`

Shows only the docs your current changes affect and ignores stale docs elsewhere in the repo. This is the command to run before committing, and the one agents gate on.

```bash
docdiff check [flags]
```

| Flag | Description |
|------|-------------|
| `--staged` | Only consider staged (index) changes |
| `--files <paths>` | Check an explicit list of files instead of git changes |
| `--json` | Output as JSON |
| `--no-backlinks` | Hide the back-link hygiene section |

By default it looks at the whole working tree: staged, unstaged and untracked. Set `check.scope` in the config to make `staged` the default for a repo. The scope is never guessed from the state of the tree, and the output notes when the scope it used leaves changed files out or pulls staged ones in.

The output is split by what you need to do about it. Only the first section affects the exit code.

| Section | Meaning | JSON key |
|---------|---------|----------|
| **Required** | Linked code changed and the doc did not. For a scoped link it shows which lines hit the scope and a short excerpt, so you can decide between editing and acking from the output alone. | `affected` (`needs_update` is the count) |
| **Already updated** | The doc is in the same changeset as its linked code. | `affected` |
| **Ownership map changed** | The only change was to `@doc` lines. | `ownership_changed` |
| **Outstanding from HEAD** | Docs your last commit put on review. Committing empties the working tree, so without this section the next run would go quiet on exactly these. It prints the command that clears them, and is the same set `ack --required` computes. | `outstanding_from_head` |
| **Back-link hygiene** | The doc names a source file that does not link back to it. | `undocumented_refs` |

Stale docs that have nothing to do with your changes or with HEAD are reduced to a count (`unrelated_stale`); `docdiff report` lists them.

### `docdiff report`

The repo-wide picture: stale docs, the files linked to each doc, **orphaned** files (source files with no `@doc`), **undocumented references** (a doc names a source file that does not link back), and coverage by directory.

```bash
docdiff report [flags]
```

| Flag | Description |
|------|-------------|
| `--stale` | Only show stale docs |
| `--orphaned` | Only show orphaned files |
| `--undocumented` | Only show undocumented references |
| `--depth <n>` | Directory depth of the coverage breakdown (default 1; 0 turns it off) |
| `--json` | Output as JSON |
| `--sarif` | Output as SARIF |
| `--ci` | CI mode: exit 1 according to the `ci.*` settings |
| `--no-backlinks` | Hide undocumented references, and do not fail on them |

Scopes narrow staleness here the same way they narrow `check`: a doc is stale only when a commit since its baseline touched lines in a region that doc owns. A central file carrying thirty scoped links flags only the docs whose regions changed.

### `docdiff explain`

The whole staleness reasoning for one doc in one place: the files linked to it, its last commit, its ack floors, the baseline that results, the newest linked commit, and whether uncommitted changes contribute.

```
$ docdiff explain docs/AUTH.md
Doc: docs/AUTH.md

Linked files (1):
  src/registry.go

Baseline (review anchor):
  doc last commit: 4d5b558 (2 days ago)
  ack floor:       none
  effective:       4d5b558

Since baseline:
  committed changes: 1 file(s) over 1 commit(s)
  newest linked commit: d138fa8 change handler and auth providers
    src/registry.go
  working-tree changes: none

Verdict: STALE — linked code changed since the doc's baseline. Run 'docdiff changes docs/AUTH.md' for the diff.
```

When a doc has several floors it lists each one with its reason and what it covers, says when another floor already contains it, and marks a floor UNRESOLVED when its commit can no longer be found.

### `docdiff changes`

The code changes to a doc's linked files since the doc's baseline.

```bash
docdiff changes <doc> [flags]
```

| Flag | Description |
|------|-------------|
| `--commits` | Commit list only |
| `--summary` | A Markdown digest: files covered, then each commit with its diff |
| `--ai` | The digest plus the doc's current text and instructions, for piping to an assistant |
| `--working-tree` | Include uncommitted changes |
| `--staged` | Include staged changes only |
| `--hide-annotations` | Drop diff hunks whose only changes are `@doc` lines |

```bash
docdiff changes docs/API.md --ai | claude
```

Only files with a changed hunk inside a region the doc owns are shown. Otherwise the command would print another doc's hunk from a shared file and invite an edit for code this doc does not describe.

That narrowing is by **file, not by hunk**. Once a file has one change in scope, its whole diff is shown, including hunks the doc does not own. A diff filtered to single hunks would show fragments without the code around them, and this is the command you read to decide what to edit.

### `docdiff ack`

Marks a doc reviewed when its linked code changed and the doc needed no edit. It records a floor commit (default HEAD) in the ack file. A linked change counts as reviewed when the doc's own last commit or any of its floors contains it, so the doc stops reporting stale until its code changes again.

```bash
docdiff ack <doc>... [--to <ref>] [--amend] [--reason "..."]
docdiff ack --required [--amend] [--reason "..."]
```

| Flag | Description |
|------|-------------|
| `--to <ref>` | Floor commit to ack at (HEAD, a branch, or a sha); default HEAD |
| `--reason` | Why the doc needed no edit. Stored beside the floor and shown by `explain`. |
| `--required` | Ack the docs `check` would have listed as Required for HEAD's own diff and that are still stale: "I reviewed everything my last commit affected" in one command. Takes no doc arguments. |
| `--amend` | Fold the ack file into the current HEAD commit |

Give a reason. An ack asserts "I read this and it is still true", and without a reason a bulk ack cannot later be told from a rubber stamp.

The floor is an existing commit, so the order is: commit the code, run `ack`, commit the ack file.

**`--amend`, and when not to use it.** `--amend` puts the ack in the same commit as the code it reviews. Use it when you are about to land a change and its ack belongs with it. Do not use it to ack code that already landed. The only commit to fold into is then an unrelated one, and rewriting that commit's sha invalidates every floor recorded against it. For a backlog, run `ack` and commit the ack file on its own.

A floor whose commit was rewritten by an amend or a squash is re-anchored to the commit that introduced its record. After a squash landing that is the squash commit, which also contains anything the branch changed *after* the ack. A branch that changes linked code again after acking must ack again before it lands.

#### The ack file

A new repo gets `.docdiff-acks.jsonl`: one record per line, any number of floors per doc.

```jsonl
{"doc":"docs/API.md","commit":"3f2a91c","reason":"handler rename only"}
{"doc":"docs/API.md","commit":"b07d4e2","reason":"logging only"}
{"doc":"docs/GUIDE.md","commit":"3f2a91c"}
```

Add this line to `.gitattributes` so git merges the file by itself:

```
.docdiff-acks.jsonl merge=union
```

Two branches that each ack docs, even the same doc, then merge with no conflict and no lost review. Both records are kept, and after the merge a doc is fresh exactly when every linked change on both sides is contained in some floor or in the doc's own commit. Duplicate lines and floors that another floor contains are harmless; the next `ack` of that doc drops the ones its new floor contains.

Never resolve a conflict in an ack file by keeping one side. That drops the other side's reviews.

#### The legacy ack file

Older repos have `.docdiff-acks.json`: one JSON object with one floor per doc, in which two branches acking the same doc conflict. docdiff still reads it and keeps writing it, so that older docdiff binaries in other checkouts keep working. Nothing converts it automatically.

```bash
docdiff acks migrate
```

This writes `.docdiff-acks.jsonl`, deletes `.docdiff-acks.json`, and prints the `.gitattributes` line. Every docdiff that reads the repo must then be new enough to read the new file; an older one sees no acks and reports those docs stale. If both files exist, every command that reads acks stops with an error until `acks migrate` folds the old file into the new one.

The legacy file accepts both `{doc: sha}` and `{doc: {commit, reason}}`, and writes the second form only when a reason is given, so existing files are not rewritten.

### `docdiff lint`

Checks the health of the link map, independently of staleness. **Problems** exit non-zero. **Advisories** never do.

```bash
docdiff lint [--json] [--summary]
```

| Rule | Level | What it found |
|------|-------|---------------|
| `scope-to-eof-unbounded` | problem | A scoped link runs to the end of the file, and a region above it owns real code. How far the scope should reach is an open question. |
| `mixed-ownership` | problem | A file links the same doc both whole-file and scoped. Whole-file wins, so the scopes do nothing. |
| `fan-out` | problem | One file whole-file-links `lint.fan_out_threshold` or more docs (default 3), so every change to it flags all of them. |
| `scope-drift` | problem | A doc that uses section markers (HTML comments of the form `@scope <name>`) has a marker with no matching code scope, or a code scope with no marker. Docs without markers are not checked. |
| `unlinked` | problem | A doc names neither a linked file, its directory, nor its filename. Nothing routes a reader from the doc to the code. |
| `scope-covers-file` | advisory | A scoped link covers its whole file because nothing above it owns code. The scope narrows nothing. |
| `dir-only` | advisory | The doc names the linked file's directory, or a sibling file, but not the file. |
| `basename-only` | advisory | The doc names the linked file's filename but not its path. |
| `doc-heavy` | advisory, off by default | A doc is larger than `lint.doc_source_ratio_pct` percent of the source linked to it. |
| `dead-ref` | advisory, can be made a problem | A doc names a path that does not exist in the working tree. |
| `dead-ref-record` | advisory | The same, in a doc declared to be a dated record. |

`--summary` prints advisories as one count per rule (`Advisory (976): 220 basename-only, 27 dead-ref, 750 dir-only, …`) and still lists every problem in full. Use it wherever lint runs on every change; otherwise a repo with hundreds of advisory findings prints all of them on every passing run.

`--json` gives every finding its `rule`, and carries a `revision` field: the commit the binary was built from, read from Go's build stamps (suffixed `+dirty` for a build over uncommitted changes, empty with `-buildvcs=false`).

#### Scopes that run to the end of the file

Both scope-to-EOF rules have the same two fixes. Put `@doc -` on the **last line** to say the region deliberately ends at EOF, or put it earlier if the scope should not own everything below.

Terminating is worth doing even when the scope does own the tail. Code appended later then lands outside the region and shows up as orphaned, where otherwise it is silently absorbed by whichever scope reached the end of the file.

The two rules differ in whether a boundary exists above the annotation. With real code owned above it, the reach of the scope is a live question and the rule gates. With nothing owned above it, the scope is usually a deliberate whole-file link, but a scope written at the top and never bounded looks identical from the file's shape, so the finding stays visible as an advisory. A file whose only annotation is scoped is not reported: it owns the whole file either way.

#### Back-link coverage

`unlinked`, `dir-only` and `basename-only` grade how well a doc routes a reader to the files that link to it. Only `unlinked` gates. The other two are weaker coverage, not broken links, and gating on them is what gets a whole check switched off.

A doc whose paths are relative to a subdirectory can say so:

```yaml
docs:
  docs/tauri/RUST-TAURI-PROCESS-LIFECYCLE.md:
    path_prefix: src-tauri/src/
```

A path in that doc is tried as written, then under the prefix, then under each parent of the prefix. The walk up the parents is why this is one string and not a list. A doc that says "paths are relative to `src-tauri/src/` unless they begin with `crates/`" is covered by the one declaration, because the `crates/` paths resolve under `src-tauri/`.

#### Doc weight

Staleness rewards adding text to a doc and nothing rewards removing it, so a doc that agents read before every task only ever costs more to read. `doc-heavy` is the one pressure in the other direction.

It is a ratio because size alone says nothing: a 150 KB doc over 4 MB of code is thinner than a 50 KB doc over 250 KB. A scoped link counts only the lines it owns. Docs under `lint.doc_source_ratio_min_kb` (default 32) are exempt, and so is a doc with no measurable source. Source in a language docdiff does not scan is not counted, so a doc over mostly unscanned code reads heavier than it is.

#### Dead references

`dead-ref` is almost always a file renamed or deleted after the doc was written. It checks the disk, not the scan, so it covers files your config excludes. That matters: once test files are excluded, renaming one puts no doc on review, and this rule is the only thing that notices the doc now points at nothing.

A reference is alive when it exists from the repo root, under the doc's `path_prefix` or a parent of it, relative to the doc's own directory, or as the tail of a real file's path (prose about one subsystem often drops the leading directories). To keep false positives near zero the rule skips fenced code blocks, bare filenames, globs, `<placeholders>`, `$VARIABLE` and `~` paths, URLs, `../` paths, and anything git ignores. A path followed directly by a full stop is not read as a path at all, so it is not checked either.

Once a repo's living docs are clean, make the rule gate:

```yaml
lint:
  dead_refs:
    gate: true            # a dead reference in a living doc fails lint
    dated_records:        # docs that record a past moment keep old paths
      - docs/designs/*-audit-*.md
      - docs/baselines/**
```

A doc matching a `dated_records` glob (an audit, a baseline, an incident write-up) is meant to name files as they were, so its dead references are reported as `dead-ref-record` and never fail the run. They still appear in the `--summary` counts. List only records there: a living doc added to make the gate pass hides the rot the rule exists to catch.

### `docdiff suggest`

Groups orphaned files by the doc they most likely belong to and prints annotation lines ready to paste. The owner is inferred by directory: the nearest ancestor directory containing annotated files votes for its most common doc. Files with no annotated neighbours are listed separately.

```bash
docdiff suggest [--json]
```

### `docdiff stats`

For each doc, how often its linked code was acked against how often the doc itself was edited, over the whole history. A doc that is mostly acked tracks code it does not describe, which makes it a candidate for `gate: structural` or for deletion. Read-only.

```bash
docdiff stats [--json]
```

### `docdiff graph`

The doc-to-file relationships as a graph, in DOT (GraphViz) by default or Mermaid with `--mermaid`. Stale relationships are drawn in red.

```bash
docdiff graph [--mermaid]
```

### `docdiff onboard`

Prints usage instructions written for a coding agent, a snippet to paste into an agent instruction file (`CLAUDE.md`, `AGENTS.md`, `.github/copilot-instructions.md`, `.cursorrules`, `.windsurfrules`), and the bundled docdiff skill. It tells the agent to ask before installing the skill and writes no files itself. It needs no config file and no git repository.

```bash
docdiff onboard
```

## Using docdiff with coding agents

The loop an agent follows for each change:

1. `docdiff check --no-backlinks` lists the docs the change affects. Non-zero exit means work remains.
2. `docdiff changes <doc> --working-tree --hide-annotations` shows the diff for one of them; `docdiff explain <doc>` shows why it is flagged.
3. If the change affects what the doc claims, update the doc and commit code and doc together.
4. If the doc needs no edit, commit, then run one `docdiff ack <doc>... --amend --reason "..."` for all such docs. Never ack a doc that has not been read.

When the working tree carries other people's changes (parallel agents, a shared checkout), stage your own paths and gate on `docdiff check --staged`.

## Configuration

docdiff runs without a config file. To change the defaults, create `.docdiff.yaml` (or `.docdiff.yml`, or `.docdiff.json`) in the project root. The values shown are the defaults unless a comment says otherwise.

```yaml
# The tag to look for in comments.
annotation_tag: "@doc"

# Markdown under this directory is read for the source paths it names. So is
# every linked doc, wherever it lives.
docs_directory: docs

# Files to scan. Empty means every file docdiff can identify.
include: []

# Files to skip. Setting this REPLACES the default list below, so repeat the
# entries you still want. A pattern with no "/" matches the basename at any
# depth, as in .gitignore.
exclude:
  - "vendor/**"
  - "node_modules/**"
  - ".git/**"
  - "dist/**"
  - "build/**"
  - "target/**"
  - "**/target/**"
  - "__pycache__/**"
  - ".venv/**"
  - "venv/**"

# Skip files git ignores.
respect_gitignore: true

# What makes `report` exit 1 in CI mode.
ci:
  fail_on_stale: true
  fail_on_orphaned: false
  fail_on_undocumented_refs: false

# Which changes `check` looks at by default: "working-tree" or "staged".
# The --staged and --files flags still win.
check:
  scope: working-tree

lint:
  fan_out_threshold: 3
  # doc_source_ratio_pct: 12       # unset = doc-heavy is off
  doc_source_ratio_min_kb: 32
  dead_refs:
    gate: false
    dated_records: []

# Per-doc settings (none by default).
docs:
  docs/MODULES.md:
    gate: structural
  docs/tauri/RUST-TAURI-PROCESS-LIFECYCLE.md:
    path_prefix: src-tauri/src/
```

**`gate: structural`** is for docs that inventory files (a module map, an ownership index) and do not describe behaviour. It inverts what flags the doc: a change to which annotations point at it, or a linked file being added, deleted or renamed, makes it stale and gates `check`. Edits to the body of a linked file do not. Moving an annotation within a file never gates. `check --files` treats these docs normally.

**`.docdiffignore`** adds excludes on top of `exclude:`, one glob per line with `#` comments. Use it for committed files that git will not ignore, such as vendored license text or a source file that quotes example annotations.

## Supported languages

| Language | Extensions | Comment styles |
|----------|------------|----------------|
| Go | `.go` | `//`, `/* */` |
| Rust | `.rs` | `//` (so `///` and `//!`), `/* */` (so `/** */`) |
| Java | `.java` | `//`, `/* */`, `/** */` |
| JavaScript, TypeScript | `.js`, `.jsx`, `.ts`, `.tsx`, `.mjs`, `.cjs` | `//`, `/* */` |
| PHP | `.php` | `//`, `#`, `/** */` |
| PowerShell | `.ps1`, `.psm1` | `#`, `<# #>` |
| Python | `.py`, `.pyw` | `#`, `"""`, `'''` |
| Ruby | `.rb`, `.rake` | `#`, `=begin`/`=end` |
| Shell | `.sh`, `.bash` | `#` |
| Vue | `.vue` | `//`, `/* */`, `<!-- -->` |

A file's language is decided by the first of these that matches:

1. **Shebang**: `#!/usr/bin/env python3`, `#!/bin/bash`, `#!/usr/bin/env node`
2. **Editor modeline**: `# vim: ft=ruby`, `# -*- mode: python -*-`
3. **File extension**, from the table above
4. **Content**: `<?php`, `package main`, `import x from '...'`, and similar

So an extensionless script with a shebang is scanned, and a file with an extension not in the table is scanned only when one of the other three steps identifies it.

## CI

```yaml
- name: Check documentation freshness
  run: docdiff report --ci

- name: Check annotation hygiene
  run: docdiff lint --summary
```

### Exit codes

| Command | Exits 1 when |
|---------|--------------|
| `check` | Any doc is listed under Required |
| `report` | It runs in CI mode and finds stale docs (`ci.fail_on_stale`, on by default), orphaned files (`ci.fail_on_orphaned`) or undocumented references (`ci.fail_on_undocumented_refs`) |
| `lint` | Any problem is found |
| any | The command fails, including when both ack files are present |

`report` is in CI mode with `--ci`, and also whenever one of `CI`, `GITHUB_ACTIONS`, `GITLAB_CI`, `JENKINS_URL`, `CIRCLECI`, `TRAVIS` or `BUILDKITE` is set in the environment. Outside CI mode it prints stale docs and exits 0.

### SARIF

For GitHub code scanning:

```yaml
- name: Check docs
  run: docdiff report --sarif > docdiff.sarif

- name: Upload SARIF
  uses: github/codeql-action/upload-sarif@v3
  with:
    sarif_file: docdiff.sarif
```

## Development

```bash
go build -o docdiff ./cmd/docdiff
go test ./...
go test ./internal/language -run TestPHPStrategy
```

This repo uses docdiff on itself. The command sources link to this README; the internals link to `CLAUDE.md`, which records the staleness model and the reasoning behind it in more detail than belongs here.

| Path | What lives there |
|------|------------------|
| `internal/commands/check.go` | `check` |
| `internal/commands/report.go` | `report` |
| `internal/commands/explain.go` | `explain` |
| `internal/commands/changes.go` | `changes` |
| `internal/commands/ack.go` | `ack` |
| `internal/commands/lint.go` | `lint` |
| `internal/commands/suggest.go` | `suggest` |
| `internal/commands/stats.go` | `stats` |
| `internal/commands/graph.go` | `graph` |
| `internal/config/config.go` | The config file's keys and defaults |
| `internal/language/` | One comment-pattern strategy per language |
| `internal/filetype/` | Language detection |
| `internal/scanner/` | Walks the tree and extracts annotations |
| `internal/git/` | The git commands staleness is built on |
| `internal/docparse/` | Reads the source paths a doc names |
| `internal/report/` | Human, JSON and SARIF output |

### Adding a language

A language is a set of comment patterns. Embed `BaseStrategy`, which supplies everything else, including scope extraction:

```go
type LuaStrategy struct {
	BaseStrategy
}

func NewLuaStrategy() *LuaStrategy {
	return &LuaStrategy{
		BaseStrategy: BaseStrategy{
			name:       "lua",
			extensions: []string{".lua"},
			patterns: []*regexp.Regexp{
				regexp.MustCompile(`--[^\n]*`),
			},
		},
	}
}

func (s *LuaStrategy) ExtractAnnotations(content []byte, tag string) []string {
	return s.ExtractFromPatterns(content, tag, s.patterns)
}
```

Then register it in `DefaultRegistry()` in `internal/language/registry.go`. To detect it from a shebang, modeline or content, add entries to the maps in the `internal/filetype/` detector.

## License

MIT

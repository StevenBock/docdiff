# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

docdiff is a language-agnostic CLI tool that detects stale documentation by tracking `@doc` annotations in source code comments. When code files change but their linked documentation hasn't been updated, docdiff flags them as stale.

## Build & Test Commands

```bash
# Build
go build -o docdiff ./cmd/docdiff

# Run all tests
go test ./...

# Run tests for a specific package
go test ./internal/language/...

# Run a single test
go test ./internal/language -run TestPHPStrategy

# Run tests with verbose output
go test -v ./...
```

## Architecture

### Strategy Pattern for Language Support

The `internal/language` package uses a strategy pattern for extensibility:

- `Strategy` interface defines how to extract `@doc` annotations from source files
- `BaseStrategy` provides shared implementation for comment pattern matching
- Each language (Go, Java, PHP, Python, JavaScript, Ruby) implements `Strategy`
- `Registry` maps file extensions to strategies and allows runtime registration

**To add a new language:** Implement `Strategy` interface in a new file, then register it in `DefaultRegistry()` in `registry.go`.

**Annotation scopes.** `@doc <path>` links a whole file to a doc. `@doc <path> #<scope>` (a `#`-prefixed suffix, e.g. `@doc docs/CORE.md #settings.general`) narrows ownership: the scoped annotation owns the code region from its line down to the next annotation, so a change elsewhere in a central/mirror file doesn't flag it. `@doc -` is a region terminator: it closes the current scoped region without assigning the code below it to any doc (`language.Terminator`; kept in `Details` as a boundary, excluded from `FilesByDoc`). `check` matches changed diff hunks against these regions (diff-backed modes only — `--files` and untracked/new files fall back to whole-file). **`report`/`explain`/`graph`/`changes` match them too**, over the commit range baseline..HEAD via `ChangedHunksBetween` + `scopedChangedFiles`: `parseHunks` is diff-text generic, so the same `ownedRegion` logic applies to committed history. Without it a scoped annotation protected against `check` but not against staleness, so a central file with 30 well-placed scopes flagged every doc touching it — the opposite of what scoping is for (18 of Hangar's 19 stale docs). Narrowing is **file-granular, not hunk-granular**, everywhere: once a file has one in-scope changed hunk the whole file counts, and `changes` prints that file's entire diff including hunks the doc doesn't own. Deliberate — a hunk-filtered diff shows fragments without their surroundings, and `changes` is what an author reads to decide what to edit. It also errs toward showing too much, the safe direction for a review command. Pinned by `TestChanges_NarrowsByFileNotByHunk`; if that test ever fails, narrowing went hunk-granular and this paragraph is wrong. Extraction lives in `extractDetailed`/`ExtractDetailed` on `BaseStrategy` (inherited by every language for free); the region + hunk-overlap logic is in `internal/commands/scope.go`.

**`Details` is sorted by line, and that is a contract.** Matching runs one comment pattern at a time, so a file mixing comment styles — a `.vue` with `//` in `<script setup>` and `<!-- -->` in `<template>` — comes out of the match loop grouped by style, with a line-2 annotation sitting after a line-900 one. `extractDetailed` sorts before returning. Consumers that ask positional questions (`lint`'s scope-to-eof asks which annotation is *last*) depend on this; `ownedRegion` deliberately does not, scanning for the nearest following line instead of trusting position, so region ownership stays correct even if the invariant is ever broken again.

### File Type Detection

`internal/filetype/Detector` uses a priority cascade to identify file types:
1. Shebang (`#!/usr/bin/env python`)
2. Editor modelines (`vim: ft=ruby`, `-*- mode: python -*-`)
3. File extension
4. Content heuristics (`<?php`, `package main`, etc.)

### Staleness model

There is **no metadata file**. A doc's "last reviewed" anchor is its own last
commit (`git log -1 -- <doc>`). A doc is stale when a linked source file has a
commit newer than the doc's last commit. Editing code and its doc in the **same
commit** makes them share that anchor, so nothing is stale — one commit per unit
of work, no separate sync step. `computeStaleDocs` (`internal/commands/staleness.go`)
implements this and is shared by `report`, `check`, and `graph`; it narrows each
doc's changed-file list to hunks landing in regions that doc owns. Narrowing is
conservative in every failure direction — a git error, a file with no hunk data
(added/deleted/renamed), or a whole-file annotation all keep the file.

Diff hunks whose every changed line contains the annotation tag are
**annotation-only** (ownership-map churn, not code change). Classification
happens per hunk in `parseHunks` (`internal/git/git.go`, `LineRange.AnnotationOnly`)
and per file in `annotationOnlyDiffFiles` (`internal/commands/difffilter.go`).
`check` moves docs whose only trigger was annotation churn into a non-gating
"Ownership map changed" section (JSON: `ownership_changed`), and
`computeStaleDocs` drops fully-annotation-only files before declaring a doc
stale, so `report`/`graph` stay consistent with `check`.

For the rare "code changed but the doc needs no edit" case, `ack` records a floor
commit for the doc in the ack file (repo root, committed). Staleness is a **tree
diff** from the baseline to HEAD (`ChangedFilesBetween` is `git diff base..HEAD`),
and the baseline is chosen by **ancestry** (`IsAncestor`), never by dates.
`effectiveBaseline` takes the doc's floor when the doc's last commit is its
ancestor, else the doc's commit. A missing/garbage-collected floor falls back to
the doc's own commit, so it never hides real changes.

**Two ack-file formats** (`acks.go`). `.docdiff-acks.json` (legacy): one object,
one floor per doc; two branches acking the same doc conflict in it, and the
resolver drops one review. `.docdiff-acks.jsonl` (lines): one `{doc, commit,
reason}` record per line, sorted, several floors per doc, merged by git's
`merge=union` driver; duplicates and superseded lines are harmless on read, and
a non-record line (conflict markers) is a parse error naming the line, never
skipped. **docdiff never converts on its own**: reading supports both, writing
keeps the format the repo uses (a repo with neither starts on lines), and only
`docdiff acks migrate` converts (writes lines, deletes legacy, prints the
`.gitattributes` line; with both files present it folds legacy in). Both files
present is a hard error in every ack-reading command (`readsAcks` in `root.go`),
because reading either alone silently drops the other's reviews. Why the care:
the binary is installed machine-wide while other checkouts run older binaries
against the same repo.

**Several floors** (`baselineForDoc`). A linked change is reviewed when the doc's
last commit or ANY reachable floor contains it. With exactly one floor the old
`effectiveBaseline` answer is kept; in the **lines format only**, when that floor
and the doc's commit are on different sides of a merge, both count. With several,
`maximalCommits` drops anchors another anchor contains; if more than one remains,
the baseline is `git.VirtualMerge` of them — a commit built with `merge-tree` +
`commit-tree`, with the anchors as parents and fixed author/date, so the same set
always gives the same unreferenced object. Diffing it against HEAD gives exactly
the changes no anchor contains, in HEAD's line numbers, so scope narrowing,
annotation-only filtering, `changes`, `check` and `report` all work on it
unchanged; `<it>..HEAD` lists only commits no anchor reaches. A merge-tree
conflict leaves markers in the tree, which can only over-report. **The legacy
format keeps the old answer byte for byte**, including the case above where it is
wrong (doc edited on one side, acked on the other): two binaries disagreeing
about one repo would be worse. `ack` in the lines format appends and drops that
doc's floors the new floor contains (`keepUnsupersededFloors`, resolved first so
amended floors are judged by their carrier); unresolvable floors are kept. To keep
the ack in the same commit as the code it reviews, `ack --amend` folds
the ack file into HEAD — right when the ack accompanies that code, wrong
for acking a backlog of already-landed work, where amending an unrelated commit
rewrites a sha other floors name. Because a commit cannot contain its own hash in
the ack file, amended-away floors are re-anchored from the ack entry's committed
history when staleness is computed — by **content** (`reanchorFloor`), to the
commit that **introduced** that floor for that doc: the oldest commit of the
newest unbroken run of ack-file versions holding the entry, walked along the ack
file's own history (`PathHistory`, whose parents are the previous commits that
touched the file, so merges are followed rather than flattened). It runs **per
record** (a version "holds" a floor when any of the doc's records names it), and
both file names are **one history** (each version is the union of both files):
otherwise a floor amended away before `acks migrate` would re-anchor to the
migration commit and hide every change between (`TestAcksMigrate_RoundTripKeepsVerdicts`).
After a squash landing every branch sha is gone and each record re-anchors to
the squash commit, which also contains branch changes made after the ack — the
one known under-report, inherent to squashing. A committed record naming a sha
that never existed re-anchors the same way, to the commit that added it: the
two cases look identical. Two earlier answers were each wrong in one direction:

- **A diff regex resolved BACKWARD.** It only sees the entry's *key* line, which
  is exactly what stays constant in the `{commit, reason}` form, so it walked
  back to whenever the key was introduced: first acks converged under `--amend`,
  every re-ack of the same doc did not. It over-reported staleness.
- **"The newest commit whose ack file records the floor" resolved FORWARD.** An
  entry nobody touches is still present in every later version of the file, so
  the newest holder is the last commit to touch the file for *any* doc. One
  `ack --amend` of one doc moved every other doc's floor to that commit and hid
  whatever had changed under them. Since `--amend` always records a sha the amend
  then discards, that was every floor in a repo that uses it. This one
  **under-reported** staleness, which is the direction that matters: the tool
  said "up to date" about docs with unreviewed changes.

The second defect passed every test for months because each fixture acked one
doc. It took two docs and an unrelated ack to show it
(`TestAckAmend_UnrelatedAckDoesNotMoveAnotherDocsFloor`) — the same lesson as
the fixture note below. A committed ack file that does not parse cannot show
that an entry changed, so the walk continues through it; that can only land
early, which over-reports. If no commit records the floor, nothing is
re-anchored, the baseline falls back to the doc's own commit, and `explain` says
UNRESOLVED rather than printing a floor that silently did nothing.

### Core Flow

1. **Scanner** (`internal/scanner`) walks the codebase, uses Detector to identify languages, extracts annotations via Strategy
2. **Git** (`internal/git`) wraps git commands; `LastCommit(path)` is the review anchor, plus range diffs between commits
3. **Report** (`internal/report`) formats output (human, JSON, SARIF)
4. **Commands** (`internal/commands`) wires everything together via Cobra CLI

### Commands

- `check` - Show only docs affected by the current working tree / staged / `--files` set; exits non-zero when an affected doc needs updating (`--json`). Output is split into actionability sections — **Required** (the only one that gates the exit code), **Already updated**, **Ownership map changed** (annotation-only churn, non-gating), **Outstanding from HEAD** (docs the last commit put on review — committing empties the working tree, so without this the post-commit run goes quiet on exactly them; same set as `ack --required`, non-gating, JSON `outstanding_from_head`), and **Back-link hygiene** (`--no-backlinks` to hide it). For diff-backed modes it matches changed hunks against annotation scopes, so a change to one part of a central file only flags the docs that own that part; each scoped Required entry shows which lines hit the scope plus a short excerpt, so update-vs-ack is decidable from the output alone. The agent-focused command.
- `explain <doc>` - One-shot staleness reasoning for a single doc: linked files, review anchor, ack floor, effective baseline, newest linked commit, and whether the working tree contributes — instead of running several `changes` invocations. With several floors it lists each one, whether it re-anchored or is unresolved, its reason, and what it covers (linked files changed by commits it reaches and the doc's commit does not; `git.FilesTouchedOnlyBy`), or that another anchor already contains it. Output for a doc with one floor is unchanged.
- `report` - Show repo-wide stale/orphaned docs (supports `--json`, `--sarif`, `--ci`, `--no-backlinks`)
- `changes <doc>` - Show code changes since the doc's last commit (`--ai`, `--working-tree`, `--staged`, `--hide-annotations` to drop annotation-only diff hunks)
- `acks migrate` - The only path from `.docdiff-acks.json` to `.docdiff-acks.jsonl` (see Staleness model). Never call it implicitly from another command.
- `ack <doc>...` - Record a review floor for a doc whose code changed but text needed no edit (`--to <ref>`; writes the repo's ack file in its own format). `--reason` records why the doc needed no edit alongside the floor; `.docdiff-acks.json` accepts both the original bare-sha form and `{commit, reason}`, and only writes the object form when a reason is given, so existing files are never rewritten. `--amend` folds the floor into the current HEAD commit so code and its ack live in one commit (per the commit-together rule). `ack --required` replays check's Required computation over HEAD's own diff (`ShowCommitHunks`, scope matching and annotation-only filtering included), intersects it with currently-stale docs, and acks that set in one command; composes with `--amend`.
- `lint` - Annotation-map hygiene, independent of staleness (`--json`; `--summary` prints advisories as one count per rule and still lists every problem, for runs that happen on every change). Also reports `doc-heavy` (advisory) for a doc larger than `lint.doc_source_ratio_pct` percent of the source linked to it, off unless set (`docHeavyFindings`; `linkedSourceBytes` counts only the owned lines of a scoped link). Problems (non-zero exit): scope-to-eof-unbounded (a scoped annotation running to EOF with a region above it that owns real code — fix with `@doc -` on the last line to mark it deliberate, or earlier to narrow; a file whose only annotation is scoped is never reported), mixed-ownership (same doc linked whole-file + scoped in one file), fan-out (≥ `lint.fan_out_threshold` distinct whole-file links on one file, default 3), scope-drift (a doc using section markers — HTML comments of the form `@scope <name>` — whose markers don't match code annotation scopes, both directions; marker extraction in `scopeMarkers`, retained as `Result.DocScopeMarkers`; docs without markers are never checked, and section-granular staleness is deliberately NOT built). unlinked (a doc names neither the file, its directory, nor its bare filename, yet the file links to it — nothing routes a task from doc to code). Advisory (never gates): scope-covers-file (a scoped annotation whose whole file is its region, because nothing above owns code — `regionOwnsCodeAbove` in `scope.go` decides which of the two rules applies), plus dir-only and basename-only, the weaker back-link tiers, and dead-ref (a doc's prose names a path missing from the working tree; `deadRefFindings` in `lint.go`, candidates from `docparse.PathCandidates`). dead-ref checks the disk, never the scan set, because its job is the files the scan excludes: renaming an excluded file puts no doc on review. It resolves a reference from the repo root, the doc's prefix chain, the doc's directory, or as the tail of any `git ls-files` path present on disk, and drops gitignored survivors; `PathCandidates` skips fences, bare filenames, globs/placeholders/variables, URLs and `../`. It stays advisory by default and gates only when a repo sets `lint.dead_refs.gate` (`DeadRefsConfig` in `config.go`); docs matching `lint.dead_refs.dated_records` globs (`Config.IsDatedRecord`, doublestar) report as the advisory rule `dead-ref-record` instead, never gating and never dropped. Never flip the default: other repos must not start failing. Keep its false-positive rate near zero — a finding nobody can act on trains people to ignore the rule. Doc reference sets come from the scanner (`Result.DocRefs`), which reads every markdown doc under `docs_directory` PLUS every linked doc elsewhere (CLAUDE.md, README.md, ...); the weaker tiers come from `Result.DocWeakRefs`, where a *dir* mention means any ancestor of any path the doc names — naming a sibling file routes a reader to the directory just as well as naming the directory does.

**Doc reference extraction** (`internal/docparse`) has two deliberately asymmetric readings of the same doc. `ParseIncludingCode` (→ `Result.DocRefs`, back-link coverage) counts paths inside fenced code blocks: `npx vitest run src/Foo.test.ts` really does route an agent to the file. `Parse` (→ `Result.UndocumentedRefs`) skips fences: a command example is not a claim that the doc owns that file. Both expand shell-style brace globs (`dir/{a,b}.go`), and both treat a path as a token via `isPathBoundary` rather than a regex context group — a context group consumes its delimiter, so `a/x.go a/y.go` sharing one space hid every second path.

**A fixture proves the case you imagined; only foreign input proves the case that occurs.** Three defects in the scope-narrowing work — `explain` subtracting the narrowed set instead of the full one, `changes` never being narrowed at all, and the file-vs-hunk granularity question — surfaced only from running a real repro supplied by someone else. The unit tests passed every time, because a self-authored fixture encodes the case its author was already thinking about. This is a structural limit on self-authored tests, not a discipline failure, and it is the same shape as never validating a measurement against a measurement you wrote. Practical consequence when changing matching or staleness: "verified against a real repo" is doing more work than "tests pass", and a concrete repro from a user is worth more than a description of one.

**Matcher changes are monotonic, and that predicts their blast radius.** Widening what the parser recognizes only ever *adds* matches — no existing finding disappears or flips. Every consumer of the reference sets moves in a direction that follows from this, so reason about a matcher change by asking which side of the relation each consumer sits on rather than by measuring one and generalizing:

- **removes** findings where the rule is "the doc doesn't name this file" — `lint`'s unlinked/dir-only/basename-only tiers;
- **adds** findings where the rule is "the doc names a file that doesn't point back" — `report`'s undocumented-refs and `check`'s back-link hygiene.

They are the two directions of one relation. When the fence fix resolved 106 unlinked findings it necessarily also added back-link findings; that is not a regression. The practical consequence: a widening can only ever introduce *new true positives* to a gating config (`ci.fail_on_undocumented_refs`), never change the meaning of an existing one — which is a far smaller risk than "it changes back-link behavior for every repo".

**A structural predicate cannot decide scope ownership — settled by evidence, recorded so it is not retried.** The rule above was going to *silence* the "nothing above owns code" case outright. A predicate was written, pre-committed to a standard, measured over Hangar's 69 findings (47 silence / 22 keep), then checked against independent review of the same files. Three of the 47 were real defects: scopes written at the top of a file and never bounded, which the finding existed to catch and the predicate would have hidden (`lsp-transport.ts` claimed all 316 lines for `#frontend-self-telemetry`; `events.rs` all 86 for `#dev-self-telemetry`; `AccountSyncSettings.test.ts` a Mobile Remote test another doc claims).

The predicate infers "nothing above owns code" ⇒ "the author meant whole-file ownership". That inference is invalid: it is equally consistent with "the author wrote a scope and never bounded it", and those two are structurally identical. Only reading what the scope *names* against what the code *does* separates them. **It was a 94%-accurate prior dressed up as a decision procedure** — which is the sentence to weigh the next plausible structural predicate against, because the next one will fail the same way.

So the observation was kept and the silencing was dropped: the weak case became `scope-covers-file` (advisory, still visible) rather than nothing. Two properties worth preserving if this is ever revisited — a finding that should have been advisory is noise, while one that should have gated and didn't is a defect nobody sees, so unknown-boundary gates; and the three defects were only findable *because* the rule still fired, which is the general argument against shipping a silencer ahead of the review that would validate it.

## Configuration

Reads `.docdiff.yaml` or `.docdiff.json` from project root. Key settings:
- `annotation_tag` - Customizable (default `@doc`)
- `include/exclude` - Glob patterns for file scanning. A pattern without a `/` matches the basename at any depth (gitignore-like).
- `respect_gitignore` - Skip files git ignores via `git check-ignore` (default `true`)
- `ci.fail_on_stale` - Exit code behavior
- `lint.fan_out_threshold` - Whole-file links on one file before `lint` flags fan-out (default `3`)
- `lint.doc_source_ratio_pct` - Doc size, as a percentage of the source linked to it, above which `lint` reports the doc as `doc-heavy` (advisory; unset = off). `lint.doc_source_ratio_min_kb` (default `32`) exempts small docs. Staleness rewards adding text and nothing rewards removing it, so this is the only pressure in the other direction. **It is a ratio because an absolute size budget was tried first and was wrong:** on Hangar a 100 KB budget flagged five docs, and four of them sat at or below the repo's median doc-to-source ratio — they were big because their subsystems were. Source in a language the scanner does not read is invisible to the denominator, so a doc over mostly-unscanned code reads heavier than it is; a doc with no measurable source is skipped rather than reported.- `check.scope` - Pin check's default changed-set source per repo (`staged` or `working-tree`); `--staged`/`--files` flags still win. Scope is never inferred from tree state (check-before-staging would narrow to an empty set). Human output notes files the chosen scope leaves out (staged mode) or silently includes (working-tree mode with a dirty index).
- `docs.<path>.path_prefix` - What that doc's relative paths hang off (e.g. `src-tauri/src/`), for docs that don't write repo-root-relative paths. Resolution order: literal path, then the declared prefix, then **each parent of the prefix** (`prefixChain` in `internal/docparse`). The walk-up is why this is a single string and not a list — docs that declare a root normally carve out a nested exception ("relative to `src-tauri/src/` unless they begin with `crates/`"), and one declaration covers both. A list is only warranted if a doc turns up with two roots that aren't nested; don't add one speculatively.
- `docs.<path>.gate: structural` - Inverts flagging polarity for that doc: annotation-map changes and linked-file add/delete/rename gate (`check`) and stale (`report`); body edits do not. Pure annotation moves within a file (equal per-doc multisets of scopes over annotation-only hunks) never gate; an annotation changed inside a code hunk gates conservatively. Shared logic in `internal/commands/structural.go` (`annotationDeltasByFile`, `structuralTriggers`); applied in `check`'s structural pass and `computeStaleDocs` (whole-repo diff + `--name-status` per baseline, cached). Diff-backed modes only — `--files` mode keeps normal behavior for these docs.

A `.docdiffignore` file (one glob per line, `#` comments) adds extra excludes on top of `exclude:` — use it for committed files git won't ignore (vendored license text, local notes).

package commands

// @doc README.md

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/spf13/cobra"

	"github.com/StevenBock/docdiff/internal/git"
	"github.com/StevenBock/docdiff/internal/report"
	"github.com/StevenBock/docdiff/internal/scanner"
)

var (
	ackTo       string
	ackAmend    bool
	ackRequired bool
	ackReason   string
)

var ackCmd = &cobra.Command{
	Use:   "ack <doc>... | ack --required",
	Short: "Mark a doc reviewed even though it needed no change",
	Long: `Acknowledge that a doc is up to date even though its linked code changed.

Normally a doc is marked reviewed by editing it in the same commit as its code.
When you review the code and decide the doc needs NO edit, there is nothing to
commit against it — so 'ack' records a floor commit (default HEAD) for the doc.
Staleness is then measured from the newer of the doc's own last commit and this
floor, so the doc stops being reported stale until its linked code changes again.

The floor is an existing commit, so there is no chicken-and-egg: commit your
code first, then run 'docdiff ack <doc>' and commit the ack file.

The ack file is ` + acksLogFile + ` (one record per line, several floors per doc,
merged by git with '` + gitattributesLine + `' in .gitattributes), or ` + legacyAcksFile + `
in a repo that has not run 'docdiff acks migrate'. ack writes whichever the repo
already uses. Never resolve a merge conflict in either by keeping one side.

To keep code and its ack in ONE commit (per the commit-together rule), use
--amend: commit your code, then 'docdiff ack <doc> --amend' folds the floor
into that same commit so it points at exactly the code it reviews.

--required acks, in one command, exactly the docs 'check' would have flagged
as Required for HEAD's own diff (scope matching included) and that are still
stale — i.e. "I reviewed everything my last commit affected; no docs needed
edits". Composes with --amend.

--reason records WHY the doc needed no edit, next to the floor commit. An ack
asserts "I read this and it is still true"; without a reason, a bulk ack is
indistinguishable from a rubber stamp when someone revisits it later.`,
	Args: cobra.ArbitraryArgs,
	RunE: runAck,
}

func init() {
	ackCmd.Flags().StringVar(&ackTo, "to", "", "floor commit to ack at (HEAD, branch, or sha); default HEAD")
	ackCmd.Flags().BoolVar(&ackAmend, "amend", false, "fold the ack file into the current HEAD commit (single-commit review)")
	ackCmd.Flags().BoolVar(&ackRequired, "required", false, "ack the docs check would require for HEAD's own diff (no doc args)")
	ackCmd.Flags().StringVar(&ackReason, "reason", "", "why the doc needed no edit; recorded alongside the floor commit")
	rootCmd.AddCommand(ackCmd)
}

func runAck(cmd *cobra.Command, args []string) error {
	g := git.New(rootDir)

	switch {
	case ackRequired && len(args) > 0:
		return fmt.Errorf("--required computes its own doc set; drop the doc arguments")
	case !ackRequired && len(args) == 0:
		return fmt.Errorf("requires at least 1 doc argument (or --required)")
	}

	if ackRequired {
		if ackTo != "" {
			return fmt.Errorf("--required always acks at HEAD; drop --to")
		}
		required, err := requiredDocsAtHead(g, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		if len(required) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "Nothing to ack: HEAD's diff requires no doc updates.")
			return nil
		}
		args = required
	}

	ref := ackTo
	if ref == "" {
		ref = "HEAD"
	}
	sha, err := g.ResolveShort(ref)
	if err != nil {
		return fmt.Errorf("failed to resolve %q: %w", ref, err)
	}

	acks, format, err := loadAckSet(rootDir)
	if err != nil {
		return fmt.Errorf("failed to load acks: %w", err)
	}
	// Keep whatever format the repo already uses: other checkouts may run an
	// older docdiff that reads only the legacy file. A repo with no ack file
	// yet starts in the mergeable format.
	created := format == ackFormatNone
	if created {
		format = ackFormatLines
	}
	file := format.fileName()

	out := cmd.OutOrStdout()
	for _, doc := range args {
		doc = filepath.ToSlash(doc)
		if _, statErr := os.Stat(filepath.Join(rootDir, doc)); statErr != nil {
			return fmt.Errorf("doc not found: %s", doc)
		}
		entry := ackEntry{Commit: sha, Reason: ackReason}
		if format == ackFormatLegacy {
			acks[doc] = []ackEntry{entry}
		} else {
			acks[doc] = append(keepUnsupersededFloors(g, doc, acks[doc], sha), entry)
		}
		suffix := ""
		if ackReason != "" {
			suffix = fmt.Sprintf(" — %s", ackReason)
		}
		fmt.Fprintf(out, "Acked %s at %s%s (won't report stale until its linked code changes again)\n", doc, sha, suffix)
	}
	if ackReason == "" {
		fmt.Fprintf(out, "\nNo --reason recorded: in six months these are indistinguishable from a rubber stamp.\n")
	}

	if err := saveAcks(rootDir, format, acks); err != nil {
		return fmt.Errorf("failed to save acks: %w", err)
	}
	if created {
		writeGitattributesHint(out, g)
	}

	sort.Strings(args)
	if ackAmend {
		if err := g.StageAndAmend(file); err != nil {
			return fmt.Errorf("failed to amend %s into HEAD: %w", file, err)
		}
		fmt.Fprintf(out, "\nFolded %s into HEAD — code and its ack now share one commit.\n", file)
		return nil
	}
	fmt.Fprintf(out, "\nCommit %s to share these acknowledgements.\n", file)
	return nil
}

// keepUnsupersededFloors drops the doc's floors that newFloor makes redundant —
// those it contains — so the line file does not grow by one line per ack
// forever. Each floor is resolved first, so a floor an amend rewrote is judged
// by the commit that carries it now. A floor that cannot be resolved is kept:
// it hides nothing, and deleting a record is the one thing the union merge
// cannot be trusted to put right. If a merge brings a dropped line back it is
// redundant again, never wrong.
func keepUnsupersededFloors(g *git.Git, doc string, entries []ackEntry, newFloor string) []ackEntry {
	var kept []ackEntry
	for _, e := range entries {
		f := resolveFloorState(g, doc, e)
		if f.Reachable {
			if anc, err := g.IsAncestor(f.Floor, newFloor); err == nil && anc {
				continue
			}
		}
		kept = append(kept, e)
	}
	return kept
}

func writeGitattributesHint(out io.Writer, g *git.Git) {
	if attr, err := g.MergeAttribute(acksLogFile); err == nil && attr == "union" {
		fmt.Fprintf(out, "\n.gitattributes already merges %s with merge=union.\n", acksLogFile)
		return
	}
	fmt.Fprintf(out, "\nAdd this line to .gitattributes and commit it, so git merges acknowledgements from\n")
	fmt.Fprintf(out, "two branches by itself instead of conflicting:\n\n    %s\n", gitattributesLine)
}

var acksCmd = &cobra.Command{
	Use:   "acks",
	Short: "Manage the acknowledgement file",
}

var acksMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Convert " + legacyAcksFile + " to the mergeable " + acksLogFile,
	Long: `Convert the acknowledgement file to the mergeable format.

` + legacyAcksFile + ` is one JSON object with one floor per doc. When two branches ack
the same doc, merging them conflicts in that file, and resolving it by keeping
one side drops the other side's review.

` + acksLogFile + ` holds one record per line and any number of floors per doc. With
'` + gitattributesLine + `' in .gitattributes, git merges it by itself: both
sides' records are kept, and a change counts as reviewed when any floor
contains it.

This command writes ` + acksLogFile + ` with every record from ` + legacyAcksFile + `, deletes
` + legacyAcksFile + `, and prints the .gitattributes line to add. If both files exist
(a branch that still writes the old file merged with one that migrated), it
folds the old file's records into the new one. docdiff never migrates on its
own: other checkouts may still run a docdiff that reads only the old file.`,
	Args: cobra.NoArgs,
	RunE: runAcksMigrate,
}

func init() {
	acksCmd.AddCommand(acksMigrateCmd)
	rootCmd.AddCommand(acksCmd)
}

func runAcksMigrate(cmd *cobra.Command, args []string) error {
	out := cmd.OutOrStdout()
	g := git.New(rootDir)
	legacyPath := filepath.Join(rootDir, legacyAcksFile)
	linesPath := filepath.Join(rootDir, acksLogFile)

	format, err := detectAckFormat(rootDir)
	both := err == errBothAckFiles
	if err != nil && !both {
		return err
	}
	if format == ackFormatLines {
		fmt.Fprintf(out, "Already migrated: %s is in use.\n", acksLogFile)
		writeGitattributesHint(out, g)
		return nil
	}

	merged := ackSet{}
	if both {
		data, err := os.ReadFile(linesPath)
		if err != nil {
			return err
		}
		existing, err := parseAckLines(data)
		if err != nil {
			return err
		}
		merged.union(existing)
	}
	moved := 0
	if format == ackFormatLegacy || both {
		data, err := os.ReadFile(legacyPath)
		if err != nil {
			return err
		}
		legacy, err := parseLegacyAcks(data)
		if err != nil {
			return fmt.Errorf("%s: %w", legacyAcksFile, err)
		}
		for _, entries := range legacy {
			moved += len(entries)
		}
		merged.union(legacy)
	}

	if err := saveAcks(rootDir, ackFormatLines, merged); err != nil {
		return err
	}
	if format == ackFormatLegacy || both {
		if err := os.Remove(legacyPath); err != nil {
			return err
		}
	}

	switch {
	case both:
		fmt.Fprintf(out, "Folded %d record(s) from %s into %s and deleted %s.\n", moved, legacyAcksFile, acksLogFile, legacyAcksFile)
	case format == ackFormatLegacy:
		fmt.Fprintf(out, "Moved %d record(s) from %s to %s and deleted %s.\n", moved, legacyAcksFile, acksLogFile, legacyAcksFile)
	default:
		fmt.Fprintf(out, "No acknowledgements yet: created an empty %s, which 'docdiff ack' will use from now on.\n", acksLogFile)
	}
	writeGitattributesHint(out, g)
	fmt.Fprintf(out, "\nThen commit the change, for example:\n\n    git add %s .gitattributes", acksLogFile)
	if format == ackFormatLegacy || both {
		fmt.Fprintf(out, " %s", legacyAcksFile)
	}
	fmt.Fprintf(out, "\n    git commit -m \"Migrate docdiff acknowledgements to %s\"\n", acksLogFile)
	fmt.Fprintf(out, "\nEvery docdiff that reads this repo must be new enough to read %s; an older one sees no acknowledgements.\n", acksLogFile)
	return nil
}

// requiredDocsAtHead computes the docs `check` would have flagged as Required
// for HEAD's own diff — same scope matching, same annotation-only filtering —
// intersected with the currently-stale set. Required is pre-commit vocabulary;
// this replays it post-commit so one command acks exactly what the last commit
// put on review.
func requiredDocsAtHead(g *git.Git, errOut io.Writer) ([]string, error) {
	s := scanner.New(cfg, registry)
	scanResult, err := s.Scan(rootDir)
	if err != nil {
		return nil, fmt.Errorf("scan failed: %w", err)
	}
	return docsRequiredByHead(g, scanResult, computeStaleDocs(g, scanResult, errOut))
}

// docsRequiredByHead is requiredDocsAtHead's core, taking an existing scan and
// stale set so `check` can reuse it to label its hidden-stale docs without
// re-scanning.
func docsRequiredByHead(g *git.Git, scanResult *scanner.Result, stale map[string]*report.StaleDoc) ([]string, error) {
	changedList, err := g.FilesChangedInCommit("HEAD", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list HEAD's changed files: %w", err)
	}
	changedInHead := make(map[string]bool, len(changedList))
	for _, f := range changedList {
		changedInHead[f] = true
	}

	rawHunks, err := g.ShowCommitHunks("HEAD", cfg.AnnotationTag)
	if err != nil {
		return nil, fmt.Errorf("failed to diff HEAD: %w", err)
	}
	hunks, annOnlyFiles := splitAnnotationHunks(rawHunks)

	var docs []string
	for doc, files := range scanResult.FilesByDoc {
		if changedInHead[doc] {
			continue // doc was edited in HEAD: updated, not required
		}
		if stale[doc] == nil {
			continue // already fresh (or already acked): nothing to do
		}
		for _, f := range files {
			if !changedInHead[f] || annOnlyFiles[f] {
				continue
			}
			if hit, _ := fileHitsDoc(scanResult.Annotations[f], doc, hunks); hit {
				docs = append(docs, doc)
				break
			}
		}
	}
	sort.Strings(docs)
	return docs, nil
}

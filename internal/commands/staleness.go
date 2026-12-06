package commands

// @doc CLAUDE.md

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/StevenBock/docdiff/internal/git"
	"github.com/StevenBock/docdiff/internal/report"
	"github.com/StevenBock/docdiff/internal/scanner"
)

type reviewBaseline struct {
	DocCommit string
	// The Ack* fields describe the doc's floor when it has exactly one — the
	// only case a legacy ack file can hold. Floors has every floor.
	AckRecorded   string
	AckFloor      string
	AckReanchored bool
	// AckUnresolved marks a recorded floor that is unreachable AND could not be
	// re-anchored. The ack then hides nothing (the baseline falls back to the
	// doc's own commit), but silently: the doc reappears as needing review with
	// no hint that its ack failed to resolve rather than simply being old.
	AckUnresolved bool
	Floors        []floorState
	// Anchors are the commits Effective stands for when there is more than
	// one: no anchor is an ancestor of another, so Effective is their virtual
	// merge (git.VirtualMerge). Empty when Effective is a single real commit.
	Anchors []string
	// VirtualErr is set when the virtual merge could not be built; Effective
	// then falls back to one anchor, which can only over-report.
	VirtualErr error
	Effective  string
}

// floorState is one recorded floor as resolved against the current history.
type floorState struct {
	Recorded   string
	Reason     string
	Floor      string
	Reanchored bool
	Unresolved bool
	// Reachable is true when Floor is an ancestor of HEAD. Only a reachable
	// floor can cover a change; any other floor hides nothing.
	Reachable bool
}

// computeStaleDocs returns docs whose linked files changed (in committed
// history) since the doc itself was last committed. Each doc's own last commit
// is the "reviewed" anchor — editing code and doc together in one commit makes
// them share that anchor, so nothing is stale. `ack` floors (the ack file) can
// move the anchor forward for docs reviewed without an edit. Warnings go to
// errOut.
func computeStaleDocs(g *git.Git, res *scanner.Result, errOut io.Writer) map[string]*report.StaleDoc {
	filesByDoc := res.FilesByDoc
	stale := make(map[string]*report.StaleDoc)

	acks, err := loadAcks(rootDir)
	if err != nil {
		fmt.Fprintf(errOut, "Warning: failed to load %s: %v\n", ackFileLabel(rootDir), err)
		acks = ackSet{}
	}

	structural := map[string]bool{}
	if cfg != nil {
		structural = cfg.StructuralDocs()
	}

	// Structural docs are evaluated even when no file currently links them —
	// removing a doc's last annotation IS a structural change.
	docSet := make(map[string]bool, len(filesByDoc)+len(structural))
	for doc := range filesByDoc {
		docSet[doc] = true
	}
	for doc := range structural {
		docSet[doc] = true
	}

	structuralRanges := make(map[string]*structuralRange)

	for doc := range docSet {
		files := filesByDoc[doc]
		if len(files) == 0 && !structural[doc] {
			continue
		}

		baseline, err := baselineForDoc(g, doc, acks)
		if err != nil {
			fmt.Fprintf(errOut, "Warning: failed to find last commit for %s: %v\n", doc, err)
			continue
		}

		lastHash := baseline.Effective
		if lastHash == "" {
			continue // doc not committed and not acked; nothing to compare against
		}

		var changed []string
		if structural[doc] {
			changed = structuralChangedFiles(g, doc, lastHash, files, structuralRanges, errOut)
		} else {
			changed, err = g.ChangedFilesBetween(lastHash, "HEAD", files)
			if err != nil {
				fmt.Fprintf(errOut, "Warning: failed to check changes for %s (%s..HEAD): %v\n", doc, lastHash, err)
				continue
			}
			changed = dropAnnotationOnlyChanges(g, lastHash, "HEAD", changed)
			// Match hunks against the doc's owned regions, exactly as `check`
			// does for the working tree. A scoped annotation that owns lines
			// 387-431 must not be flagged by a change at line 889.
			changed = scopedChangedFiles(g, doc, lastHash, "HEAD", changed, res.Annotations, cfg.AnnotationTag)
		}

		if len(changed) > 0 {
			commitInfo, _ := g.CommitInfo(lastHash)
			stale[doc] = &report.StaleDoc{
				Path:           doc,
				LastHash:       lastHash,
				LastCommitInfo: commitInfo,
				FilesChanged:   len(changed),
				ChangedFiles:   changed,
			}
		}
	}

	return stale
}

// structuralRange caches the whole-repo diff analysis for one baseline hash so
// several structural docs sharing an anchor don't re-run git.
type structuralRange struct {
	deltas     map[string]*fileAnnDelta
	nameStatus []git.NameStatus
}

// structuralChangedFiles applies the inverted (gate: structural) polarity over
// committed history: annotation-map changes and linked-file add/rename since
// the baseline make the doc stale; body edits never do.
func structuralChangedFiles(g *git.Git, doc, lastHash string, files []string, cache map[string]*structuralRange, errOut io.Writer) []string {
	r := cache[lastHash]
	if r == nil {
		diff, err := g.Diff(lastHash, "HEAD", nil)
		if err != nil {
			fmt.Fprintf(errOut, "Warning: failed to diff %s..HEAD for structural doc %s: %v\n", lastHash, doc, err)
			return nil
		}
		ns, err := g.NameStatusBetween(lastHash, "HEAD", nil)
		if err != nil {
			fmt.Fprintf(errOut, "Warning: failed to get name-status %s..HEAD for %s: %v\n", lastHash, doc, err)
			return nil
		}
		r = &structuralRange{deltas: annotationDeltasByFile(diff, cfg.AnnotationTag), nameStatus: ns}
		cache[lastHash] = r
	}

	linked := make(map[string]bool, len(files))
	for _, f := range files {
		linked[f] = true
	}
	trigFiles, _ := structuralTriggers(doc, r.deltas, r.nameStatus, nil, func(f string) bool { return linked[f] })
	return uniqueSorted(trigFiles)
}

// dropAnnotationOnlyChanges removes files whose entire diff in from..to is
// annotation churn — a moved or retargeted annotation line changes the
// ownership map, not the behavior a doc describes, so it must not stale it (keeps
// report/graph consistent with check, which stops gating those files too).
// Best-effort: on any git error the list passes through unfiltered.
func dropAnnotationOnlyChanges(g *git.Git, from, to string, changed []string) []string {
	if len(changed) == 0 || cfg == nil || cfg.AnnotationTag == "" {
		return changed
	}
	diff, err := g.Diff(from, to, changed)
	if err != nil {
		return changed
	}
	annOnly := annotationOnlyDiffFiles(diff, cfg.AnnotationTag)
	if len(annOnly) == 0 {
		return changed
	}
	kept := make([]string, 0, len(changed))
	for _, f := range changed {
		if !annOnly[f] {
			kept = append(kept, f)
		}
	}
	return kept
}

// baselineForDoc finds the doc's review baseline. A linked change counts as
// reviewed when the doc's own last commit or ANY of its reachable floors
// contains it. With one anchor that is a plain commit, as it always was; with
// several that are not ancestors of one another (two branches each reviewed
// their own changes, then merged) it is their virtual merge, so diffing it
// against HEAD shows exactly the changes no anchor contains.
func baselineForDoc(g *git.Git, doc string, acks ackSet) (reviewBaseline, error) {
	docCommit, err := g.LastCommit(doc)
	if err != nil {
		return reviewBaseline{}, err
	}

	b := reviewBaseline{DocCommit: docCommit}
	for _, e := range acks[doc] {
		b.Floors = append(b.Floors, resolveFloorState(g, doc, e))
	}

	if len(b.Floors) <= 1 {
		var f floorState
		if len(b.Floors) == 1 {
			f = b.Floors[0]
		}
		b.AckRecorded, b.AckFloor = f.Recorded, f.Floor
		b.AckReanchored, b.AckUnresolved = f.Reanchored, f.Unresolved
		b.Effective = effectiveBaseline(g, docCommit, f.Floor)
		// effectiveBaseline keeps the doc's commit when the floor is not its
		// descendant. That is right when the floor is older, and wrong when the
		// two sit on different sides of a merge: then each covers changes the
		// other does not. A repo still on the legacy file keeps the old answer
		// byte for byte — other checkouts run older binaries against it, and
		// two binaries disagreeing about one repo is worse than either answer.
		if f.Reachable && docCommit != "" && b.Effective == docCommit && !usesLegacyAcks() {
			if older, err := g.IsAncestor(f.Floor, docCommit); err == nil && !older {
				b.setVirtual(g, []string{docCommit, f.Floor})
			}
		}
		return b, nil
	}

	anchors := []string{}
	if docCommit != "" {
		anchors = append(anchors, docCommit)
	}
	for _, f := range b.Floors {
		if f.Reachable {
			anchors = append(anchors, f.Floor)
		}
	}
	anchors = maximalCommits(g, anchors)
	switch len(anchors) {
	case 0:
		b.Effective = docCommit
	case 1:
		b.Effective = anchors[0]
	default:
		b.setVirtual(g, anchors)
	}
	return b, nil
}

func usesLegacyAcks() bool {
	format, err := detectAckFormat(rootDir)
	return err == nil && format == ackFormatLegacy
}

func resolveFloorState(g *git.Git, doc string, e ackEntry) floorState {
	floor, reanchored := resolveAckFloor(g, doc, e.Commit)
	f := floorState{Recorded: e.Commit, Reason: e.Reason, Floor: floor, Reanchored: reanchored}
	if !reanchored {
		if reachable, err := g.IsAncestor(e.Commit, "HEAD"); err == nil && !reachable {
			f.Unresolved = true
		}
	}
	if reachable, err := g.IsAncestor(floor, "HEAD"); err == nil && reachable {
		f.Reachable = true
	}
	return f
}

// maximalCommits drops every commit that is an ancestor of (or the same as)
// another in the list, keeping the first spelling of each. What remains are the
// commits none of the others contains.
func maximalCommits(g *git.Git, commits []string) []string {
	type c struct{ short, full string }
	var uniq []c
	seen := map[string]bool{}
	for _, s := range commits {
		full, err := g.FullHash(s)
		if err != nil || full == "" {
			continue
		}
		if !seen[full] {
			seen[full] = true
			uniq = append(uniq, c{s, full})
		}
	}
	var out []string
	for i, a := range uniq {
		covered := false
		for j, other := range uniq {
			if i == j {
				continue
			}
			if anc, err := g.IsAncestor(a.full, other.full); err == nil && anc {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, a.short)
		}
	}
	return out
}

var (
	virtualMu   sync.Mutex
	virtualMemo = map[string]string{}
)

// setVirtual makes Effective the virtual merge of anchors. On failure it falls
// back to the first anchor — a real commit that contains less than the merge,
// so the doc can only look more stale than it is.
func (b *reviewBaseline) setVirtual(g *git.Git, anchors []string) {
	b.Anchors = anchors
	var fulls []string
	for _, a := range anchors {
		full, err := g.FullHash(a)
		if err != nil {
			b.VirtualErr, b.Effective = err, anchors[0]
			return
		}
		fulls = append(fulls, full)
	}
	sort.Strings(fulls) // the same set must give the same commit
	key := rootDir + "\x00" + strings.Join(fulls, " ")

	virtualMu.Lock()
	defer virtualMu.Unlock()
	if v, ok := virtualMemo[key]; ok {
		b.Effective = v
		return
	}
	full, err := g.VirtualMerge(fulls)
	if err != nil {
		b.VirtualErr, b.Effective = err, anchors[0]
		return
	}
	short, err := g.ResolveShort(full)
	if err != nil {
		short = full
	}
	virtualMemo[key] = short
	b.Effective = short
}

func resolveAckFloor(g *git.Git, doc, recorded string) (string, bool) {
	if recorded == "" {
		return "", false
	}

	if reachable, err := g.IsAncestor(recorded, "HEAD"); err == nil && reachable {
		return recorded, false
	}

	if reanchored := reanchorFloor(g, doc, recorded); reanchored != "" {
		return reanchored, true
	}

	// Couldn't identify the successor. Returning the unreachable sha makes
	// effectiveBaseline fall back to the doc's own commit, so the ack hides
	// nothing — better than landing on some older commit that merely mentions
	// the doc, which reads as success while under-reporting freshness.
	return recorded, false
}

// reanchorFloor finds the commit that INTRODUCED `recorded` as the floor for
// `doc` — the commit that carried this ack after an amend or squash rewrote the
// sha it names. That is the oldest commit of the newest unbroken run of ack-file
// versions holding the entry, found by walking the ack file's own history.
//
// Two earlier answers were each wrong in one direction, and the pair is the
// reason this is a walk rather than a search:
//
//   - A diff regex (`git log -G` on the key line) resolved BACKWARD. In the
//     `{commit, reason}` form the sha lives on a nested line, so a floor update
//     leaves the key line as unchanged context and the search walks past the
//     real commit to whenever the key was introduced. `ack --amend` never
//     converged for a doc carrying a reason. Over-reported staleness only.
//   - "The newest commit whose ack file records the floor" resolved FORWARD. An
//     entry nobody touches is still recorded by every later version of the
//     file, so the newest holder is simply the last commit to touch the file for
//     ANY doc. One `ack --amend` of one doc moved every other doc's floor up to
//     that commit and hid whatever had changed under them — and since --amend
//     always records a sha the amend then discards, that was every floor.
//
// The entry's value is what identifies the review, and the first commit to
// hold that value is the one that made it.
func reanchorFloor(g *git.Git, doc, recorded string) string {
	h := loadAckHistory(g)
	if h == nil {
		return ""
	}
	holds := func(sha string) bool {
		for _, e := range h.entries[sha][doc] {
			if e.Commit == recorded {
				return true
			}
		}
		return false
	}

	carrier := ""
	for _, c := range h.commits {
		if holds(c.Hash) {
			carrier = c.Hash
			break
		}
	}
	if carrier == "" {
		return ""
	}

	for {
		next := ""
		for _, p := range h.parents[carrier] {
			if holds(p) {
				next = p
				break
			}
		}
		// A version that cannot be parsed cannot show the entry changed, so the
		// walk continues through it. That can only land earlier than the truth,
		// and an early floor reports too much rather than hiding a change.
		if next == "" {
			for _, p := range h.parents[carrier] {
				if h.unreadable[p] {
					next = p
					break
				}
			}
		}
		if next == "" {
			break
		}
		carrier = next
	}

	short, err := g.ResolveShort(carrier)
	if err != nil {
		return carrier
	}
	return short
}

// ackHistory is the committed ack records as they stood at every commit that
// touched either ack file. Both files are one history: at a migration commit
// the new file holds what the old one held a commit earlier, so a floor
// introduced before the migration still re-anchors to the commit that
// introduced it, not to the migration. A commit where both files are absent
// has an empty entry set: it records nothing. A commit where one does not parse
// is `unreadable`, which is different — its contents are unknown, not empty.
type ackHistory struct {
	commits    []git.PathCommit // newest first
	parents    map[string][]string
	entries    map[string]ackSet
	unreadable map[string]bool
}

// One staleness pass asks about every doc, and each answer needs the same file
// history, so it is read once per HEAD. Keyed by HEAD because an amend in the
// same process (tests, `ack --amend` followed by a re-check) changes it.
var (
	ackHistoryMu   sync.Mutex
	ackHistoryHead string
	ackHistoryMemo *ackHistory
)

func loadAckHistory(g *git.Git) *ackHistory {
	head, err := g.HeadFull()
	if err != nil || head == "" {
		return nil
	}

	ackHistoryMu.Lock()
	defer ackHistoryMu.Unlock()
	if ackHistoryMemo != nil && ackHistoryHead == head {
		return ackHistoryMemo
	}

	commits, err := g.PathHistory(acksFileNames...)
	if err != nil || len(commits) == 0 {
		return nil
	}
	refs := make([]string, len(commits))
	for i, c := range commits {
		refs[i] = c.Hash
	}
	versionsByFile := make(map[string][]git.FileVersion, len(acksFileNames))
	for _, name := range acksFileNames {
		versions, err := g.ShowFileAtEach(refs, name)
		if err != nil {
			return nil
		}
		versionsByFile[name] = versions
	}

	h := &ackHistory{
		commits:    commits,
		parents:    make(map[string][]string, len(commits)),
		entries:    make(map[string]ackSet, len(commits)),
		unreadable: map[string]bool{},
	}
	for i, c := range commits {
		h.parents[c.Hash] = c.Parents
		for _, name := range acksFileNames {
			v := versionsByFile[name][i]
			if !v.Exists {
				continue
			}
			entries, err := parseAckFile(name, []byte(v.Content))
			if err != nil {
				h.unreadable[c.Hash] = true
				continue
			}
			if h.entries[c.Hash] == nil {
				h.entries[c.Hash] = ackSet{}
			}
			h.entries[c.Hash].union(entries)
		}
	}

	ackHistoryHead, ackHistoryMemo = head, h
	return h
}

// effectiveBaseline picks the review anchor: the newer of the doc's own last
// commit and its ack floor. A missing or unresolvable ack falls back to the
// doc's commit, so a stale/garbage-collected ack never hides real changes.
func effectiveBaseline(g *git.Git, docCommit, ackedSha string) string {
	if ackedSha == "" {
		return docCommit
	}
	if docCommit == "" {
		return ackedSha
	}
	// The ack moves the anchor forward only if the doc's commit is an ancestor
	// of it. Otherwise the doc's own commit is already at least as new.
	if anc, err := g.IsAncestor(docCommit, ackedSha); err == nil && anc {
		return ackedSha
	}
	return docCommit
}

package commands

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/StevenBock/docdiff/internal/git"
	"github.com/StevenBock/docdiff/internal/scanner"
)

// These tests prove the point of the line format: two branches that each
// acknowledge docs merge with no conflict in the ack file and no lost review.
// Every one runs real `git merge` in a real repository with the union driver
// configured the way a repo is told to configure it.

// setupMergeProject is setupTestProject plus a second file linked to API.md
// (so two branches can change different linked code) and the .gitattributes
// line `docdiff acks migrate` prints.
func setupMergeProject(t *testing.T) string {
	t.Helper()
	dir := setupTestProject(t)
	writeExtra(t, dir, "")
	writeGuide(t, dir, "")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte(gitattributesLine+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Docs edited with their new code, so the starting point is fresh.
	os.WriteFile(filepath.Join(dir, "docs", "API.md"), []byte("# API Docs\n\nhandler and extra\n"), 0644)
	os.WriteFile(filepath.Join(dir, "docs", "GUIDE.md"), []byte("# Guide\n\nguide\n"), 0644)
	commitAll(t, dir, "Add extra and guide code, union-merge the ack file")
	runGit(t, dir, "branch", "-M", "main")
	initTestEnv(t, dir)
	return dir
}

func writeExtra(t *testing.T, dir, body string) {
	t.Helper()
	src := "package main\n\n// @doc docs/API.md\nfunc Extra() { " + body + " }\n"
	if err := os.WriteFile(filepath.Join(dir, "src", "extra.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
}

// ackDoc acks docs at HEAD; with amend it folds the ack into HEAD, otherwise
// it commits the ack file on its own.
func ackDoc(t *testing.T, dir string, amend bool, reason string, docs ...string) {
	t.Helper()
	ackTo, ackAmend, ackRequired, ackReason = "", amend, false, reason
	defer func() { ackAmend, ackReason = false, "" }()
	var out bytes.Buffer
	ackCmd.SetOut(&out)
	if err := ackCmd.RunE(ackCmd, docs); err != nil {
		t.Fatalf("ack %v failed: %v", docs, err)
	}
	if !amend {
		commitAll(t, dir, "Ack "+strings.Join(docs, " "))
	}
}

// staleDocs is the set report would list as stale.
func staleDocs(t *testing.T, dir string) []string {
	t.Helper()
	res, err := scanner.New(cfg, registry).Scan(dir)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var docs []string
	for doc := range computeStaleDocs(git.New(dir), res, io.Discard) {
		docs = append(docs, doc)
	}
	sort.Strings(docs)
	return docs
}

func assertStale(t *testing.T, dir string, want ...string) {
	t.Helper()
	got := staleDocs(t, dir)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("stale docs = %v, want %v\nack file:\n%s", got, want, readFile(t, dir, acksLogFile))
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return string(data)
}

// mergeNoConflict merges branch into the current branch and fails the test if
// git stops for a conflict.
func mergeNoConflict(t *testing.T, dir, branch string) {
	t.Helper()
	runGit(t, dir, "merge", "--no-edit", branch)
	if strings.Contains(readFile(t, dir, acksLogFile), "<<<<<<<") {
		t.Fatalf("ack file holds conflict markers after merge:\n%s", readFile(t, dir, acksLogFile))
	}
}

// dropAckLine removes the record for doc at the floor commit by hand and
// commits, to prove that the record was what kept the doc fresh.
func dropAckLine(t *testing.T, dir, doc, floor string) {
	t.Helper()
	var kept []string
	dropped := false
	for _, line := range strings.Split(readFile(t, dir, acksLogFile), "\n") {
		if strings.Contains(line, `"doc":"`+doc+`"`) && strings.Contains(line, `"commit":"`+floor+`"`) {
			dropped = true
			continue
		}
		kept = append(kept, line)
	}
	if !dropped {
		t.Fatalf("no record for %s at %s in:\n%s", doc, floor, readFile(t, dir, acksLogFile))
	}
	if err := os.WriteFile(filepath.Join(dir, acksLogFile), []byte(strings.Join(kept, "\n")), 0644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "Drop one ack record by hand")
}

func head(t *testing.T, dir string) string {
	return runGit(t, dir, "rev-parse", "--short", "HEAD")
}

// Both branches ack the SAME doc for different linked changes. The legacy file
// conflicts here and a resolver keeps one side; the line file keeps both, and
// each record is load-bearing.
func TestMerge_SameDocAckedOnBothSides(t *testing.T) {
	for _, drop := range []string{"", "a", "b"} {
		t.Run("drop="+drop, func(t *testing.T) {
			dir := setupMergeProject(t)
			// The merge base already holds the file, and both sides insert
			// their API.md line at the same place (before GUIDE.md's): a true
			// conflict hunk that only the union driver resolves.
			writeGuide(t, dir, "onMain()")
			commitAll(t, dir, "Main changes guide")
			ackDoc(t, dir, false, "main: guide", "docs/GUIDE.md")

			runGit(t, dir, "checkout", "-q", "-b", "a")
			writeHandler(t, dir, "fromA()")
			commitAll(t, dir, "A changes handler")
			floorA := head(t, dir)
			ackDoc(t, dir, false, "A: handler rename only", "docs/API.md")

			runGit(t, dir, "checkout", "-q", "-b", "b", "main")
			writeExtra(t, dir, "fromB()")
			commitAll(t, dir, "B changes extra")
			floorB := head(t, dir)
			ackDoc(t, dir, false, "B: extra rename only", "docs/API.md")

			runGit(t, dir, "checkout", "-q", "a")
			mergeNoConflict(t, dir, "b")
			initTestEnv(t, dir)

			acks, err := loadAcks(dir)
			if err != nil {
				t.Fatalf("merged ack file must parse: %v", err)
			}
			if len(acks["docs/API.md"]) != 2 {
				t.Fatalf("both sides' floors must survive the merge, got %+v", acks["docs/API.md"])
			}

			switch drop {
			case "":
				assertStale(t, dir)
			case "a":
				dropAckLine(t, dir, "docs/API.md", floorA)
				assertStale(t, dir, "docs/API.md")
			case "b":
				dropAckLine(t, dir, "docs/API.md", floorB)
				assertStale(t, dir, "docs/API.md")
			}
		})
	}
}

// Different docs, and the ack file does not exist on the merge base: both
// branches create it (an add/add merge), which the union driver also handles.
func TestMerge_DifferentDocsAckedOnEachSide(t *testing.T) {
	dir := setupMergeProject(t)

	runGit(t, dir, "checkout", "-q", "-b", "a")
	writeHandler(t, dir, "fromA()")
	commitAll(t, dir, "A changes handler")
	ackDoc(t, dir, false, "A reviewed", "docs/API.md")

	runGit(t, dir, "checkout", "-q", "-b", "b", "main")
	writeGuide(t, dir, "fromB()")
	commitAll(t, dir, "B changes guide")
	ackDoc(t, dir, false, "B reviewed", "docs/GUIDE.md")

	runGit(t, dir, "checkout", "-q", "a")
	mergeNoConflict(t, dir, "b")
	initTestEnv(t, dir)
	assertStale(t, dir)
}

// A review on one side says nothing about the other side's unreviewed change.
func TestMerge_UnackedChangeOnOtherSideStaysStale(t *testing.T) {
	dir := setupMergeProject(t)

	runGit(t, dir, "checkout", "-q", "-b", "a")
	writeHandler(t, dir, "fromA()")
	commitAll(t, dir, "A changes handler")
	ackDoc(t, dir, false, "A reviewed", "docs/API.md")

	runGit(t, dir, "checkout", "-q", "-b", "b", "main")
	writeExtra(t, dir, "unreviewed()")
	commitAll(t, dir, "B changes extra, no review")

	runGit(t, dir, "checkout", "-q", "a")
	mergeNoConflict(t, dir, "b")
	initTestEnv(t, dir)
	assertStale(t, dir, "docs/API.md")

	// And the stale file is exactly B's, not A's reviewed one.
	res, _ := scanner.New(cfg, registry).Scan(dir)
	got := computeStaleDocs(git.New(dir), res, io.Discard)["docs/API.md"]
	if got == nil || strings.Join(got.ChangedFiles, ",") != "src/extra.go" {
		t.Fatalf("only B's unreviewed file should be flagged, got %+v", got)
	}
}

// ack --amend on each side: every recorded sha is amended away, and each
// record re-anchors to the commit that carries it on its own side.
func TestMerge_AckAmendOnBothSides(t *testing.T) {
	dir := setupMergeProject(t)

	runGit(t, dir, "checkout", "-q", "-b", "a")
	writeHandler(t, dir, "fromA()")
	commitAll(t, dir, "A changes handler")
	ackDoc(t, dir, true, "A reviewed", "docs/API.md")

	runGit(t, dir, "checkout", "-q", "-b", "b", "main")
	writeExtra(t, dir, "fromB()")
	commitAll(t, dir, "B changes extra")
	ackDoc(t, dir, true, "B reviewed", "docs/API.md")

	runGit(t, dir, "checkout", "-q", "a")
	mergeNoConflict(t, dir, "b")
	runGit(t, dir, "reflog", "expire", "--expire=now", "--all")
	runGit(t, dir, "gc", "-q", "--prune=now")
	initTestEnv(t, dir)
	assertStale(t, dir)

	b, err := baselineForDoc(git.New(dir), "docs/API.md", mustLoadAcks(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range b.Floors {
		if !f.Reanchored || !f.Reachable {
			t.Errorf("amended floor %s should re-anchor to a reachable commit, got %+v", f.Recorded, f)
		}
	}
	if len(b.Anchors) != 2 {
		t.Errorf("two incomparable floors should form a virtual baseline, got anchors %v", b.Anchors)
	}

	// A later unreviewed change on top of the merge is still caught.
	writeHandler(t, dir, "later()")
	commitAll(t, dir, "Unreviewed change after the merge")
	assertStale(t, dir, "docs/API.md")
}

func mustLoadAcks(t *testing.T, dir string) ackSet {
	t.Helper()
	acks, err := loadAcks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return acks
}

// A squash landing leaves none of the branch's commits reachable. Each record
// then re-anchors to the squash commit, which introduced it on main.
func TestSquashMerge_AcksHoldThroughReanchoring(t *testing.T) {
	dir := setupMergeProject(t)

	runGit(t, dir, "checkout", "-q", "-b", "lane")
	writeHandler(t, dir, "fromLane()")
	commitAll(t, dir, "Lane changes handler")
	ackDoc(t, dir, true, "lane: handler", "docs/API.md")
	writeExtra(t, dir, "fromLane()")
	commitAll(t, dir, "Lane changes extra")
	ackDoc(t, dir, true, "lane: extra", "docs/API.md")

	// main moves on and acks another doc meanwhile, so the squash has to merge
	// the ack file too.
	runGit(t, dir, "checkout", "-q", "main")
	writeGuide(t, dir, "onMain()")
	commitAll(t, dir, "Main changes guide")
	ackDoc(t, dir, true, "main: guide", "docs/GUIDE.md")

	runGit(t, dir, "merge", "--squash", "lane")
	commitAll(t, dir, "Land lane (squash)")
	runGit(t, dir, "branch", "-D", "lane")
	runGit(t, dir, "reflog", "expire", "--expire=now", "--all")
	runGit(t, dir, "gc", "-q", "--prune=now")
	initTestEnv(t, dir)

	assertStale(t, dir)
	squash := head(t, dir)
	b, err := baselineForDoc(git.New(dir), "docs/API.md", mustLoadAcks(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if b.Effective != squash {
		t.Errorf("lane floors should re-anchor to the squash commit %s, got effective %s (%+v)", squash, b.Effective, b.Floors)
	}

	writeExtra(t, dir, "afterLanding()")
	commitAll(t, dir, "Unreviewed change after landing")
	assertStale(t, dir, "docs/API.md")
}

// The doc edited on one side and acked on the other: the doc's own commit and
// the floor sit on different sides of the merge, and each covers its side. The
// legacy format keeps its old answer (the doc's commit alone, so stale) byte
// for byte, because older binaries read the same repo.
func TestMerge_DocEditOnOneSideAckOnTheOther(t *testing.T) {
	ackFormats(t, func(t *testing.T, legacy bool) {
		dir := setupMergeProject(t)
		if legacy {
			seedAckFormat(t, dir, true)
			commitAll(t, dir, "Seed legacy ack file")
		}
		docEditOnOneSideAckOnTheOther(t, dir)
		if legacy {
			assertStale(t, dir, "docs/API.md")
		} else {
			assertStale(t, dir)
		}
	})
}

func docEditOnOneSideAckOnTheOther(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "checkout", "-q", "-b", "a")
	writeHandler(t, dir, "fromA()")
	if err := os.WriteFile(filepath.Join(dir, "docs", "API.md"), []byte("# API Docs\n\nedited with handler\n"), 0644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "A changes handler and its doc")

	runGit(t, dir, "checkout", "-q", "-b", "b", "main")
	writeExtra(t, dir, "fromB()")
	commitAll(t, dir, "B changes extra")
	ackDoc(t, dir, false, "B reviewed", "docs/API.md")

	runGit(t, dir, "checkout", "-q", "a")
	mergeNoConflict(t, dir, "b")
	initTestEnv(t, dir)
}

// Re-acking a doc drops the floors the new one contains, so the file does not
// grow by a line per ack. A floor on another line of history is kept.
func TestAck_LinesFormatPrunesSupersededFloors(t *testing.T) {
	dir := setupMergeProject(t)

	writeHandler(t, dir, "one()")
	commitAll(t, dir, "Change handler")
	ackDoc(t, dir, true, "first", "docs/API.md")
	writeHandler(t, dir, "two()")
	commitAll(t, dir, "Change handler again")
	ackDoc(t, dir, true, "second", "docs/API.md")

	if got := onlyFloor(t, dir, "docs/API.md"); got.Reason != "second" {
		t.Fatalf("the newer ack should replace the floor it contains, got %+v", got)
	}
	if lines := strings.Count(readFile(t, dir, acksLogFile), "\n"); lines != 1 {
		t.Fatalf("want one line, got %d:\n%s", lines, readFile(t, dir, acksLogFile))
	}
	assertStale(t, dir)
}

// Duplicate lines (a union merge makes them), a floor another floor contains,
// and a commit that never existed all read without error. The unresolvable
// floor hides nothing.
func TestAckLines_MessyFileReads(t *testing.T) {
	dir := setupMergeProject(t)
	writeHandler(t, dir, "one()")
	commitAll(t, dir, "Change handler")
	older := head(t, dir)
	writeHandler(t, dir, "two()")
	commitAll(t, dir, "Change handler again")
	newer := head(t, dir)

	content := strings.Join([]string{
		`{"doc":"docs/API.md","commit":"` + newer + `","reason":"r"}`,
		`{"doc":"docs/API.md","commit":"` + newer + `","reason":"r"}`,
		``,
		`{"doc":"docs/API.md","commit":"` + older + `"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, acksLogFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "Messy ack file")
	// Uncommitted, so no commit carries it and it cannot re-anchor. (A
	// committed record naming a missing sha re-anchors to the commit that added
	// it, exactly as an amended-away floor does: the two look the same.)
	content += `{"doc":"docs/API.md","commit":"deadbee","reason":"never existed"}` + "\n" +
		`{"doc":"docs/GUIDE.md","commit":"deadbee"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, acksLogFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	acks := mustLoadAcks(t, dir)
	if len(acks["docs/API.md"]) != 3 {
		t.Fatalf("duplicates collapse, distinct floors stay: got %+v", acks["docs/API.md"])
	}
	assertStale(t, dir)

	b, err := baselineForDoc(git.New(dir), "docs/API.md", acks)
	if err != nil {
		t.Fatal(err)
	}
	if b.Effective != newer || len(b.Anchors) != 0 {
		t.Errorf("redundant and unresolvable floors must reduce to %s, got %s (anchors %v)", newer, b.Effective, b.Anchors)
	}

	var out bytes.Buffer
	explainCmd.SetOut(&out)
	if err := explainCmd.RunE(explainCmd, []string{"docs/API.md"}); err != nil {
		t.Fatalf("explain: %v", err)
	}
	for _, want := range []string{"ack floors:      3 recorded", "UNRESOLVED deadbee", "nothing new", "Verdict: up to date"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("explain should contain %q:\n%s", want, out.String())
		}
	}

	// A line that is not a record is an error, never skipped.
	if _, err := parseAckLines([]byte("<<<<<<< HEAD\n")); err == nil {
		t.Error("conflict markers must not parse")
	}
}

// explain names every floor and what each one covers.
func TestExplain_ShowsEachFloorAndWhatItCovers(t *testing.T) {
	dir := setupMergeProject(t)
	runGit(t, dir, "checkout", "-q", "-b", "a")
	writeHandler(t, dir, "fromA()")
	commitAll(t, dir, "A changes handler")
	ackDoc(t, dir, false, "A reviewed", "docs/API.md")
	runGit(t, dir, "checkout", "-q", "-b", "b", "main")
	writeExtra(t, dir, "fromB()")
	commitAll(t, dir, "B changes extra")
	ackDoc(t, dir, false, "B reviewed", "docs/API.md")
	runGit(t, dir, "checkout", "-q", "a")
	mergeNoConflict(t, dir, "b")
	initTestEnv(t, dir)

	var out bytes.Buffer
	explainCmd.SetOut(&out)
	if err := explainCmd.RunE(explainCmd, []string{"docs/API.md"}); err != nil {
		t.Fatalf("explain: %v", err)
	}
	s := out.String()
	for _, want := range []string{
		"ack floors:      2 recorded",
		"covers:      1 commit(s) to src/handler.go",
		"covers:      1 commit(s) to src/extra.go",
		"reason:      A reviewed",
		"reason:      B reviewed",
		"virtual merge of",
		"Verdict: up to date",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("explain should contain %q:\n%s", want, s)
		}
	}
}

// Migration moves records without changing a verdict, including for a floor an
// amend rewrote BEFORE the migration: it must re-anchor to the commit that
// introduced it, not to the migration commit, or the unreviewed change made
// after it would disappear.
func TestAcksMigrate_RoundTripKeepsVerdicts(t *testing.T) {
	dir := setupTestProject(t)
	seedAckFormat(t, dir, true)
	writeExtra(t, dir, "")
	writeGuide(t, dir, "")
	commitAll(t, dir, "Add code")
	initTestEnv(t, dir)

	writeHandler(t, dir, "reviewed()")
	commitAll(t, dir, "Change handler")
	ackAmendDoc(t, "docs/API.md", "reviewed")
	writeHandler(t, dir, "unreviewed()")
	commitAll(t, dir, "Change handler again, no review")
	writeGuide(t, dir, "reviewed()")
	commitAll(t, dir, "Change guide")
	ackAmendDoc(t, "docs/GUIDE.md", "")
	runGit(t, dir, "reflog", "expire", "--expire=now", "--all")
	runGit(t, dir, "gc", "-q", "--prune=now")

	before := dropAges(staleReport(t))
	beforeAPI := explainOut(t, "docs/API.md")
	beforeGuide := explainOut(t, "docs/GUIDE.md")
	assertStale(t, dir, "docs/API.md")

	var out bytes.Buffer
	acksMigrateCmd.SetOut(&out)
	if err := acksMigrateCmd.RunE(acksMigrateCmd, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !strings.Contains(out.String(), gitattributesLine) {
		t.Errorf("migrate must print the .gitattributes line:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, legacyAcksFile)); !os.IsNotExist(err) {
		t.Errorf("migrate must delete %s", legacyAcksFile)
	}
	runGit(t, dir, "add", acksLogFile, legacyAcksFile)
	runGit(t, dir, "commit", "-q", "-m", "Migrate acks")

	assertStale(t, dir, "docs/API.md")
	if after := dropAges(staleReport(t)); after != before {
		t.Errorf("report changed across migration:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if after := explainOut(t, "docs/API.md"); after != beforeAPI {
		t.Errorf("explain API.md changed across migration:\n--- before\n%s\n--- after\n%s", beforeAPI, after)
	}
	if after := explainOut(t, "docs/GUIDE.md"); after != beforeGuide {
		t.Errorf("explain GUIDE.md changed across migration:\n--- before\n%s\n--- after\n%s", beforeGuide, after)
	}

	// From now on ack writes the line file.
	writeHandler(t, dir, "reviewedNow()")
	commitAll(t, dir, "Change handler, reviewed")
	ackAmendDoc(t, "docs/API.md", "after migration")
	if format, _ := detectAckFormat(dir); format != ackFormatLines {
		t.Errorf("ack after migration must write %s", acksLogFile)
	}
	assertStale(t, dir)
}

func explainOut(t *testing.T, doc string) string {
	t.Helper()
	var out bytes.Buffer
	explainCmd.SetOut(&out)
	if err := explainCmd.RunE(explainCmd, []string{doc}); err != nil {
		t.Fatalf("explain %s: %v", doc, err)
	}
	return dropAges(out.String())
}

// dropAges blanks git's "(3 seconds ago)", which moves between two runs.
var agePattern = regexp.MustCompile(`\(\d+ \w+ ago\)`)

func dropAges(s string) string { return agePattern.ReplaceAllString(s, "(ago)") }

// The legacy writer stays byte-for-byte what it was: one object, four-space
// indent, bare sha without a reason.
func TestAck_LegacyRepoKeepsLegacyFormat(t *testing.T) {
	dir := setupTestProject(t)
	seedAckFormat(t, dir, true)
	commitAll(t, dir, "Seed legacy ack file")
	initTestEnv(t, dir)
	writeHandler(t, dir, "x()")
	commitAll(t, dir, "Change handler")
	sha := head(t, dir)

	ackTo, ackAmend, ackRequired, ackReason = "", false, false, ""
	var out bytes.Buffer
	ackCmd.SetOut(&out)
	if err := ackCmd.RunE(ackCmd, []string{"docs/API.md"}); err != nil {
		t.Fatal(err)
	}
	want := "{\n    \"docs/API.md\": \"" + sha + "\"\n}\n"
	if got := readFile(t, dir, legacyAcksFile); got != want {
		t.Errorf("legacy file = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, acksLogFile)); !os.IsNotExist(err) {
		t.Error("ack must never create the line file in a legacy repo")
	}
	if strings.Contains(out.String(), ".gitattributes") {
		t.Errorf("a legacy ack must not talk about migration:\n%s", out.String())
	}
}

// Both files present is an error for every command that reads acks, and
// `acks migrate` folds the old file into the new one.
func TestAcks_BothFilesIsAnErrorUntilMigrated(t *testing.T) {
	dir := setupMergeProject(t)
	writeHandler(t, dir, "x()")
	commitAll(t, dir, "Change handler")
	sha := head(t, dir)
	writeGuide(t, dir, "y()")
	commitAll(t, dir, "Change guide")
	sha2 := head(t, dir)
	os.WriteFile(filepath.Join(dir, legacyAcksFile), []byte(`{"docs/API.md": "`+sha+`"}`+"\n"), 0644)
	os.WriteFile(filepath.Join(dir, acksLogFile), []byte(`{"doc":"docs/GUIDE.md","commit":"`+sha2+`"}`+"\n"), 0644)

	for _, args := range [][]string{{"report"}, {"check"}, {"explain", "docs/API.md"}, {"ack", "docs/API.md"}} {
		_, _, err := runDocdiff(t, dir, args...)
		if err == nil || !strings.Contains(err.Error(), "acks migrate") {
			t.Errorf("%v with both ack files should fail naming the fix, got %v", args, err)
		}
	}
	if _, _, err := runDocdiff(t, dir, "acks", "migrate"); err != nil {
		t.Fatalf("migrate should fold both files: %v", err)
	}
	initTestEnv(t, dir)
	acks := mustLoadAcks(t, dir)
	if len(acks["docs/API.md"]) != 1 || len(acks["docs/GUIDE.md"]) != 1 {
		t.Fatalf("both files' records must survive, got %+v", acks)
	}
	assertStale(t, dir)
}

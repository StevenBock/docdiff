package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/StevenBock/docdiff/internal/docparse"
	"github.com/StevenBock/docdiff/internal/language"
	"github.com/StevenBock/docdiff/internal/scanner"
)

func TestLintFindings(t *testing.T) {
	res := scanner.NewResult()

	// NOT scope-to-eof: a lone scoped annotation owns the whole file either
	// way, so there is no question about where its region stops.
	res.AddAnnotation("src/eof.go", []language.DocAnnotation{
		{Path: "docs/A.md", Scope: "top", Line: 2},
	}, "go")

	// scope-to-eof: a second scoped region with nothing closing it.
	res.AddAnnotation("src/trailing.go", []language.DocAnnotation{
		{Path: "docs/A.md", Scope: "top", Line: 2},
		{Path: "docs/A.md", Scope: "rest", Line: 9},
	}, "go")

	// NOT scope-to-eof: region closed by a terminator.
	res.AddAnnotation("src/closed.go", []language.DocAnnotation{
		{Path: "docs/A.md", Scope: "top", Line: 2},
		{Path: language.Terminator, Line: 8},
	}, "go")

	// mixed-ownership: docs/B.md linked whole-file AND scoped. Terminated, so
	// this fixture tests mixed-ownership alone and not also scope-to-eof.
	res.AddAnnotation("src/mixed.go", []language.DocAnnotation{
		{Path: "docs/B.md", Line: 2},
		{Path: "docs/B.md", Scope: "part", Line: 6},
		{Path: language.Terminator, Line: 12},
	}, "go")

	// fan-out: three distinct whole-file links.
	res.AddAnnotation("src/fan.go", []language.DocAnnotation{
		{Path: "docs/A.md", Line: 2},
		{Path: "docs/B.md", Line: 3},
		{Path: "docs/C.md", Line: 4},
	}, "go")

	// Back-link tiers: docs/A.md was read and names closed.go outright. It says
	// nothing at all about eof.go (unlinked) and only names fan.go's directory
	// (dir-only, advisory).
	res.DocRefs["docs/A.md"] = map[string]bool{"src/closed.go": true}
	res.DocWeakRefs["docs/A.md"] = docparse.Weak{
		Basenames: map[string]bool{"fan.go": true},
		Dirs:      map[string]bool{},
	}

	findings := lintFindings(res, "@doc", 3, nil)

	byRule := make(map[string][]lintFinding)
	for _, f := range findings {
		byRule[f.Rule] = append(byRule[f.Rule], f)
	}

	if got := byRule["scope-to-eof-unbounded"]; len(got) != 1 || got[0].File != "src/trailing.go" {
		t.Errorf("scope-to-eof = %+v, want exactly src/trailing.go (a lone scoped annotation is fine)", got)
	}
	if got := byRule["mixed-ownership"]; len(got) != 1 || got[0].File != "src/mixed.go" || got[0].Doc != "docs/B.md" {
		t.Errorf("mixed-ownership = %+v, want src/mixed.go for docs/B.md", got)
	}
	if got := byRule["fan-out"]; len(got) != 1 || got[0].File != "src/fan.go" {
		t.Errorf("fan-out = %+v, want exactly src/fan.go", got)
	}
	// Only the file the doc says nothing about gates. closed.go is named
	// outright; mixed.go links docs/B.md, which was never read as content.
	unlinked := map[string]bool{}
	for _, f := range byRule["unlinked"] {
		unlinked[f.File] = true
		if f.Advisory {
			t.Errorf("unlinked must gate, not be advisory: %+v", f)
		}
	}
	if !unlinked["src/eof.go"] || !unlinked["src/trailing.go"] || unlinked["src/closed.go"] || unlinked["src/fan.go"] {
		t.Errorf("unlinked = %v, want eof.go and trailing.go only", unlinked)
	}
	if got := byRule["basename-only"]; len(got) != 1 || got[0].File != "src/fan.go" || !got[0].Advisory {
		t.Errorf("basename-only = %+v, want advisory src/fan.go", got)
	}

	// Higher threshold silences fan-out.
	for _, f := range lintFindings(res, "@doc", 4, nil) {
		if f.Rule == "fan-out" {
			t.Errorf("threshold 4 should silence a 3-doc fan-out: %+v", f)
		}
	}
}

func TestLintFindings_ScopeDrift(t *testing.T) {
	res := scanner.NewResult()

	// Code scopes for docs/A.md: #kept and #renamed.
	res.AddAnnotation("src/a.go", []language.DocAnnotation{
		{Path: "docs/A.md", Scope: "kept", Line: 2},
		{Path: "docs/A.md", Scope: "renamed", Line: 8},
	}, "go")
	// Doc marks #kept (match) and #gone (no code scope); #renamed is unmarked.
	res.DocScopeMarkers["docs/A.md"] = []string{"kept", "gone"}

	// A doc with code scopes but NO markers: never checked (opt-in).
	res.AddAnnotation("src/b.go", []language.DocAnnotation{
		{Path: "docs/B.md", Scope: "whatever", Line: 2},
	}, "go")
	res.DocScopeMarkers["docs/B.md"] = []string{}

	var drift []lintFinding
	for _, f := range lintFindings(res, "@doc", 3, nil) {
		if f.Rule == "scope-drift" {
			drift = append(drift, f)
		}
	}
	if len(drift) != 2 {
		t.Fatalf("scope-drift = %+v, want exactly 2 findings (marker #gone, code #renamed)", drift)
	}
	msgs := drift[0].Message + "\n" + drift[1].Message
	if !strings.Contains(msgs, "#gone") || !strings.Contains(msgs, "#renamed") {
		t.Errorf("expected findings for #gone and #renamed, got:\n%s", msgs)
	}
	for _, f := range drift {
		if f.Advisory {
			t.Errorf("scope-drift should be a problem, not advisory: %+v", f)
		}
		if strings.Contains(f.Message, "#kept") {
			t.Errorf("matched scope #kept must not be flagged: %+v", f)
		}
	}
}

func TestScopeDrift_Integration(t *testing.T) {
	dir := setupTestProject(t)

	os.WriteFile(filepath.Join(dir, "docs", "API.md"), []byte(`# API Docs

<!-- @scope alpha -->
Alpha section.

<!-- @scope ghost -->
Ghost section.
`), 0644)
	os.WriteFile(filepath.Join(dir, "src", "handler.go"), []byte(`package main

// @doc docs/API.md #alpha
func Handler() {}

// @doc -
func Helper() {}
`), 0644)
	commitAll(t, dir, "Add scoped doc and code")

	initTestEnv(t, dir)
	lintJSON = false

	var stdout bytes.Buffer
	lintCmd.SetOut(&stdout)
	err := lintCmd.RunE(lintCmd, nil)
	if err == nil {
		t.Fatalf("ghost marker should be a lint problem, got:\n%s", stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "[scope-drift]") || !strings.Contains(out, "#ghost") {
		t.Errorf("expected scope-drift for #ghost, got:\n%s", out)
	}
	if strings.Contains(out, "#alpha") {
		t.Errorf("matched scope #alpha must not drift, got:\n%s", out)
	}
}

func TestLint_Integration(t *testing.T) {
	dir := setupTestProject(t)

	// A linked doc OUTSIDE the docs directory that mentions its file: must be
	// read as content, so the link is not reported vestigial.
	os.WriteFile(filepath.Join(dir, "NOTES.md"), []byte("# Notes\n\nSee src/noted.go for details.\n"), 0644)
	os.WriteFile(filepath.Join(dir, "src", "noted.go"), []byte(`package main

// @doc NOTES.md
func Noted() {}
`), 0644)

	// A problem for the exit code: a second scoped region with nothing closing
	// it, so it silently owns everything below.
	os.WriteFile(filepath.Join(dir, "src", "eof.go"), []byte(`package main

// @doc docs/API.md #first
func First() {}

// @doc docs/API.md #eof
func Eof() {}
`), 0644)
	commitAll(t, dir, "Add lint fixtures")

	initTestEnv(t, dir)
	lintJSON = false

	var stdout bytes.Buffer
	lintCmd.SetOut(&stdout)
	err := lintCmd.RunE(lintCmd, nil)
	if err == nil {
		t.Fatalf("lint should exit non-zero on problems, got:\n%s", stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "[scope-to-eof-unbounded]") || !strings.Contains(out, "src/eof.go:6") {
		t.Errorf("expected scope-to-eof problem for src/eof.go, got:\n%s", out)
	}
	if !strings.Contains(out, "'@doc -'") {
		t.Errorf("scope-to-eof fix hint should name the terminator, got:\n%s", out)
	}
	if strings.Contains(out, "NOTES.md never mentions src/noted.go") {
		t.Errorf("doc outside docs dir was not read as content:\n%s", out)
	}
	// docs/API.md exists but names neither its linked files, their directory,
	// nor their filenames — nothing routes a task from the doc to the code.
	if !strings.Contains(out, "[unlinked]") {
		t.Errorf("expected unlinked findings for docs/API.md, got:\n%s", out)
	}
}

// --summary exists for the place lint runs on every change. There the advisory
// tiers are hundreds of lines nobody acts on per run, and they bury the
// problems. It must shorten advisories only: a problem collapsed into a count
// is a gate that fails without saying where.
func TestLint_SummaryCollapsesAdvisoriesButListsProblems(t *testing.T) {
	findings := []lintFinding{
		{Rule: "unlinked", Message: "docs/A.md never mentions src/a.go"},
		{Rule: "dir-only", Advisory: true, Message: "docs/A.md names src/ but not src/b.go"},
		{Rule: "dir-only", Advisory: true, Message: "docs/A.md names src/ but not src/c.go"},
		{Rule: "basename-only", Advisory: true, Message: "docs/A.md names d.go but not its path"},
	}

	var full, short bytes.Buffer
	writeLintHuman(&full, findings, 1, false)
	writeLintHuman(&short, findings, 1, true)

	if !strings.Contains(full.String(), "src/b.go") {
		t.Fatalf("without --summary every advisory is listed, got:\n%s", full.String())
	}
	out := short.String()
	if !strings.Contains(out, "[unlinked] docs/A.md never mentions src/a.go") {
		t.Errorf("--summary must still list each problem in full, got:\n%s", out)
	}
	if strings.Contains(out, "src/b.go") || strings.Contains(out, "d.go") {
		t.Errorf("--summary must not list individual advisories, got:\n%s", out)
	}
	if !strings.Contains(out, "Advisory (3): 1 basename-only, 2 dir-only") {
		t.Errorf("--summary should count advisories per rule, sorted by rule, got:\n%s", out)
	}
}

// The check is a ratio, not a size, and the fixture is built to show why: the
// biggest doc here is the one in proportion, and a much smaller one is not.
func TestDocHeavyFindings(t *testing.T) {
	const kb = 1024
	res := &scanner.Result{FilesByDoc: map[string][]string{
		"docs/BIG-BUT-THIN.md": {"src/a.go", "src/b.go"},
		"docs/HEAVY.md":        {"src/c.go"},
		"docs/AT-LIMIT.md":     {"src/d.go"},
		"docs/TINY.md":         {"src/e.go"},
		"docs/NO-SOURCE.md":    {"src/f.swift"},
		"docs/MISSING.md":      {"src/g.go"},
	}}
	docSizes := map[string]int64{
		"docs/BIG-BUT-THIN.md": 150 * kb,
		"docs/HEAVY.md":        60 * kb,
		"docs/AT-LIMIT.md":     50 * kb,
		"docs/TINY.md":         8 * kb,
		"docs/NO-SOURCE.md":    90 * kb,
	}
	srcSizes := map[string]int64{
		"src/a.go": 2000 * kb, "src/b.go": 2000 * kb, // 150 / 4000 = 3.75%
		"src/c.go": 300 * kb, // 60 / 300 = 20%
		"src/d.go": 500 * kb, // 50 / 500 = 10%, exactly the limit
		"src/e.go": 10 * kb,  // 8 / 10 = 80%, but under the size floor
	}
	docSize := func(doc string) (int64, bool) {
		size, ok := docSizes[doc]
		return size, ok
	}
	sourceBytes := func(_, file string) int64 { return srcSizes[file] }

	findings := docHeavyFindings(res, 10, 32, docSize, sourceBytes)
	if len(findings) != 1 {
		t.Fatalf("want exactly one finding, got %+v", findings)
	}
	f := findings[0]
	if f.Rule != "doc-heavy" || f.Doc != "docs/HEAVY.md" || !f.Advisory {
		t.Errorf("finding = %+v, want an advisory doc-heavy for docs/HEAVY.md", f)
	}
	for _, want := range []string{"60 KB", "300 KB of linked source", "20.0%", "10% ratio"} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("message should contain %q, got: %s", want, f.Message)
		}
	}
}

// A scoped link owns a few lines of a central file. Counting the whole file
// for every doc that scopes into it would make each of them look thin.
func TestLinkedSourceBytes_ScopedLinksCountOnlyTheirRegion(t *testing.T) {
	dir := setupTestProject(t)
	regionA := "// @doc docs/API.md #a\nfunc A() {}\n\n"
	regionB := "// @doc docs/GUIDE.md #b\nfunc B() { /* a much longer body than A has */ }\n"
	central := "package main\n\n" + regionA + regionB + "// @doc -\nfunc Unowned() {}\n"
	os.WriteFile(filepath.Join(dir, "src", "central.go"), []byte(central), 0644)
	commitAll(t, dir, "Add a central file with two scoped regions")

	initTestEnv(t, dir)
	res, err := scanner.New(cfg, registry).Scan(dir)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	bytesOf := linkedSourceBytes(res)

	if got, want := bytesOf("docs/API.md", "src/central.go"), int64(len(regionA)); got != want {
		t.Errorf("API.md owns %d bytes of central.go, want %d (region #a only)", got, want)
	}
	if got, want := bytesOf("docs/GUIDE.md", "src/central.go"), int64(len(regionB)); got != want {
		t.Errorf("GUIDE.md owns %d bytes of central.go, want %d (region #b only)", got, want)
	}
	handler, err := os.ReadFile(filepath.Join(dir, "src", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := bytesOf("docs/API.md", "src/handler.go"); got != int64(len(handler)) {
		t.Errorf("a whole-file link counts the whole file: got %d, want %d", got, len(handler))
	}
	if got := bytesOf("docs/API.md", "src/gone.go"); got != 0 {
		t.Errorf("an unreadable file counts as zero, got %d", got)
	}
}

// The ratio is off unless a repo sets it, and when set it must never change
// the exit code: it is a prompt to look, not a defect.
func TestLint_DocSourceRatioIsOptInAndAdvisory(t *testing.T) {
	dir := setupTestProject(t)
	os.WriteFile(filepath.Join(dir, "docs", "API.md"),
		[]byte("# API\n\nSee src/handler.go.\n\n"+strings.Repeat("padding line\n", 400)), 0644)
	commitAll(t, dir, "Grow the doc")

	initTestEnv(t, dir)
	lintJSON, lintSummary = false, false

	var stdout bytes.Buffer
	lintCmd.SetOut(&stdout)
	if err := lintCmd.RunE(lintCmd, nil); err != nil {
		t.Fatalf("precondition: fixture should lint clean, got %v:\n%s", err, stdout.String())
	}
	if strings.Contains(stdout.String(), "doc-heavy") {
		t.Fatalf("no ratio configured, so no finding, got:\n%s", stdout.String())
	}

	// ~5 KB of doc over a few dozen bytes of source, but under the default floor.
	cfg.Lint.DocSourceRatioPct = 10
	stdout.Reset()
	lintCmd.RunE(lintCmd, nil)
	if strings.Contains(stdout.String(), "doc-heavy") {
		t.Fatalf("a doc under the size floor is exempt, got:\n%s", stdout.String())
	}

	cfg.Lint.DocSourceRatioMinKB = 2
	stdout.Reset()
	if err := lintCmd.RunE(lintCmd, nil); err != nil {
		t.Errorf("a heavy doc is advisory and must not fail lint, got %v", err)
	}
	if !strings.Contains(stdout.String(), "[doc-heavy] docs/API.md") {
		t.Errorf("expected a doc-heavy advisory for docs/API.md, got:\n%s", stdout.String())
	}
}

// The ack file shipped as {doc: sha}. A repo full of bare acks must keep
// parsing after upgrading, and adopting this version must not rewrite them.
func TestAckEntry_BothFormsRoundTrip(t *testing.T) {
	raw := []byte(`{"docs/A.md":"abc123","docs/B.md":{"commit":"def456","reason":"rename-only"}}`)

	set, err := parseLegacyAcks(raw)
	if err != nil {
		t.Fatalf("mixed bare and object forms must parse: %v", err)
	}
	entries := map[string]ackEntry{}
	for doc, e := range set {
		entries[doc] = e[0]
	}
	if got := entries["docs/A.md"]; got.Commit != "abc123" || got.Reason != "" {
		t.Errorf("bare sha = %+v, want commit abc123 and no reason", got)
	}
	if got := entries["docs/B.md"]; got.Commit != "def456" || got.Reason != "rename-only" {
		t.Errorf("object form = %+v, want def456 / rename-only", got)
	}

	out, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"docs/A.md":"abc123"`) {
		t.Errorf("a reasonless ack must stay a bare sha, got %s", out)
	}
	if !strings.Contains(string(out), `"reason":"rename-only"`) {
		t.Errorf("a reason must survive the round trip, got %s", out)
	}
}

func TestAckEntry_GarbageStillErrors(t *testing.T) {
	if _, err := parseLegacyAcks([]byte(`{"docs/A.md":42}`)); err == nil {
		t.Error("a non-string, non-object entry should be a parse error, not silently dropped")
	}
}

// The split exists because these two shapes are structurally identical but mean
// different things, and only reading the code tells them apart. A scope whose
// region above owns real code gates; one that covers its whole file stays
// visible as an advisory rather than being silenced — three of Hangar's 47 such
// files turned out to be scopes that were never bounded, i.e. real defects.
func TestLintFindings_ScopeCoversFileIsAdvisory(t *testing.T) {
	res := scanner.NewResult()
	res.AddAnnotation("src/covers.go", []language.DocAnnotation{
		{Path: "docs/A.md", Line: 1},
		{Path: "docs/B.md", Scope: "all", Line: 2},
	}, "go")
	res.AddAnnotation("src/bounded.go", []language.DocAnnotation{
		{Path: "docs/A.md", Scope: "head", Line: 2},
		{Path: "docs/B.md", Scope: "tail", Line: 40},
	}, "go")

	// docs/A.md owns real code only in bounded.go.
	boundary := func(file string, line int) bool { return file == "src/bounded.go" }

	byRule := map[string][]lintFinding{}
	for _, f := range lintFindings(res, "@doc", 99, boundary) {
		byRule[f.Rule] = append(byRule[f.Rule], f)
	}

	if got := byRule["scope-covers-file"]; len(got) != 1 || got[0].File != "src/covers.go" {
		t.Fatalf("scope-covers-file = %+v, want exactly src/covers.go", got)
	}
	if !byRule["scope-covers-file"][0].Advisory {
		t.Error("scope-covers-file must be advisory — silencing it hides scopes that were never bounded")
	}
	if got := byRule["scope-to-eof-unbounded"]; len(got) != 1 || got[0].File != "src/bounded.go" {
		t.Fatalf("scope-to-eof-unbounded = %+v, want exactly src/bounded.go", got)
	}
	if byRule["scope-to-eof-unbounded"][0].Advisory {
		t.Error("scope-to-eof-unbounded must gate")
	}
}

// A nil predicate means "cannot tell" and must gate, not demote: a finding that
// should have been advisory is noise, one that should have gated and didn't is
// a defect nobody sees.
func TestLintFindings_UnknownBoundaryGates(t *testing.T) {
	res := scanner.NewResult()
	res.AddAnnotation("src/x.go", []language.DocAnnotation{
		{Path: "docs/A.md", Line: 1},
		{Path: "docs/B.md", Scope: "all", Line: 2},
	}, "go")

	for _, f := range lintFindings(res, "@doc", 99, nil) {
		if f.Rule == "scope-covers-file" {
			t.Errorf("unknown boundary must not demote to advisory: %+v", f)
		}
	}
}

func TestDeadRefFindings_AdvisoryAndSkipsIgnored(t *testing.T) {
	cands := map[string][]docparse.FileReference{
		"docs/A.md": {
			{Path: "src/live.go", Line: 3},
			{Path: "src/gone.go", Line: 4},
			{Path: "dist/bundle.js", Line: 5},
		},
	}
	alive := func(_, ref string) bool { return ref == "src/live.go" }
	ignored := func(paths []string) map[string]bool {
		out := map[string]bool{}
		for _, p := range paths {
			if strings.HasPrefix(p, "dist/") {
				out[p] = true
			}
		}
		return out
	}
	got := deadRefFindings(cands, alive, ignored, false, nil)
	if len(got) != 1 {
		t.Fatalf("deadRefFindings = %+v, want only src/gone.go", got)
	}
	f := got[0]
	if f.Rule != "dead-ref" || !f.Advisory || f.File != "src/gone.go" || f.Doc != "docs/A.md" || f.Line != 4 {
		t.Errorf("finding = %+v, want advisory dead-ref for src/gone.go at docs/A.md:4", f)
	}
}

// With the gate on, a living doc's dead reference is a problem; a dated
// record's is reported under its own advisory rule instead of being dropped.
func TestDeadRefFindings_GateAndDatedRecords(t *testing.T) {
	cands := map[string][]docparse.FileReference{
		"docs/LIVE.md":           {{Path: "src/gone.go", Line: 2}},
		"docs/audits/2026-07.md": {{Path: "src/old.go", Line: 9}},
	}
	alive := func(_, _ string) bool { return false }
	isRecord := func(doc string) bool { return strings.HasPrefix(doc, "docs/audits/") }
	byDoc := map[string]lintFinding{}
	for _, f := range deadRefFindings(cands, alive, nil, true, isRecord) {
		byDoc[f.Doc] = f
	}
	if f := byDoc["docs/LIVE.md"]; f.Rule != "dead-ref" || f.Advisory {
		t.Errorf("living doc = %+v, want gating dead-ref", f)
	}
	if f := byDoc["docs/audits/2026-07.md"]; f.Rule != "dead-ref-record" || !f.Advisory {
		t.Errorf("dated record = %+v, want advisory dead-ref-record", f)
	}
}

// The rule exists for files the scan does not read: an excluded test file a
// doc names must still count as alive while it exists, and as dead once gone.
// Short names (a path tail), the doc's declared prefix, and paths relative to
// the doc must all resolve, and gitignored output must never be reported.
func TestLint_DeadRefIntegration(t *testing.T) {
	dir := setupTestProject(t)
	os.WriteFile(filepath.Join(dir, ".docdiff.yaml"), []byte("exclude:\n  - \"*_test.go\"\n"), 0644)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("dist/\n"), 0644)
	os.MkdirAll(filepath.Join(dir, "src", "deep"), 0755)
	os.WriteFile(filepath.Join(dir, "src", "deep", "kept_test.go"), []byte("package deep\n"), 0644)
	os.WriteFile(filepath.Join(dir, "src", "deep", "gone_test.go"), []byte("package deep\n"), 0644)
	os.WriteFile(filepath.Join(dir, "docs", "sub.md"), []byte("# Sub\n"), 0644)
	os.WriteFile(filepath.Join(dir, "docs", "GUIDE.md"), []byte(`# Guide

Tests live in src/deep/kept_test.go and src/deep/gone_test.go here
Short name deep/kept_test.go, relative ./sub.md, build output dist/app.js here
Renamed: src/old/name.go
`), 0644)
	commitAll(t, dir, "Add dead-ref fixtures")
	os.Remove(filepath.Join(dir, "src", "deep", "gone_test.go"))

	initTestEnv(t, dir)
	lintJSON = true
	t.Cleanup(func() { lintJSON = false })

	var stdout bytes.Buffer
	lintCmd.SetOut(&stdout)
	_ = lintCmd.RunE(lintCmd, nil) // setupTestProject docs gate on unlinked; only the JSON matters

	var out struct {
		Findings []lintFinding `json:"findings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("lint --json: %v\n%s", err, stdout.String())
	}
	dead := map[string]lintFinding{}
	for _, f := range out.Findings {
		if f.Rule == "dead-ref" {
			dead[f.File] = f
		}
	}
	if len(dead) != 2 || dead["src/deep/gone_test.go"].Doc != "docs/GUIDE.md" || !dead["src/old/name.go"].Advisory {
		t.Errorf("dead-ref = %+v, want exactly src/deep/gone_test.go and src/old/name.go, advisory", dead)
	}
}

// The config switch reaches the command: `lint.dead_refs.gate` turns a living
// doc's dead reference into a problem, and a `dated_records` glob keeps a
// record's reference advisory under its own rule.
func TestLint_DeadRefGateFromConfig(t *testing.T) {
	dir := setupTestProject(t)
	os.WriteFile(filepath.Join(dir, ".docdiff.yaml"), []byte(`lint:
  dead_refs:
    gate: true
    dated_records:
      - "docs/records/**"
`), 0644)
	os.MkdirAll(filepath.Join(dir, "docs", "records"), 0755)
	os.WriteFile(filepath.Join(dir, "docs", "LIVE.md"), []byte("# Live\n\nSee src/old/live.go here\n"), 0644)
	os.WriteFile(filepath.Join(dir, "docs", "records", "audit.md"), []byte("# Audit\n\nWe read src/old/audited.go here\n"), 0644)
	commitAll(t, dir, "Add gate fixtures")

	initTestEnv(t, dir)
	lintJSON = true
	t.Cleanup(func() { lintJSON = false })

	var stdout bytes.Buffer
	lintCmd.SetOut(&stdout)
	_ = lintCmd.RunE(lintCmd, nil)

	var out struct {
		Findings []lintFinding `json:"findings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("lint --json: %v\n%s", err, stdout.String())
	}
	got := map[string]lintFinding{}
	for _, f := range out.Findings {
		if strings.HasPrefix(f.Rule, "dead-ref") {
			got[f.File] = f
		}
	}
	if f := got["src/old/live.go"]; f.Rule != "dead-ref" || f.Advisory {
		t.Errorf("living doc finding = %+v, want gating dead-ref", f)
	}
	if f := got["src/old/audited.go"]; f.Rule != "dead-ref-record" || !f.Advisory {
		t.Errorf("record finding = %+v, want advisory dead-ref-record", f)
	}
}

package git

// @doc CLAUDE.md

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

type Git struct {
	workDir string
}

func New(workDir string) *Git {
	return &Git{workDir: workDir}
}

func (g *Git) run(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = g.workDir

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}

	return strings.TrimSpace(stdout.String()), nil
}

func (g *Git) IsRepo() bool {
	_, err := g.run("rev-parse", "--git-dir")
	return err == nil
}

// CheckIgnore returns the subset of paths that git would ignore (respecting
// .gitignore, .git/info/exclude, and global excludes). Paths must be relative
// to the repo root. A clean exit with no matches is not an error.
func (g *Git) CheckIgnore(paths []string) (map[string]bool, error) {
	ignored := make(map[string]bool)
	if len(paths) == 0 {
		return ignored, nil
	}

	cmd := exec.Command("git", "check-ignore", "--stdin")
	cmd.Dir = g.workDir
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\n") + "\n")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// Exit code 1 means "nothing ignored", which is not a failure.
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return ignored, nil
		}
		return nil, fmt.Errorf("git check-ignore: %w: %s", err, stderr.String())
	}

	for _, line := range splitNonEmpty(strings.TrimSpace(stdout.String())) {
		ignored[line] = true
	}
	return ignored, nil
}

func (g *Git) HeadShort() (string, error) {
	return g.run("rev-parse", "--short", "HEAD")
}

// ResolveShort resolves any ref (HEAD, a branch, a sha) to its short hash.
func (g *Git) ResolveShort(ref string) (string, error) {
	return g.run("rev-parse", "--short", ref)
}

// LastCommitMatching returns the newest commit that changed a line matching
// regex in path, or "" when no such commit exists.
func (g *Git) LastCommitMatching(path, regex string) (string, error) {
	return g.run("log", "-1", "--format=%h", "-G", regex, "--", path)
}

// WorkingTreeFiles returns files changed in the working tree relative to HEAD,
// including staged, unstaged, and untracked (non-ignored) files.
func (g *Git) WorkingTreeFiles() ([]string, error) {
	tracked, err := g.run("diff", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	untracked, err := g.run("ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	var files []string
	for _, line := range append(splitNonEmpty(tracked), splitNonEmpty(untracked)...) {
		if !seen[line] {
			seen[line] = true
			files = append(files, line)
		}
	}
	return files, nil
}

// ListFiles returns every tracked file plus untracked, non-ignored ones. A file
// deleted from the working tree but not yet from the index is still listed, so
// callers that mean "on disk" must check.
func (g *Git) ListFiles() ([]string, error) {
	out, err := g.run("ls-files", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	return splitNonEmpty(out), nil
}

// StagedFiles returns files staged in the index relative to HEAD.
func (g *Git) StagedFiles() ([]string, error) {
	out, err := g.run("diff", "--name-only", "--cached")
	if err != nil {
		return nil, err
	}
	return splitNonEmpty(out), nil
}

// UntrackedFiles returns untracked, non-ignored files, optionally filtered to
// the supplied relative paths.
func (g *Git) UntrackedFiles(files []string) ([]string, error) {
	args := []string{"ls-files", "--others", "--exclude-standard"}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return splitNonEmpty(out), nil
}

func (g *Git) HeadFull() (string, error) {
	return g.run("rev-parse", "HEAD")
}

// StageAndAmend stages paths and folds them into the current HEAD commit
// (keeping its message). Used by `ack --amend` so a "reviewed, no edit" floor
// lands in the same commit as the code it reviews.
func (g *Git) StageAndAmend(paths ...string) error {
	if _, err := g.run(append([]string{"add", "--"}, paths...)...); err != nil {
		return err
	}
	_, err := g.run("commit", "--amend", "--no-edit")
	return err
}

// LastCommit returns the short hash of the most recent commit that touched
// path, or "" if the path has no commits yet (new/untracked). This is the
// "last reviewed" anchor for a doc: code committed after it is unreviewed.
func (g *Git) LastCommit(path string) (string, error) {
	return g.run("log", "-1", "--format=%h", "--", path)
}

// FileHistory returns the hashes of commits on HEAD touching any of paths,
// oldest first. Empty when the paths have no history.
func (g *Git) FileHistory(paths ...string) ([]string, error) {
	out, err := g.run(append([]string{"log", "--format=%H", "--reverse", "HEAD", "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	return splitNonEmpty(out), nil
}

// ShowFileAt returns the content of path at ref (trailing whitespace trimmed).
func (g *Git) ShowFileAt(ref, path string) (string, error) {
	return g.run("show", ref+":"+path)
}

// PathCommit is one commit that touched a path. Parents are the nearest
// ancestors that ALSO touched it (git's history simplification), so walking
// them follows the path's own history through merges without a linear order.
type PathCommit struct {
	Hash    string
	Parents []string
}

// PathHistory returns the commits on HEAD touching any of paths, newest first.
// Several paths make one history: a file renamed by a format migration keeps
// its predecessor's commits as ancestors in the walk.
func (g *Git) PathHistory(paths ...string) ([]PathCommit, error) {
	// --parents is what rewrites %P to the simplified history; without it %P
	// names the real parents, which mostly did not touch the path.
	out, err := g.run(append([]string{"log", "--parents", "--format=%H %P", "HEAD", "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	var commits []PathCommit
	for _, line := range splitNonEmpty(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		commits = append(commits, PathCommit{Hash: fields[0], Parents: fields[1:]})
	}
	return commits, nil
}

// FileVersion is path's content at one ref. Exists is false when the path is
// absent there (deleted, or not yet added).
type FileVersion struct {
	Content string
	Exists  bool
}

// ShowFileAtEach returns path's content at every ref, in ref order, from a
// single git process. A caller reading one file across hundreds of commits
// would otherwise pay one `git show` per commit.
func (g *Git) ShowFileAtEach(refs []string, path string) ([]FileVersion, error) {
	versions := make([]FileVersion, len(refs))
	if len(refs) == 0 {
		return versions, nil
	}

	var stdin strings.Builder
	for _, ref := range refs {
		stdin.WriteString(ref + ":" + path + "\n")
	}

	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = g.workDir
	cmd.Stdin = strings.NewReader(stdin.String())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w: %s", err, stderr.String())
	}

	// Each reply is `<oid> <type> <size>\n<size bytes>\n`, or `<input> missing\n`.
	// The size is the only safe way through the body: content may contain
	// anything, including lines that look like a header.
	rest := stdout.Bytes()
	for i := range refs {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return nil, fmt.Errorf("git cat-file --batch: truncated reply for %s", refs[i])
		}
		line := string(rest[:nl])
		rest = rest[nl+1:]
		// Checked by suffix, not field count: the echoed input is the path, and
		// a path with a space in it would otherwise split into a fake header.
		if strings.HasSuffix(line, " missing") {
			continue
		}
		header := strings.Fields(line)
		if len(header) != 3 {
			return nil, fmt.Errorf("git cat-file --batch: unexpected reply %q for %s", line, refs[i])
		}
		size, err := strconv.Atoi(header[2])
		if err != nil || size < 0 || size+1 > len(rest) {
			return nil, fmt.Errorf("git cat-file --batch: malformed reply for %s", refs[i])
		}
		if header[1] == "blob" {
			versions[i] = FileVersion{Content: string(rest[:size]), Exists: true}
		}
		rest = rest[size+1:]
	}
	return versions, nil
}

// CommitCount returns the number of commits on HEAD touching path.
func (g *Git) CommitCount(path string) (int, error) {
	out, err := g.run("rev-list", "--count", "HEAD", "--", path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// IsAncestor reports whether commit a is an ancestor of commit b (a is older).
// Used to pick the newer of a doc's last commit and an ack floor. A clean
// "not an ancestor" (exit 1) is not an error; unknown commits are.
func (g *Git) IsAncestor(a, b string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", a, b)
	cmd.Dir = g.workDir

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w: %s", a, b, err, stderr.String())
	}
	return true, nil
}

// FullHash resolves ref to its full commit hash.
func (g *Git) FullHash(ref string) (string, error) {
	return g.run("rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// VirtualMerge returns a commit whose tree is the merge of commits (two or
// more, full hashes) and whose parents are exactly those commits. It stands in
// for "everything any of these commits contains": diffing it against HEAD shows
// only changes none of them contains, in HEAD's line numbers, and
// `<it>..HEAD` lists only commits none of them reaches. Every existing caller of
// a single baseline commit therefore works on it unchanged.
//
// The objects are written to the repository but nothing references them, so
// `git gc` prunes them. Author, committer and date are fixed by the inputs,
// so the same set of commits always yields the same hash and repeated runs add
// nothing new. A merge conflict still yields a tree (with conflict markers in
// the conflicted files), which can only make those files look changed — the
// direction that over-reports.
func (g *Git) VirtualMerge(commits []string) (string, error) {
	if len(commits) < 2 {
		return "", fmt.Errorf("virtual merge needs at least two commits, got %d", len(commits))
	}
	newest := int64(0)
	for _, c := range commits {
		out, err := g.run("log", "-1", "--format=%ct", c)
		if err != nil {
			return "", err
		}
		ts, err := strconv.ParseInt(out, 10, 64)
		if err != nil {
			return "", fmt.Errorf("bad commit time %q for %s", out, c)
		}
		if ts > newest {
			newest = ts
		}
	}
	date := fmt.Sprintf("@%d +0000", newest)

	cur := commits[0]
	for i := 1; i < len(commits); i++ {
		tree, err := g.mergeTree(cur, commits[i])
		if err != nil {
			return "", err
		}
		args := []string{"commit-tree", "--no-gpg-sign", tree}
		for _, p := range commits[:i+1] {
			args = append(args, "-p", p)
		}
		args = append(args, "-m", "docdiff virtual review baseline")
		cmd := exec.Command("git", args...)
		cmd.Dir = g.workDir
		cmd.Env = append(cmd.Environ(),
			"GIT_AUTHOR_NAME=docdiff", "GIT_AUTHOR_EMAIL=docdiff@invalid", "GIT_AUTHOR_DATE="+date,
			"GIT_COMMITTER_NAME=docdiff", "GIT_COMMITTER_EMAIL=docdiff@invalid", "GIT_COMMITTER_DATE="+date,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("git commit-tree: %w: %s", err, stderr.String())
		}
		cur = strings.TrimSpace(stdout.String())
	}
	return cur, nil
}

// mergeTree writes the merge of a and b and returns its tree. Exit status 1
// means the merge had conflicts; the first output line is still the tree.
func (g *Git) mergeTree(a, b string) (string, error) {
	cmd := exec.Command("git", "merge-tree", "--write-tree", "--no-messages", "--allow-unrelated-histories", a, b)
	cmd.Dir = g.workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 {
			return "", fmt.Errorf("git merge-tree %s %s: %w: %s", a, b, err, stderr.String())
		}
	}
	tree, _, _ := strings.Cut(stdout.String(), "\n")
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return "", fmt.Errorf("git merge-tree %s %s: no tree in output", a, b)
	}
	return tree, nil
}

// FilesTouchedOnlyBy returns the paths (filtered to files) changed by commits
// reachable from tip but not from any of excluded — what tip contributes that
// the excluded commits do not.
func (g *Git) FilesTouchedOnlyBy(tip string, excluded []string, files []string) ([]string, int, error) {
	args := []string{"log", "--format=%x00", "--name-only", tip}
	for _, e := range excluded {
		args = append(args, "^"+e)
	}
	args = append(args, "--")
	args = append(args, files...)
	out, err := g.run(args...)
	if err != nil {
		return nil, 0, err
	}
	seen := map[string]bool{}
	var paths []string
	commits := 0
	for _, line := range splitNonEmpty(out) {
		if line == "\x00" {
			commits++
			continue
		}
		if line != "" && !seen[line] {
			seen[line] = true
			paths = append(paths, line)
		}
	}
	return paths, commits, nil
}

// MergeAttribute returns the value of the `merge` gitattribute for path
// ("union", "unspecified", ...).
func (g *Git) MergeAttribute(path string) (string, error) {
	out, err := g.run("check-attr", "merge", "--", path)
	if err != nil {
		return "", err
	}
	if i := strings.LastIndex(out, ": "); i >= 0 {
		return out[i+2:], nil
	}
	return out, nil
}

func (g *Git) CommitInfo(hash string) (string, error) {
	return g.run("log", "-1", "--format=%h (%ar)", hash)
}

func (g *Git) CommitDate(hash string) (string, error) {
	return g.run("log", "-1", "--format=%cs", hash)
}

func (g *Git) CommitSubject(hash string) (string, error) {
	return g.run("log", "-1", "--format=%s", hash)
}

func (g *Git) ChangedFilesBetween(fromHash, toHash string, files []string) ([]string, error) {
	args := []string{"diff", "--name-only", fromHash + ".." + toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	output, err := g.run(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return nil, nil
	}

	return strings.Split(output, "\n"), nil
}

func (g *Git) CommitsBetween(fromHash, toHash string, files []string) ([]string, error) {
	args := []string{"log", "--oneline", fromHash + ".." + toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	output, err := g.run(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return nil, nil
	}

	return strings.Split(output, "\n"), nil
}

func (g *Git) CommitDetails(fromHash, toHash string, files []string) ([]CommitDetail, error) {
	args := []string{"log", "--format=%H|%h|%s", fromHash + ".." + toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	output, err := g.run(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return nil, nil
	}

	lines := strings.Split(output, "\n")
	details := make([]CommitDetail, 0, len(lines))

	for _, line := range lines {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) == 3 {
			details = append(details, CommitDetail{
				Hash:    parts[0],
				Short:   parts[1],
				Subject: parts[2],
			})
		}
	}

	return details, nil
}

func (g *Git) Diff(fromHash, toHash string, files []string) (string, error) {
	args := []string{"diff", fromHash + ".." + toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	return g.run(args...)
}

// ChangedFilesSince returns files (optionally filtered) that differ between
// fromHash and the working tree, or the index when staged is true.
func (g *Git) ChangedFilesSince(fromHash string, staged bool, files []string) ([]string, error) {
	args := []string{"diff", "--name-only"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, fromHash)
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	output, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return splitNonEmpty(output), nil
}

// NameStatus is one `git diff --name-status` entry. Path is the new-side path
// (or the deleted path for 'D'); OldPath is set for renames/copies.
type NameStatus struct {
	Status  byte // 'A', 'M', 'D', 'R', 'C', ...
	Path    string
	OldPath string
}

// NameStatusSince returns name-status entries between fromHash and the working
// tree, or the index when staged. Renames are detected (git's default -M).
func (g *Git) NameStatusSince(fromHash string, staged bool, files []string) ([]NameStatus, error) {
	args := []string{"diff", "--name-status"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, fromHash)
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out), nil
}

// NameStatusBetween returns name-status entries for fromHash..toHash.
func (g *Git) NameStatusBetween(fromHash, toHash string, files []string) ([]NameStatus, error) {
	args := []string{"diff", "--name-status", fromHash + ".." + toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out), nil
}

func parseNameStatus(out string) []NameStatus {
	var res []NameStatus
	for _, ln := range splitNonEmpty(out) {
		parts := strings.Split(ln, "\t")
		if len(parts) < 2 || parts[0] == "" {
			continue
		}
		ns := NameStatus{Status: parts[0][0]}
		if (ns.Status == 'R' || ns.Status == 'C') && len(parts) >= 3 {
			ns.OldPath, ns.Path = parts[1], parts[2]
		} else {
			ns.Path = parts[1]
		}
		res = append(res, ns)
	}
	return res
}

// DiffSince diffs fromHash against the working tree, or the index when staged.
func (g *Git) DiffSince(fromHash string, staged bool, files []string) (string, error) {
	args := []string{"diff"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, fromHash)
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	return g.run(args...)
}

func (g *Git) ShowCommitDiff(hash string, files []string) (string, error) {
	args := []string{"show", "--format=", hash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}

	return g.run(args...)
}

// ShowCommitHunks returns, per file, the new-side line ranges a single commit
// changed (its diff against its parent), classified like ChangedHunksSince.
// Used by `ack --required` to replay check's scope matching over HEAD's own diff.
func (g *Git) ShowCommitHunks(hash string, tag string) (map[string][]LineRange, error) {
	out, err := g.run("show", "--format=", "--unified=0", "--no-color", hash)
	if err != nil {
		return nil, err
	}
	return parseHunks(out, tag), nil
}

func (g *Git) FilesChangedInCommit(hash string, filterFiles []string) ([]string, error) {
	args := []string{"diff-tree", "--no-commit-id", "--name-only", "-r", hash}

	output, err := g.run(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return nil, nil
	}

	changedFiles := strings.Split(output, "\n")

	if len(filterFiles) == 0 {
		return changedFiles, nil
	}

	filterSet := make(map[string]bool)
	for _, f := range filterFiles {
		filterSet[f] = true
	}

	filtered := make([]string, 0)
	for _, f := range changedFiles {
		if filterSet[f] {
			filtered = append(filtered, f)
		}
	}

	return filtered, nil
}

type CommitDetail struct {
	Hash    string
	Short   string
	Subject string
}

// LineRange is an inclusive 1-based range of new-side lines a diff hunk touched.
// AnnotationOnly marks hunks whose every changed (+/-) line contains the
// annotation tag — ownership-map churn, not a code change (same rule as
// annotationOnlyHunk in internal/commands/difffilter.go).
type LineRange struct {
	Start          int
	End            int
	AnnotationOnly bool
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ChangedHunksSince returns, per file, the new-side line ranges changed against
// fromHash (working tree, or the index when staged). Uses --unified=0 so ranges
// are tight. Untracked files never appear (they aren't in a diff). Each range
// is classified AnnotationOnly when every changed line contains tag (pass ""
// to skip classification). Used for hunk-level scope matching in `check`.
func (g *Git) ChangedHunksSince(fromHash string, staged bool, files []string, tag string) (map[string][]LineRange, error) {
	args := []string{"diff", "--unified=0", "--no-color"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, fromHash)
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return parseHunks(out, tag), nil
}

// ChangedHunksBetween returns, per file, the new-side line ranges changed
// between two commits — the committed-history counterpart of
// ChangedHunksSince. parseHunks is diff-text generic, so scope matching works
// over a commit range exactly as it does over the working tree.
func (g *Git) ChangedHunksBetween(fromHash, toHash string, files []string, tag string) (map[string][]LineRange, error) {
	args := []string{"diff", "--unified=0", "--no-color", fromHash, toHash}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := g.run(args...)
	if err != nil {
		return nil, err
	}
	return parseHunks(out, tag), nil
}

func parseHunks(diff string, tag string) map[string][]LineRange {
	result := make(map[string][]LineRange)
	if diff == "" {
		return result
	}
	var file string
	var cur *LineRange // hunk being classified
	curHasReal := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			// New file block: its "--- a/..." header must not be counted as a
			// changed line of the previous hunk.
			cur = nil
			file = ""
		case strings.HasPrefix(line, "+++ "):
			// "+++ b/path" (or "/dev/null" for a deletion).
			cur = nil
			p := strings.TrimPrefix(line, "+++ ")
			if p == "/dev/null" {
				file = ""
				continue
			}
			file = strings.TrimPrefix(p, "b/")
		case strings.HasPrefix(line, "@@") && file != "":
			cur = nil
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			end := start + count - 1
			if count == 0 {
				end = start // pure deletion: the line the removal sits at
			}
			result[file] = append(result[file], LineRange{Start: start, End: end})
			if tag != "" {
				cur = &result[file][len(result[file])-1]
				curHasReal = false
			}
		case cur != nil && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			if strings.Contains(line, tag) && !curHasReal {
				cur.AnnotationOnly = true
			} else {
				curHasReal = true
				cur.AnnotationOnly = false
			}
		}
	}
	return result
}

func splitNonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

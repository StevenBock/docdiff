package commands

// @doc CLAUDE.md

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Acknowledgements record docs reviewed at a commit where their linked code
// changed but the doc itself needed no edit. Two on-disk formats exist, at the
// repo root, committed and shared:
//
//   - legacyAcksFile: one JSON object, doc path -> one floor. Two branches that
//     ack the same doc conflict in it, and resolving by picking a side drops a
//     review. Still read, and still written for a repo that uses it.
//   - acksLogFile: JSON Lines, one record per line, several floors per doc. With
//     `merge=union` in .gitattributes git merges it by itself, so no review is
//     lost; duplicates and superseded lines are harmless on read.
//
// docdiff never converts between them on its own: `docdiff acks migrate` does.
const (
	legacyAcksFile = ".docdiff-acks.json"
	acksLogFile    = ".docdiff-acks.jsonl"
)

// acksFileNames lists every ack file name, in the order history reads them.
var acksFileNames = []string{legacyAcksFile, acksLogFile}

type ackFormat int

const (
	ackFormatNone ackFormat = iota
	ackFormatLegacy
	ackFormatLines
)

func (f ackFormat) fileName() string {
	if f == ackFormatLegacy {
		return legacyAcksFile
	}
	return acksLogFile
}

var errBothAckFiles = fmt.Errorf("both %s and %s exist; docdiff will not choose one. Run 'docdiff acks migrate' to fold %s into %s, then commit",
	legacyAcksFile, acksLogFile, legacyAcksFile, acksLogFile)

// detectAckFormat reports which ack file the repo uses. Both present is an
// error: picking one silently drops the other's reviews.
func detectAckFormat(rootDir string) (ackFormat, error) {
	legacy, err := fileExists(filepath.Join(rootDir, legacyAcksFile))
	if err != nil {
		return ackFormatNone, err
	}
	lines, err := fileExists(filepath.Join(rootDir, acksLogFile))
	if err != nil {
		return ackFormatNone, err
	}
	switch {
	case legacy && lines:
		return ackFormatNone, errBothAckFiles
	case legacy:
		return ackFormatLegacy, nil
	case lines:
		return ackFormatLines, nil
	}
	return ackFormatNone, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// ackEntry is one recorded review: the floor commit, and why the doc needed no
// edit. An ack asserts "I read this and it is still true", and six months later
// a bare sha cannot be told apart from a rubber stamp.
type ackEntry struct {
	Commit string `json:"commit"`
	Reason string `json:"reason,omitempty"`
}

// UnmarshalJSON accepts both the original bare-sha form and the object form, so
// a repo full of `{"docs/A.md": "abc123"}` keeps parsing after an upgrade.
func (a *ackEntry) UnmarshalJSON(data []byte) error {
	var sha string
	if err := json.Unmarshal(data, &sha); err == nil {
		a.Commit, a.Reason = sha, ""
		return nil
	}
	type plain ackEntry // shed the method set, or this recurses
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*a = ackEntry(p)
	return nil
}

// MarshalJSON writes the bare-sha form when there is no reason, so adopting
// this version doesn't rewrite every existing entry into a noisier shape.
func (a ackEntry) MarshalJSON() ([]byte, error) {
	if a.Reason == "" {
		return json.Marshal(a.Commit)
	}
	type plain ackEntry
	return json.Marshal(plain(a))
}

// ackRecord is one line of acksLogFile. Field order is the write order, so the
// file sorts by doc first.
type ackRecord struct {
	Doc    string `json:"doc"`
	Commit string `json:"commit"`
	Reason string `json:"reason,omitempty"`
}

// ackSet is every recorded floor, per doc, deduplicated, in file order. A
// legacy file yields at most one floor per doc.
type ackSet map[string][]ackEntry

func (s ackSet) add(doc string, e ackEntry) {
	for _, have := range s[doc] {
		if have == e {
			return
		}
	}
	s[doc] = append(s[doc], e)
}

// union folds other into s; used where one commit carries both files.
func (s ackSet) union(other ackSet) {
	for doc, entries := range other {
		for _, e := range entries {
			s.add(doc, e)
		}
	}
}

func parseLegacyAcks(data []byte) (ackSet, error) {
	entries := map[string]ackEntry{}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	set := make(ackSet, len(entries))
	for doc, e := range entries {
		set[doc] = []ackEntry{e}
	}
	return set, nil
}

// parseAckLines reads acksLogFile. Blank lines, exact duplicates (a union merge
// produces them) and floors another floor supersedes are all fine. A line that
// is not a record — conflict markers from a merge without the union driver,
// a hand edit gone wrong — is an error naming the line, never skipped:
// skipping would drop a review without anyone seeing it.
func parseAckLines(data []byte) (ackSet, error) {
	set := ackSet{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r ackRecord
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", acksLogFile, i+1, err)
		}
		if r.Doc == "" || r.Commit == "" {
			return nil, fmt.Errorf("%s line %d: a record needs both \"doc\" and \"commit\"", acksLogFile, i+1)
		}
		set.add(r.Doc, ackEntry{Commit: r.Commit, Reason: r.Reason})
	}
	return set, nil
}

func parseAckFile(name string, data []byte) (ackSet, error) {
	if name == acksLogFile {
		return parseAckLines(data)
	}
	return parseLegacyAcks(data)
}

// loadAckSet reads the repo's ack records and reports the format they came
// from. No file is not an error.
func loadAckSet(rootDir string) (ackSet, ackFormat, error) {
	format, err := detectAckFormat(rootDir)
	if err != nil || format == ackFormatNone {
		return ackSet{}, format, err
	}
	data, err := os.ReadFile(filepath.Join(rootDir, format.fileName()))
	if err != nil {
		return nil, format, err
	}
	set, err := parseAckFile(format.fileName(), data)
	return set, format, err
}

// loadAcks reads the ack records — what staleness computation needs.
func loadAcks(rootDir string) (ackSet, error) {
	set, _, err := loadAckSet(rootDir)
	return set, err
}

// ackFileLabel names the ack file in messages: the one in use, or the one
// `ack` would create.
func ackFileLabel(rootDir string) string {
	format, err := detectAckFormat(rootDir)
	if err != nil {
		return legacyAcksFile + "/" + acksLogFile
	}
	if format == ackFormatNone {
		return acksLogFile
	}
	return format.fileName()
}

func saveAcks(rootDir string, format ackFormat, acks ackSet) error {
	var data []byte
	if format == ackFormatLegacy {
		// One floor per doc: the newest written wins, exactly as before.
		flat := make(map[string]ackEntry, len(acks))
		for doc, entries := range acks {
			if len(entries) > 0 {
				flat[doc] = entries[len(entries)-1]
			}
		}
		var err error
		data, err = json.MarshalIndent(flat, "", "    ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
	} else {
		var err error
		data, err = encodeAckLines(acks)
		if err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(rootDir, format.fileName()), data, 0644)
}

// encodeAckLines writes one record per line, sorted by doc, then commit, then
// reason. A stable order keeps two sides' additions for different docs in
// different places, and the union driver handles additions that land together.
func encodeAckLines(acks ackSet) ([]byte, error) {
	var records []ackRecord
	for doc, entries := range acks {
		for _, e := range entries {
			records = append(records, ackRecord{Doc: doc, Commit: e.Commit, Reason: e.Reason})
		}
	}
	sort.Slice(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if a.Doc != b.Doc {
			return a.Doc < b.Doc
		}
		if a.Commit != b.Commit {
			return a.Commit < b.Commit
		}
		return a.Reason < b.Reason
	})
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf) // Encode ends every record with '\n'
	enc.SetEscapeHTML(false)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// gitattributesLine is what makes git merge acksLogFile by itself.
const gitattributesLine = acksLogFile + " merge=union"

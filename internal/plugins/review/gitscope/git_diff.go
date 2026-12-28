package gitscope

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	spoofedBatchMaxPaths = 128
	spoofedBatchMaxBytes = 32 * 1024
)

type spoofedTextRepairState struct {
	ctx          context.Context
	repoDir      string
	extraCfgArgs []string
	baseSHA      string
	headSHA      string
	manifest     []ManifestEntry
	sections     map[int][]byte
	stats        map[int]numstatEntry
	firstSec     map[int]ParsedDiffSection
	secCount     map[int]int
}

func (st *spoofedTextRepairState) collectBatchPaths(batch []int) []string {
	seen := make(map[string]struct{}, len(batch)*2)
	var paths []string
	addPath := func(path string) {
		if path == "" {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	for _, idx := range batch {
		e := st.manifest[idx]
		addPath(e.OldPath)
		addPath(e.Path)
	}
	return paths
}

func (st *spoofedTextRepairState) runBatch(batch []int, useNoRenames bool) error {
	paths := st.collectBatchPaths(batch)
	if len(paths) == 0 {
		return errors.New("leere Pfadliste für --text-Reparatur")
	}
	extra := make([]string, 0, 4+len(paths))
	if useNoRenames {
		extra = append(extra, "--no-renames")
	}
	extra = append(extra, "--text", st.baseSHA, st.headSHA, "--")
	extra = append(extra, paths...)

	args := append([]string{"--literal-pathspecs"}, BuildDiffArgs(extra...)...)
	raw, err := RunGitRaw(st.ctx, st.repoDir, st.extraCfgArgs, args...)
	if err != nil {
		return err
	}
	secs, _ := ParseDiffSections(raw)
	matched, err := matchDiffSections(secs, st.manifest, batch)
	if err != nil {
		return err
	}
	for secPos, sec := range secs {
		idx := matched[secPos]
		if idx < 0 {
			continue
		}
		if err := st.recordRepairedSection(idx, sec); err != nil {
			return err
		}
	}
	return nil
}

func (st *spoofedTextRepairState) recordRepairedSection(idx int, sec ParsedDiffSection) error {
	switch st.secCount[idx] {
	case 0:
		st.firstSec[idx] = sec
		st.secCount[idx] = 1
	case 1:
		if !isValidTypechangePair(st.manifest[idx], st.firstSec[idx], sec) {
			return fmt.Errorf("mehrdeutiger --text-Diff-Abschnitt für %q (Status %q)", st.manifest[idx].Path, st.manifest[idx].Status)
		}
		st.secCount[idx] = 2
	default:
		return fmt.Errorf("mehrdeutiger --text-Diff-Abschnitt für %q (Status %q)", st.manifest[idx].Path, st.manifest[idx].Status)
	}
	st.sections[idx] = append(st.sections[idx], sec.Raw...)
	cur := st.stats[idx]
	cur.Added += sec.added
	cur.Deleted += sec.deleted
	st.stats[idx] = cur
	return nil
}

func (st *spoofedTextRepairState) processBatches(indices []int, useNoRenames bool) error {
	if len(indices) == 0 {
		return nil
	}
	var batch []int
	batchBytes := 0
	for _, idx := range indices {
		e := st.manifest[idx]
		entryBytes := len(e.Path) + len(e.OldPath) + 2
		if len(batch) > 0 && (len(batch) >= spoofedBatchMaxPaths || batchBytes+entryBytes > spoofedBatchMaxBytes) {
			if err := st.runBatch(batch, useNoRenames); err != nil {
				return err
			}
			batch = batch[:0]
			batchBytes = 0
		}
		batch = append(batch, idx)
		batchBytes += entryBytes
	}
	if len(batch) > 0 {
		return st.runBatch(batch, useNoRenames)
	}
	return nil
}

func spliceRepairedDiffSections(
	prefix []byte,
	origSections []ParsedDiffSection,
	origMatched []int,
	manifest []ManifestEntry,
	spoofedIndices []int,
	repairedSections map[int][]byte,
) ([]byte, error) {
	var combined bytes.Buffer
	combined.Write(prefix)
	emittedRepaired := make(map[int]bool, len(spoofedIndices))
	origFirstSec := make(map[int]ParsedDiffSection, len(manifest))
	origFirstPos := make(map[int]int, len(manifest))
	origSecCount := make(map[int]int, len(manifest))
	for secPos, sec := range origSections {
		idx := origMatched[secPos]
		if idx < 0 {
			return nil, fmt.Errorf("Diff-Abschnitt %q konnte keinem Manifesteintrag eindeutig zugeordnet werden", sec.HeaderLine)
		}
		switch origSecCount[idx] {
		case 0:
			origFirstSec[idx] = sec
			origFirstPos[idx] = secPos
			origSecCount[idx] = 1
			if rep, isSpoofed := repairedSections[idx]; isSpoofed {
				combined.Write(rep)
				emittedRepaired[idx] = true
			} else {
				combined.Write(sec.Raw)
			}
		case 1:
			if !isValidTypechangePair(manifest[idx], origFirstSec[idx], sec) || origFirstPos[idx]+1 != secPos {
				return nil, fmt.Errorf("mehrdeutige oder doppelte Diff-Abschnittszuordnung für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
			}
			origSecCount[idx] = 2
			if _, isSpoofed := repairedSections[idx]; !isSpoofed {
				combined.Write(sec.Raw)
			}
		default:
			return nil, fmt.Errorf("mehrdeutige oder doppelte Diff-Abschnittszuordnung für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
		}
	}
	for _, idx := range spoofedIndices {
		if !emittedRepaired[idx] {
			return nil, fmt.Errorf("gespoofter Text-Eintrag %q konnte im kanonischen Patch nicht ersetzt werden", manifest[idx].Path)
		}
	}
	return combined.Bytes(), nil
}

func repairSpoofedTextStatsAndPatch(
	ctx context.Context,
	repoDir string,
	extraCfgArgs []string,
	baseSHA, headSHA string,
	manifest []ManifestEntry,
	spoofedIndices []int,
	patchRaw *[]byte,
) error {
	if len(spoofedIndices) == 0 {
		return nil
	}

	allIndices := make([]int, len(manifest))
	for i := range manifest {
		allIndices[i] = i
	}
	origSections, prefix := ParseDiffSections(*patchRaw)
	origMatched, err := matchDiffSections(origSections, manifest, allIndices)
	if err != nil {
		return err
	}

	var renameIndices, plainIndices []int
	for _, idx := range spoofedIndices {
		if manifest[idx].Status == "R" || manifest[idx].Status == "C" {
			renameIndices = append(renameIndices, idx)
		} else {
			plainIndices = append(plainIndices, idx)
		}
	}

	st := &spoofedTextRepairState{
		ctx:          ctx,
		repoDir:      repoDir,
		extraCfgArgs: extraCfgArgs,
		baseSHA:      baseSHA,
		headSHA:      headSHA,
		manifest:     manifest,
		sections:     make(map[int][]byte, len(spoofedIndices)),
		stats:        make(map[int]numstatEntry, len(spoofedIndices)),
		firstSec:     make(map[int]ParsedDiffSection, len(spoofedIndices)),
		secCount:     make(map[int]int, len(spoofedIndices)),
	}
	if err := st.processBatches(plainIndices, true); err != nil {
		return err
	}
	// Jedes gespoofte Rename-/Copy-Paar einzeln reparieren, damit die Rename-Paarung
	// nicht durch weitere Quellen oder Ziele im selben Batch abweicht.
	for _, idx := range renameIndices {
		if err := st.runBatch([]int{idx}, false); err != nil {
			return err
		}
	}

	for _, idx := range spoofedIndices {
		if len(st.sections[idx]) == 0 {
			return fmt.Errorf("gespoofter Text-Eintrag %q lieferte keinen --text-Patch", manifest[idx].Path)
		}
		manifest[idx].Binary = false
		manifest[idx].Added = st.stats[idx].Added
		manifest[idx].Deleted = st.stats[idx].Deleted
	}

	rebuilt, err := spliceRepairedDiffSections(prefix, origSections, origMatched, manifest, spoofedIndices, st.sections)
	if err != nil {
		return err
	}
	*patchRaw = rebuilt
	return nil
}

type ParsedDiffSection struct {
	Raw        []byte
	HeaderLine string
	RenameFrom string
	RenameTo   string
	CopyFrom   string
	CopyTo     string
	PlusPath   string
	MinusPath  string
	isDeleted  bool
	isNew      bool
	added      int
	deleted    int
}

func isValidTypechangePair(entry ManifestEntry, first, second ParsedDiffSection) bool {
	if entry.Status != "T" {
		return false
	}
	if first.HeaderLine != second.HeaderLine {
		return false
	}
	return (first.isDeleted && !first.isNew && second.isNew && !second.isDeleted) ||
		(first.isNew && !first.isDeleted && second.isDeleted && !second.isNew)
}

// unquoteGitCPath entquotiert einen C-Style-quotierten Git-Pfad ("..."),
// wie ihn git diff auch bei core.quotePath=false für Tab, Zeilenumbruch,
// Anführungszeichen, Backslash oder Steuerzeichen ausgibt.
func unquoteGitCPath(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s) - 2)
	for i := 1; i < len(s)-1; i++ {
		ch := s[i]
		if ch != '\\' {
			b.WriteByte(ch)
			continue
		}
		if i+1 >= len(s)-1 {
			return s, false
		}
		i++
		esc := s[i]
		switch esc {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '\\':
			b.WriteByte('\\')
		case '"':
			b.WriteByte('"')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			if i+2 >= len(s)-1 {
				return s, false
			}
			d1, d2, d3 := s[i], s[i+1], s[i+2]
			if d1 < '0' || d1 > '7' || d2 < '0' || d2 > '7' || d3 < '0' || d3 > '7' {
				return s, false
			}
			val := int(d1-'0')*64 + int(d2-'0')*8 + int(d3-'0')
			if val > 255 {
				return s, false
			}
			b.WriteByte(byte(val))
			i += 2
		default:
			return s, false
		}
	}
	return b.String(), true
}

func findClosingGitQuote(s string) int {
	if len(s) < 2 || s[0] != '"' {
		return -1
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func ParseDiffGitQuotedPair(line string) (oldPath, newPath string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(line, "diff --git ")
	if !hasPrefix {
		return "", "", false
	}

	var aUnq, bUnq string
	if strings.HasPrefix(rest, "\"") {
		endA := findClosingGitQuote(rest)
		if endA <= 0 || endA+1 >= len(rest) || rest[endA+1] != ' ' {
			return "", "", false
		}
		aRaw := rest[:endA+1]
		bRaw := rest[endA+2:]
		var okA bool
		aUnq, okA = unquoteGitCPath(aRaw)
		if !okA {
			return "", "", false
		}
		var okB bool
		bUnq, okB = unquoteOptionalGitCPath(bRaw)
		if !okB {
			return "", "", false
		}
	} else if idx := strings.Index(rest, " \"b/"); idx >= 0 {
		aUnq = rest[:idx]
		bRaw := rest[idx+1:]
		var okB bool
		bUnq, okB = unquoteGitCPath(bRaw)
		if !okB {
			return "", "", false
		}
	} else {
		return "", "", false
	}

	aStripped, okA := strings.CutPrefix(aUnq, "a/")
	bStripped, okB := strings.CutPrefix(bUnq, "b/")
	if !okA || !okB {
		return "", "", false
	}
	return aStripped, bStripped, true
}

func unquoteOptionalGitCPath(raw string) (string, bool) {
	if strings.HasPrefix(raw, "\"") {
		return unquoteGitCPath(raw)
	}
	return raw, true
}

func extractDiffHeaderPath(raw, prefix string) string {
	if raw == "" || raw == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(raw, "\"") {
		trimmed := raw
		if strings.HasSuffix(trimmed, "\"\t") {
			trimmed = strings.TrimSuffix(trimmed, "\t")
		}
		if unq, ok := unquoteGitCPath(trimmed); ok {
			if p, hasPrefix := strings.CutPrefix(unq, prefix); hasPrefix {
				return p
			}
		}
		return ""
	}
	if p, hasPrefix := strings.CutPrefix(raw, prefix); hasPrefix {
		return p
	}
	return ""
}

func unquoteOptionalHeaderPath(raw string) string {
	if strings.HasPrefix(raw, "\"") {
		if unq, ok := unquoteGitCPath(raw); ok {
			return unq
		}
	}
	return raw
}

func ParseDiffSections(patch []byte) ([]ParsedDiffSection, []byte) {
	var sections []ParsedDiffSection
	secStart := -1
	inFileHeader := false
	oldRemaining := 0
	newRemaining := 0

	var cur ParsedDiffSection
	var prefix []byte

	for pos := 0; pos < len(patch); {
		relNL := bytes.IndexByte(patch[pos:], '\n')
		lineEnd := len(patch)
		nextPos := len(patch)
		if relNL >= 0 {
			lineEnd = pos + relNL
			nextPos = lineEnd + 1
		}
		lineBytes := patch[pos:lineEnd]

		if oldRemaining > 0 || newRemaining > 0 {
			consumeDiffHunkLine(lineBytes, &oldRemaining, &newRemaining, &cur, secStart >= 0)
			pos = nextPos
			continue
		}

		if bytes.HasPrefix(lineBytes, []byte("diff --git ")) {
			if secStart >= 0 {
				cur.Raw = patch[secStart:pos]
				sections = append(sections, cur)
			} else if pos > 0 {
				prefix = patch[:pos]
			}
			secStart = pos
			inFileHeader = true
			cur = ParsedDiffSection{
				HeaderLine: string(lineBytes),
			}
			pos = nextPos
			continue
		}

		line := string(lineBytes)
		if inFileHeader {
			applyDiffFileHeaderLine(&cur, line)
			if oldCnt, newCnt, ok := parseHunkHeader(line); ok {
				inFileHeader = false
				oldRemaining = oldCnt
				newRemaining = newCnt
			}
			pos = nextPos
			continue
		}

		if oldCnt, newCnt, ok := parseHunkHeader(line); ok {
			oldRemaining = oldCnt
			newRemaining = newCnt
		}
		pos = nextPos
	}

	if secStart >= 0 {
		cur.Raw = patch[secStart:]
		sections = append(sections, cur)
	} else if len(patch) > 0 {
		prefix = patch
	}

	return sections, prefix
}

type diffSectionPairKey struct {
	status  string
	oldPath string
	newPath string
}

type diffSectionMatcher struct {
	renamePairToIdx      map[diffSectionPairKey]int
	nonRenameHeaderToIdx map[string]int
	nonRenamePathToIdx   map[string]int
}

func buildDiffSectionMatcher(manifest []ManifestEntry, targetIndices []int) (*diffSectionMatcher, error) {
	m := &diffSectionMatcher{
		renamePairToIdx:      make(map[diffSectionPairKey]int),
		nonRenameHeaderToIdx: make(map[string]int, len(targetIndices)),
		nonRenamePathToIdx:   make(map[string]int, len(targetIndices)),
	}
	for _, idx := range targetIndices {
		e := manifest[idx]
		if e.Status == "R" || e.Status == "C" {
			if e.OldPath == "" || e.Path == "" {
				return nil, fmt.Errorf("unvollständiger %s-Manifesteintrag (%q -> %q)", e.Status, e.OldPath, e.Path)
			}
			key := diffSectionPairKey{status: e.Status, oldPath: e.OldPath, newPath: e.Path}
			if prev, exists := m.renamePairToIdx[key]; exists && prev != idx {
				return nil, fmt.Errorf("mehrdeutiger %s-Manifestschlüssel %q -> %q", e.Status, e.OldPath, e.Path)
			}
			m.renamePairToIdx[key] = idx
			continue
		}
		hdr := "diff --git a/" + e.Path + " b/" + e.Path
		if prev, exists := m.nonRenameHeaderToIdx[hdr]; exists && prev != idx {
			return nil, fmt.Errorf("mehrdeutiger Diff-Header-Schlüssel %q", hdr)
		}
		m.nonRenameHeaderToIdx[hdr] = idx
		if e.Path != "" {
			if prev, exists := m.nonRenamePathToIdx[e.Path]; exists && prev != idx {
				return nil, fmt.Errorf("mehrdeutiger Manifestpfad %q", e.Path)
			}
			m.nonRenamePathToIdx[e.Path] = idx
		}
	}
	return m, nil
}

func (m *diffSectionMatcher) lookupNonRenamePath(raw string) (int, bool, error) {
	if raw == "" {
		return -1, false, nil
	}
	exactIdx, exactOK := m.nonRenamePathToIdx[raw]
	if trimmed, hadTab := strings.CutSuffix(raw, "\t"); hadTab {
		trimIdx, trimOK := m.nonRenamePathToIdx[trimmed]
		if exactOK && trimOK && exactIdx != trimIdx {
			return -1, false, fmt.Errorf("mehrdeutiger Pfad-Header %q", raw)
		}
		if exactOK {
			return exactIdx, true, nil
		}
		if trimOK {
			return trimIdx, true, nil
		}
		return -1, false, nil
	}
	if exactOK {
		return exactIdx, true, nil
	}
	return -1, false, nil
}

func (m *diffSectionMatcher) matchPair(status, from, to, headerLine, kindLabel string) (int, error) {
	if from == "" || to == "" {
		return -1, fmt.Errorf("unvollständige %s-Header in Diff-Abschnitt %q", kindLabel, headerLine)
	}
	if idx, ok := m.renamePairToIdx[diffSectionPairKey{status: status, oldPath: from, newPath: to}]; ok {
		return idx, nil
	}
	return -1, nil
}

func (m *diffSectionMatcher) matchOne(sec ParsedDiffSection) (int, error) {
	if sec.RenameFrom != "" || sec.RenameTo != "" {
		return m.matchPair("R", sec.RenameFrom, sec.RenameTo, sec.HeaderLine, "Rename")
	}
	if sec.CopyFrom != "" || sec.CopyTo != "" {
		return m.matchPair("C", sec.CopyFrom, sec.CopyTo, sec.HeaderLine, "Copy")
	}
	if oldP, newP, ok := ParseDiffGitQuotedPair(sec.HeaderLine); ok {
		if oldP == newP {
			if idx, found := m.nonRenamePathToIdx[newP]; found {
				return idx, nil
			}
		}
		return -1, nil
	}
	if idx, ok := m.nonRenameHeaderToIdx[sec.HeaderLine]; ok {
		return idx, nil
	}
	plusIdx, plusOK, err := m.lookupNonRenamePath(sec.PlusPath)
	if err != nil {
		return -1, err
	}
	minusIdx, minusOK, err := m.lookupNonRenamePath(sec.MinusPath)
	if err != nil {
		return -1, err
	}
	if plusOK && minusOK && plusIdx != minusIdx {
		return -1, fmt.Errorf("widersprüchliche +++/--- Header in Diff-Abschnitt %q", sec.HeaderLine)
	}
	if plusOK {
		return plusIdx, nil
	}
	if minusOK {
		return minusIdx, nil
	}
	return -1, nil
}

func matchDiffSections(sections []ParsedDiffSection, manifest []ManifestEntry, targetIndices []int) ([]int, error) {
	m, err := buildDiffSectionMatcher(manifest, targetIndices)
	if err != nil {
		return nil, err
	}
	matched := make([]int, len(sections))
	for i, sec := range sections {
		idx, err := m.matchOne(sec)
		if err != nil {
			return nil, err
		}
		matched[i] = idx
	}
	return matched, nil
}

func parseHunkHeader(line string) (oldCount, newCount int, ok bool) {
	if !strings.HasPrefix(line, "@@ -") {
		return 0, 0, false
	}
	rest := line[len("@@ "):]
	end := strings.Index(rest, " @@")
	if end <= 0 {
		return 0, 0, false
	}
	fields := strings.Fields(rest[:end])
	if len(fields) != 2 {
		return 0, 0, false
	}
	oldCnt, okOld := parseHunkRangeCount(fields[0], '-')
	newCnt, okNew := parseHunkRangeCount(fields[1], '+')
	if !okOld || !okNew {
		return 0, 0, false
	}
	return oldCnt, newCnt, true
}

func parseHunkRangeCount(spec string, prefix byte) (int, bool) {
	if len(spec) < 2 || spec[0] != prefix {
		return 0, false
	}
	body := spec[1:]
	if startStr, countStr, hasComma := strings.Cut(body, ","); hasComma {
		start, errStart := strconv.Atoi(startStr)
		count, errCount := strconv.Atoi(countStr)
		if errStart != nil || errCount != nil || start < 0 || count < 0 {
			return 0, false
		}
		return count, true
	}
	start, err := strconv.Atoi(body)
	if err != nil || start < 0 {
		return 0, false
	}
	return 1, true
}

func consumeDiffHunkLine(lineBytes []byte, oldRemaining, newRemaining *int, cur *ParsedDiffSection, inSection bool) {
	if len(lineBytes) == 0 {
		if *oldRemaining > 0 {
			*oldRemaining--
		}
		if *newRemaining > 0 {
			*newRemaining--
		}
		return
	}
	switch lineBytes[0] {
	case ' ':
		if *oldRemaining > 0 {
			*oldRemaining--
		}
		if *newRemaining > 0 {
			*newRemaining--
		}
	case '+':
		if *newRemaining > 0 {
			*newRemaining--
		}
		if inSection {
			cur.added++
		}
	case '-':
		if *oldRemaining > 0 {
			*oldRemaining--
		}
		if inSection {
			cur.deleted++
		}
	case '\\':
		// "\ No newline at end of file" ändert keinen Hunk-Zeilenzähler.
	}
}

func applyDiffFileHeaderLine(cur *ParsedDiffSection, line string) {
	switch {
	case strings.HasPrefix(line, "rename from "):
		cur.RenameFrom = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "rename from "))
	case strings.HasPrefix(line, "rename to "):
		cur.RenameTo = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "rename to "))
	case strings.HasPrefix(line, "copy from "):
		cur.CopyFrom = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "copy from "))
	case strings.HasPrefix(line, "copy to "):
		cur.CopyTo = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "copy to "))
	case strings.HasPrefix(line, "deleted file mode "):
		cur.isDeleted = true
	case strings.HasPrefix(line, "new file mode "):
		cur.isNew = true
	case strings.HasPrefix(line, "+++ "):
		cur.PlusPath = extractDiffHeaderPath(strings.TrimPrefix(line, "+++ "), "b/")
	case strings.HasPrefix(line, "--- "):
		cur.MinusPath = extractDiffHeaderPath(strings.TrimPrefix(line, "--- "), "a/")
	}
}

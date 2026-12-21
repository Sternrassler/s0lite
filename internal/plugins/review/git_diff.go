package review

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
)

const (
	spoofedBatchMaxPaths = 128
	spoofedBatchMaxBytes = 32 * 1024
)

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
	origSections, prefix := parseDiffSections(*patchRaw)
	origMatched, err := matchDiffSections(origSections, manifest, allIndices)
	if err != nil {
		return err
	}

	var renameIndices []int
	var plainIndices []int
	for _, idx := range spoofedIndices {
		if manifest[idx].Status == "R" || manifest[idx].Status == "C" {
			renameIndices = append(renameIndices, idx)
		} else {
			plainIndices = append(plainIndices, idx)
		}
	}

	repairedSections := make(map[int][]byte, len(spoofedIndices))
	repairedStats := make(map[int]numstatEntry, len(spoofedIndices))
	repairedFirstSec := make(map[int]parsedDiffSection, len(spoofedIndices))
	repairedSecCount := make(map[int]int, len(spoofedIndices))

	runBatch := func(batch []int, useNoRenames bool) error {
		seen := make(map[string]struct{}, len(batch)*2)
		var paths []string
		addPath := func(p string) {
			if p == "" {
				return
			}
			if _, ok := seen[p]; ok {
				return
			}
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
		for _, idx := range batch {
			e := manifest[idx]
			addPath(e.OldPath)
			addPath(e.Path)
		}
		if len(paths) == 0 {
			return fmt.Errorf("leere Pfadliste für --text-Reparatur")
		}

		extra := make([]string, 0, 4+len(paths))
		if useNoRenames {
			extra = append(extra, "--no-renames")
		}
		extra = append(extra, "--text", baseSHA, headSHA, "--")
		extra = append(extra, paths...)

		args := append([]string{"--literal-pathspecs"}, buildDiffArgs(extra...)...)
		raw, err := runGitRaw(ctx, repoDir, extraCfgArgs, args...)
		if err != nil {
			return err
		}

		secs, _ := parseDiffSections(raw)
		matched, err := matchDiffSections(secs, manifest, batch)
		if err != nil {
			return err
		}
		for secPos, sec := range secs {
			idx := matched[secPos]
			if idx < 0 {
				continue
			}
			switch repairedSecCount[idx] {
			case 0:
				repairedFirstSec[idx] = sec
				repairedSecCount[idx] = 1
			case 1:
				if !isValidTypechangePair(manifest[idx], repairedFirstSec[idx], sec) {
					return fmt.Errorf("mehrdeutiger --text-Diff-Abschnitt für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
				}
				repairedSecCount[idx] = 2
			default:
				return fmt.Errorf("mehrdeutiger --text-Diff-Abschnitt für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
			}
			repairedSections[idx] = append(repairedSections[idx], sec.raw...)
			st := repairedStats[idx]
			st.Added += sec.added
			st.Deleted += sec.deleted
			repairedStats[idx] = st
		}
		return nil
	}

	processBatches := func(indices []int, useNoRenames bool) error {
		if len(indices) == 0 {
			return nil
		}
		var batch []int
		batchBytes := 0
		for _, idx := range indices {
			e := manifest[idx]
			entryBytes := len(e.Path) + len(e.OldPath) + 2
			if len(batch) > 0 && (len(batch) >= spoofedBatchMaxPaths || batchBytes+entryBytes > spoofedBatchMaxBytes) {
				if err := runBatch(batch, useNoRenames); err != nil {
					return err
				}
				batch = batch[:0]
				batchBytes = 0
			}
			batch = append(batch, idx)
			batchBytes += entryBytes
		}
		if len(batch) > 0 {
			if err := runBatch(batch, useNoRenames); err != nil {
				return err
			}
		}
		return nil
	}

	if err := processBatches(plainIndices, true); err != nil {
		return err
	}
	// Jedes gespoofte Rename-/Copy-Paar einzeln reparieren, damit die Rename-Paarung
	// nicht durch weitere Quellen oder Ziele im selben Batch abweicht.
	for _, idx := range renameIndices {
		if err := runBatch([]int{idx}, false); err != nil {
			return err
		}
	}

	for _, idx := range spoofedIndices {
		if len(repairedSections[idx]) == 0 {
			return fmt.Errorf("gespoofter Text-Eintrag %q lieferte keinen --text-Patch", manifest[idx].Path)
		}
		manifest[idx].Binary = false
		st := repairedStats[idx]
		manifest[idx].Added = st.Added
		manifest[idx].Deleted = st.Deleted
	}

	var combined bytes.Buffer
	combined.Write(prefix)
	emittedRepaired := make(map[int]bool, len(spoofedIndices))
	origFirstSec := make(map[int]parsedDiffSection, len(manifest))
	origFirstPos := make(map[int]int, len(manifest))
	origSecCount := make(map[int]int, len(manifest))
	for secPos, sec := range origSections {
		idx := origMatched[secPos]
		if idx < 0 {
			return fmt.Errorf("Diff-Abschnitt %q konnte keinem Manifesteintrag eindeutig zugeordnet werden", sec.headerLine)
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
				combined.Write(sec.raw)
			}
		case 1:
			if !isValidTypechangePair(manifest[idx], origFirstSec[idx], sec) || origFirstPos[idx]+1 != secPos {
				return fmt.Errorf("mehrdeutige oder doppelte Diff-Abschnittszuordnung für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
			}
			origSecCount[idx] = 2
			if _, isSpoofed := repairedSections[idx]; isSpoofed {
				continue
			}
			combined.Write(sec.raw)
		default:
			return fmt.Errorf("mehrdeutige oder doppelte Diff-Abschnittszuordnung für %q (Status %q)", manifest[idx].Path, manifest[idx].Status)
		}
	}

	for _, idx := range spoofedIndices {
		if !emittedRepaired[idx] {
			return fmt.Errorf("gespoofter Text-Eintrag %q konnte im kanonischen Patch nicht ersetzt werden", manifest[idx].Path)
		}
	}

	*patchRaw = combined.Bytes()
	return nil
}

type parsedDiffSection struct {
	raw        []byte
	headerLine string
	renameFrom string
	renameTo   string
	copyFrom   string
	copyTo     string
	plusPath   string
	minusPath  string
	isDeleted  bool
	isNew      bool
	added      int
	deleted    int
}

func isValidTypechangePair(entry ManifestEntry, first, second parsedDiffSection) bool {
	if entry.Status != "T" {
		return false
	}
	if first.headerLine != second.headerLine {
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

func parseDiffGitQuotedPair(line string) (oldPath, newPath string, ok bool) {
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
		if strings.HasPrefix(bRaw, "\"") {
			var okB bool
			bUnq, okB = unquoteGitCPath(bRaw)
			if !okB {
				return "", "", false
			}
		} else {
			bUnq = bRaw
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

func parseDiffSections(patch []byte) ([]parsedDiffSection, []byte) {
	var sections []parsedDiffSection
	secStart := -1
	inFileHeader := false
	oldRemaining := 0
	newRemaining := 0

	var cur parsedDiffSection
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
			if len(lineBytes) == 0 {
				if oldRemaining > 0 {
					oldRemaining--
				}
				if newRemaining > 0 {
					newRemaining--
				}
				pos = nextPos
				continue
			}
			switch lineBytes[0] {
			case ' ':
				if oldRemaining > 0 {
					oldRemaining--
				}
				if newRemaining > 0 {
					newRemaining--
				}
			case '+':
				if newRemaining > 0 {
					newRemaining--
				}
				if secStart >= 0 {
					cur.added++
				}
			case '-':
				if oldRemaining > 0 {
					oldRemaining--
				}
				if secStart >= 0 {
					cur.deleted++
				}
			case '\\':
				// "\ No newline at end of file" ändert keinen Hunk-Zeilenzähler.
			}
			pos = nextPos
			continue
		}

		if bytes.HasPrefix(lineBytes, []byte("diff --git ")) {
			if secStart >= 0 {
				cur.raw = patch[secStart:pos]
				sections = append(sections, cur)
			} else if pos > 0 {
				prefix = patch[:pos]
			}
			secStart = pos
			inFileHeader = true
			cur = parsedDiffSection{
				headerLine: string(lineBytes),
			}
			pos = nextPos
			continue
		}

		line := string(lineBytes)
		if inFileHeader {
			switch {
			case strings.HasPrefix(line, "rename from "):
				cur.renameFrom = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "rename from "))
			case strings.HasPrefix(line, "rename to "):
				cur.renameTo = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "rename to "))
			case strings.HasPrefix(line, "copy from "):
				cur.copyFrom = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "copy from "))
			case strings.HasPrefix(line, "copy to "):
				cur.copyTo = unquoteOptionalHeaderPath(strings.TrimPrefix(line, "copy to "))
			case strings.HasPrefix(line, "deleted file mode "):
				cur.isDeleted = true
			case strings.HasPrefix(line, "new file mode "):
				cur.isNew = true
			case strings.HasPrefix(line, "+++ "):
				cur.plusPath = extractDiffHeaderPath(strings.TrimPrefix(line, "+++ "), "b/")
			case strings.HasPrefix(line, "--- "):
				cur.minusPath = extractDiffHeaderPath(strings.TrimPrefix(line, "--- "), "a/")
			}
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
		cur.raw = patch[secStart:]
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

func matchDiffSections(sections []parsedDiffSection, manifest []ManifestEntry, targetIndices []int) ([]int, error) {
	renamePairToIdx := make(map[diffSectionPairKey]int)
	nonRenameHeaderToIdx := make(map[string]int, len(targetIndices))
	nonRenamePathToIdx := make(map[string]int, len(targetIndices))

	for _, idx := range targetIndices {
		e := manifest[idx]
		if e.Status == "R" || e.Status == "C" {
			if e.OldPath == "" || e.Path == "" {
				return nil, fmt.Errorf("unvollständiger %s-Manifesteintrag (%q -> %q)", e.Status, e.OldPath, e.Path)
			}
			key := diffSectionPairKey{status: e.Status, oldPath: e.OldPath, newPath: e.Path}
			if prev, exists := renamePairToIdx[key]; exists && prev != idx {
				return nil, fmt.Errorf("mehrdeutiger %s-Manifestschlüssel %q -> %q", e.Status, e.OldPath, e.Path)
			}
			renamePairToIdx[key] = idx
			continue
		}

		hdr := "diff --git a/" + e.Path + " b/" + e.Path
		if prev, exists := nonRenameHeaderToIdx[hdr]; exists && prev != idx {
			return nil, fmt.Errorf("mehrdeutiger Diff-Header-Schlüssel %q", hdr)
		}
		nonRenameHeaderToIdx[hdr] = idx
		if e.Path != "" {
			if prev, exists := nonRenamePathToIdx[e.Path]; exists && prev != idx {
				return nil, fmt.Errorf("mehrdeutiger Manifestpfad %q", e.Path)
			}
			nonRenamePathToIdx[e.Path] = idx
		}
	}

	lookupNonRenamePath := func(raw string) (int, bool, error) {
		if raw == "" {
			return -1, false, nil
		}
		exactIdx, exactOK := nonRenamePathToIdx[raw]
		if trimmed, hadTab := strings.CutSuffix(raw, "\t"); hadTab {
			trimIdx, trimOK := nonRenamePathToIdx[trimmed]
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

	matched := make([]int, len(sections))
	for i, sec := range sections {
		if sec.renameFrom != "" || sec.renameTo != "" {
			if sec.renameFrom == "" || sec.renameTo == "" {
				return nil, fmt.Errorf("unvollständige Rename-Header in Diff-Abschnitt %q", sec.headerLine)
			}
			if idx, ok := renamePairToIdx[diffSectionPairKey{status: "R", oldPath: sec.renameFrom, newPath: sec.renameTo}]; ok {
				matched[i] = idx
			} else {
				matched[i] = -1
			}
			continue
		}
		if sec.copyFrom != "" || sec.copyTo != "" {
			if sec.copyFrom == "" || sec.copyTo == "" {
				return nil, fmt.Errorf("unvollständige Copy-Header in Diff-Abschnitt %q", sec.headerLine)
			}
			if idx, ok := renamePairToIdx[diffSectionPairKey{status: "C", oldPath: sec.copyFrom, newPath: sec.copyTo}]; ok {
				matched[i] = idx
			} else {
				matched[i] = -1
			}
			continue
		}

		if oldP, newP, ok := parseDiffGitQuotedPair(sec.headerLine); ok {
			if oldP == newP {
				if idx, found := nonRenamePathToIdx[newP]; found {
					matched[i] = idx
					continue
				}
			}
			matched[i] = -1
			continue
		}
		if idx, ok := nonRenameHeaderToIdx[sec.headerLine]; ok {
			matched[i] = idx
			continue
		}

		plusIdx, plusOK, err := lookupNonRenamePath(sec.plusPath)
		if err != nil {
			return nil, err
		}
		minusIdx, minusOK, err := lookupNonRenamePath(sec.minusPath)
		if err != nil {
			return nil, err
		}
		if plusOK && minusOK && plusIdx != minusIdx {
			return nil, fmt.Errorf("widersprüchliche +++/--- Header in Diff-Abschnitt %q", sec.headerLine)
		}
		if plusOK {
			matched[i] = plusIdx
			continue
		}
		if minusOK {
			matched[i] = minusIdx
			continue
		}
		matched[i] = -1
	}
	return matched, nil
}

// parseUnifiedDiffStats zählt hinzugefügte und gelöschte Zeilen je Ziel-Manifesteintrag
// anhand der Hunk-Kopfzeilen (@@ -a,b +c,d @@) eines kanonischen Unified-Diff-Patches.
func parseUnifiedDiffStats(patch []byte, manifest []ManifestEntry, targetIndices []int) map[int]numstatEntry {
	sections, _ := parseDiffSections(patch)
	matched, err := matchDiffSections(sections, manifest, targetIndices)
	if err != nil {
		return nil
	}
	stats := make(map[int]numstatEntry, len(targetIndices))
	for i, sec := range sections {
		idx := matched[i]
		if idx < 0 {
			continue
		}
		st := stats[idx]
		st.Added += sec.added
		st.Deleted += sec.deleted
		stats[idx] = st
	}
	return stats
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

package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/redact"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type BlockedDiffPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// DiffPrepareInput bündelt alle Eingaben zur Vorabprüfung und Filterung eines Commit- oder Arbeitsbaum-Diffs.
type DiffPrepareInput struct {
	Config           Config
	Policy           ReadPolicy
	SnapshotMode     string
	RepoDir          string
	BaseSHA          string
	HeadSHA          string
	Snapshot         *WorkingTreeSnapshot
	Manifest         []ManifestEntry
	Patch            string
	FailOnDisallowed bool
	Budget           *BudgetTracker
}

// PreparedDiff enthält das bereinigte, gefilterte und budgetierte Diff-Ergebnis vor Promptaufbau und Persistierung.
type PreparedDiff struct {
	Patch                  string
	DiffSHA256             string
	DiffBytes              int
	Manifest               []ManifestEntry
	BlockedPaths           []BlockedDiffPath
	CoverageDeficit        bool
	CoverageDeficitReasons []string
	Redacted               bool
	Truncated              bool
}

// PrepareDiffForReview wendet dieselbe allowedReads[]- und Ausschlussprüfung (.git/**, .s0lite/**,
// excludeGlobs, Traversal, Symlinks, FIFOs/nicht-reguläre Dateien) sowie maxDiffBytes und
// SanitizeAndScan vor Promptaufbau und Persistierung auf direkt übergebene Commit- und
// Arbeitsbaum-Diffs an.
func PrepareDiffForReview(ctx context.Context, input DiffPrepareInput) (PreparedDiff, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	maxDiffBytes := input.Config.MaxDiffBytes
	if maxDiffBytes <= 0 {
		maxDiffBytes = DefaultMaxDiffBytes
	}

	var (
		baseTree     map[string]headTreeEntry
		headTree     map[string]headTreeEntry
		extraCfgArgs []string
	)
	if input.SnapshotMode == SnapshotModeCommit && strings.TrimSpace(input.RepoDir) != "" {
		var err error
		extraCfgArgs, err = collectLocalConfigNeutralizationArgs(ctx, input.RepoDir)
		if err != nil {
			return PreparedDiff{}, err
		}
		if IsValidSHA40(input.BaseSHA) {
			baseTree, err = loadHeadTree(ctx, input.RepoDir, extraCfgArgs, input.BaseSHA)
			if err != nil {
				return PreparedDiff{}, err
			}
		}
		if IsValidSHA40(input.HeadSHA) {
			headTree, err = loadHeadTree(ctx, input.RepoDir, extraCfgArgs, input.HeadSHA)
			if err != nil {
				return PreparedDiff{}, err
			}
		}
	}

	snapshotFiles := make(map[string]SnapshotFile)
	skippedSymlinks := make(map[string]struct{})
	snapshotExcluded := make(map[string]struct{})
	if input.Snapshot != nil {
		for _, f := range input.Snapshot.Files {
			snapshotFiles[f.Path] = f
		}
		for _, s := range input.Snapshot.SkippedSymlinks {
			skippedSymlinks[normalizeRepoPath(s)] = struct{}{}
		}
		for _, e := range input.Snapshot.Excluded {
			snapshotExcluded[normalizeRepoPath(e)] = struct{}{}
		}
	}

	checkDiffPath := func(rawPath string) error {
		norm, err := input.Policy.CheckPath(rawPath)
		if err != nil {
			return err
		}
		if input.SnapshotMode == SnapshotModeCommit {
			if e, ok := headTree[norm]; ok {
				if e.Mode == "120000" {
					return fmt.Errorf("%w: Symlink (120000) %q im HEAD-Baum blockiert", ErrPathNotAllowed, norm)
				}
				if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
					return fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q im HEAD-Baum blockiert", ErrPathNotAllowed, e.Type, e.Mode, norm)
				}
			}
			if e, ok := baseTree[norm]; ok {
				if e.Mode == "120000" {
					return fmt.Errorf("%w: Symlink (120000) %q im BASE-Baum blockiert", ErrPathNotAllowed, norm)
				}
				if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
					return fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q im BASE-Baum blockiert", ErrPathNotAllowed, e.Type, e.Mode, norm)
				}
			}
			return nil
		}

		// Arbeitsbaum-Modus: Snapshot-Metadaten prüfen + nicht-blockierendes os.Lstat auf Disk (kein Open auf FIFO!).
		if _, isSym := skippedSymlinks[norm]; isSym {
			return fmt.Errorf("%w: Symlink %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
		}
		if _, isExcl := snapshotExcluded[norm]; isExcl {
			return fmt.Errorf("%w: ausgeschlossener Pfad %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
		}
		if sf, ok := snapshotFiles[norm]; ok {
			if sf.Mode&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: Symlink %q im Snapshot blockiert", ErrPathNotAllowed, norm)
			}
			if sf.Mode&os.ModeType != 0 {
				return fmt.Errorf("%w: nicht-reguläre Datei (%s) %q im Snapshot blockiert", ErrPathNotAllowed, sf.Mode.String(), norm)
			}
		}
		diskRoot := strings.TrimSpace(input.RepoDir)
		if diskRoot == "" && input.Snapshot != nil {
			diskRoot = strings.TrimSpace(input.Snapshot.RepoDir)
		}
		if diskRoot != "" {
			if err := checkWorkingTreeDiskPathLstat(diskRoot, norm); err != nil {
				return err
			}
		}
		return nil
	}

	var (
		res           PreparedDiff
		blockedByPath = make(map[string]string)
		filteredMan   []ManifestEntry
		keptPatchBuf  bytes.Buffer
	)
	recordBlocked := func(p, reason string) error {
		cleanReason := redact.Scan(reason).Text
		if input.FailOnDisallowed {
			return fmt.Errorf("%w: %s (%s)", ErrPathNotAllowed, p, cleanReason)
		}
		if _, exists := blockedByPath[p]; !exists {
			blockedByPath[p] = cleanReason
			res.BlockedPaths = append(res.BlockedPaths, BlockedDiffPath{
				Path:   p,
				Reason: cleanReason,
			})
		}
		res.CoverageDeficit = true
		msg := fmt.Sprintf("Diff-Pfad %q ausgelassen: %s", p, cleanReason)
		if !slices.Contains(res.CoverageDeficitReasons, msg) {
			res.CoverageDeficitReasons = append(res.CoverageDeficitReasons, msg)
		}
		if input.Budget != nil {
			input.Budget.RecordDeficit(msg)
		}
		return nil
	}

	// 1. Manifest prüfen und filtern.
	for _, entry := range input.Manifest {
		var entryErr error
		if entry.Path != "" {
			if err := checkDiffPath(entry.Path); err != nil {
				entryErr = err
				if rErr := recordBlocked(entry.Path, err.Error()); rErr != nil {
					return PreparedDiff{}, rErr
				}
			}
		}
		if entryErr == nil && entry.OldPath != "" {
			if err := checkDiffPath(entry.OldPath); err != nil {
				entryErr = err
				if rErr := recordBlocked(entry.OldPath, err.Error()); rErr != nil {
					return PreparedDiff{}, rErr
				}
			}
		}
		if entryErr == nil {
			filteredMan = append(filteredMan, entry)
		}
	}

	// 2. Patch sektionsweise prüfen und filtern.
	rawPatch := []byte(input.Patch)
	if len(rawPatch) > 0 {
		sections, prefix := parseDiffSections(rawPatch)
		if len(sections) == 0 && len(bytes.TrimSpace(prefix)) > 0 {
			// Nicht als diff --git strukturierter Text (z. B. einfaches Patch-Fragment):
			// zumindest keine unkontrollierten Spezialdateien; bei Strukturfehler fail-closed prüfen.
			if strings.Contains(string(prefix), "120000") {
				if rErr := recordBlocked("<patch>", "Symlink-Modus 120000 im Diff blockiert"); rErr != nil {
					return PreparedDiff{}, rErr
				}
			} else {
				keptPatchBuf.Write(prefix)
			}
		} else {
			if len(prefix) > 0 {
				keptPatchBuf.Write(prefix)
			}
			for _, sec := range sections {
				paths, modeErr := inspectDiffSectionPathsAndModes(sec)
				if modeErr != nil {
					label := "<unknown>"
					if len(paths) > 0 {
						label = paths[0]
					}
					if rErr := recordBlocked(label, modeErr.Error()); rErr != nil {
						return PreparedDiff{}, rErr
					}
					continue
				}
				if len(paths) == 0 {
					if rErr := recordBlocked(sec.headerLine, "Diff-Abschnitt ohne eindeutig zuordenbaren Pfad blockiert"); rErr != nil {
						return PreparedDiff{}, rErr
					}
					continue
				}
				blocked := false
				for _, p := range paths {
					if err := checkDiffPath(p); err != nil {
						blocked = true
						if rErr := recordBlocked(p, err.Error()); rErr != nil {
							return PreparedDiff{}, rErr
						}
						break
					}
				}
				if !blocked {
					keptPatchBuf.Write(sec.raw)
				}
			}
		}
	}

	// 3. SanitizeAndScan vor Promptaufbau und Persistierung.
	sanRes := redact.Scan(keptPatchBuf.String())
	patchStr := sanRes.Text
	res.Redacted = sanRes.Redacted

	// 4. maxDiffBytes-Budget erzwingen.
	if len(patchStr) > maxDiffBytes {
		res.Truncated = true
		res.CoverageDeficit = true
		const suffix = "\n[truncated: maxDiffBytes]\n"
		if maxDiffBytes <= len(suffix) {
			patchStr = truncateUTF8Bytes(patchStr, maxDiffBytes)
		} else {
			patchStr = truncateUTF8Bytes(patchStr, maxDiffBytes-len(suffix)) + suffix
		}
		reason := fmt.Sprintf("maxDiffBytes-Budget (%d Bytes) überschritten", maxDiffBytes)
		if !slices.Contains(res.CoverageDeficitReasons, reason) {
			res.CoverageDeficitReasons = append(res.CoverageDeficitReasons, reason)
		}
		if input.Budget != nil {
			input.Budget.RecordDiffBytes(len(patchStr), true)
		}
	} else if input.Budget != nil {
		input.Budget.RecordDiffBytes(len(patchStr), false)
	}

	res.Patch = patchStr
	res.DiffBytes = len(patchStr)
	res.DiffSHA256 = sha256HexBytes([]byte(patchStr))
	res.Manifest = filteredMan
	return res, nil
}

// checkWorkingTreeDiskPathLstat prüft über os.Lstat (niemals Open, daher kein Blockieren auf FIFOs!),
// ob ein Pfad oder eines seiner übergeordneten Segmente im Arbeitsbaum ein Symlink oder eine
// nicht-reguläre Datei (z. B. FIFO/Named Pipe, Socket, Device) ist.
func checkWorkingTreeDiskPathLstat(repoDir, normSlash string) error {
	cleanRoot := filepath.Clean(repoDir)
	segs := strings.Split(normSlash, "/")
	cur := cleanRoot
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Gelöschte Datei im Arbeitsbaum ist zulässig (nicht mehr vorhanden).
				return nil
			}
			return fmt.Errorf("%w: Lstat für %q fehlgeschlagen: %w", ErrPathNotAllowed, normSlash, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: Symlink %q im Arbeitsbaum blockiert", ErrPathNotAllowed, normSlash)
		}
		isLast := i == len(segs)-1
		if isLast {
			if !info.Mode().IsRegular() {
				kind := "nicht-reguläre Datei"
				if info.Mode()&os.ModeNamedPipe != 0 {
					kind = "FIFO/Named Pipe"
				}
				return fmt.Errorf("%w: %s %q im Arbeitsbaum blockiert", ErrPathNotAllowed, kind, normSlash)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("%w: nicht-Verzeichnis-Segment in %q blockiert", ErrPathNotAllowed, normSlash)
		}
	}
	return nil
}

func inspectDiffSectionPathsAndModes(sec parsedDiffSection) ([]string, error) {
	seen := make(map[string]struct{})
	var paths []string
	add := func(p string) {
		p = strings.TrimSuffix(p, "\t")
		if p == "" || p == "/dev/null" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}

	add(sec.renameFrom)
	add(sec.renameTo)
	add(sec.copyFrom)
	add(sec.copyTo)
	add(sec.minusPath)
	add(sec.plusPath)

	if oldP, newP, ok := parseDiffGitQuotedPair(sec.headerLine); ok {
		add(oldP)
		add(newP)
	} else if oldP, newP, ok := parseDiffGitUnquotedPair(sec.headerLine); ok {
		add(oldP)
		add(newP)
	}

	// Header-Zeilen der Diff-Sektion (vor erstem Hunk @@) auf Symlink-/Submodul-Modi prüfen.
	lines := strings.SplitSeq(string(sec.raw), "\n")
	for line := range lines {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		if isDisallowedDiffModeLine(line) {
			return paths, fmt.Errorf("%w: unzulässiger Git-Dateimodus in Diff-Header (%s)", ErrPathNotAllowed, strings.TrimSpace(line))
		}
	}
	return paths, nil
}

func parseDiffGitUnquotedPair(headerLine string) (oldPath, newPath string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(headerLine, "diff --git ")
	if !hasPrefix || !strings.HasPrefix(rest, "a/") {
		return "", "", false
	}
	// Suche die Trennung " b/" (bei identischen Pfaden eindeutig die Mitte, sonst letztes/passendes " b/").
	body := rest[2:]
	if len(body) >= 3 && (len(body)-3)%2 == 0 {
		half := (len(body) - 3) / 2
		if body[half:half+3] == " b/" && body[:half] == body[half+3:] {
			return body[:half], body[half+3:], true
		}
	}
	idx := strings.Index(body, " b/")
	if idx <= 0 {
		return "", "", false
	}
	return body[:idx], body[idx+3:], true
}

func isDisallowedDiffModeLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{
		"new file mode ",
		"deleted file mode ",
		"old mode ",
		"new mode ",
	} {
		if mode, ok := strings.CutPrefix(trimmed, prefix); ok {
			m := strings.TrimSpace(mode)
			return m != "100644" && m != "100755"
		}
	}
	if rest, ok := strings.CutPrefix(trimmed, "index "); ok {
		fields := strings.Fields(rest)
		if len(fields) >= 2 {
			m := fields[1]
			return m != "100644" && m != "100755"
		}
	}
	return false
}

// ReviewToolExecutorConfig konfiguriert den Snapshot-gebundenen Read-only-Tool-Executor.

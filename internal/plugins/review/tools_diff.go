package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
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
	Config           cascade.Config
	Policy           ReadPolicy
	SnapshotMode     string
	RepoDir          string
	BaseSHA          string
	HeadSHA          string
	Snapshot         *gitscope.WorkingTreeSnapshot
	Manifest         []gitscope.ManifestEntry
	Patch            string
	FailOnDisallowed bool
	Budget           *BudgetTracker
}

// PreparedDiff enthält das bereinigte, gefilterte und budgetierte Diff-Ergebnis vor Promptaufbau und Persistierung.
type PreparedDiff struct {
	Patch                  string
	DiffSHA256             string
	DiffBytes              int
	Manifest               []gitscope.ManifestEntry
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
type diffPreparer struct {
	input            DiffPrepareInput
	maxDiffBytes     int
	baseTree         map[string]gitscope.HeadTreeEntry
	headTree         map[string]gitscope.HeadTreeEntry
	snapshotFiles    map[string]gitscope.SnapshotFile
	skippedSymlinks  map[string]struct{}
	snapshotExcluded map[string]struct{}
	blockedByPath    map[string]string
	res              PreparedDiff
}

func newDiffPreparer(ctx context.Context, input DiffPrepareInput) (*diffPreparer, error) {
	maxDiffBytes := input.Config.MaxDiffBytes
	if maxDiffBytes <= 0 {
		maxDiffBytes = cascade.DefaultMaxDiffBytes
	}
	dp := &diffPreparer{
		input:            input,
		maxDiffBytes:     maxDiffBytes,
		snapshotFiles:    make(map[string]gitscope.SnapshotFile),
		skippedSymlinks:  make(map[string]struct{}),
		snapshotExcluded: make(map[string]struct{}),
		blockedByPath:    make(map[string]string),
	}
	if err := dp.loadCommitTrees(ctx); err != nil {
		return nil, err
	}
	if input.Snapshot != nil {
		for _, f := range input.Snapshot.Files {
			dp.snapshotFiles[f.Path] = f
		}
		for _, s := range input.Snapshot.SkippedSymlinks {
			dp.skippedSymlinks[gitscope.NormalizeRepoPath(s)] = struct{}{}
		}
		for _, e := range input.Snapshot.Excluded {
			dp.snapshotExcluded[gitscope.NormalizeRepoPath(e)] = struct{}{}
		}
	}
	return dp, nil
}

func (dp *diffPreparer) loadCommitTrees(ctx context.Context) error {
	if dp.input.SnapshotMode != gitscope.SnapshotModeCommit || strings.TrimSpace(dp.input.RepoDir) == "" {
		return nil
	}
	extraCfgArgs, err := gitscope.CollectLocalConfigNeutralizationArgs(ctx, dp.input.RepoDir)
	if err != nil {
		return err
	}
	if gitscope.IsValidSHA40(dp.input.BaseSHA) {
		dp.baseTree, err = gitscope.LoadHeadTree(ctx, dp.input.RepoDir, extraCfgArgs, dp.input.BaseSHA)
		if err != nil {
			return err
		}
	}
	if gitscope.IsValidSHA40(dp.input.HeadSHA) {
		dp.headTree, err = gitscope.LoadHeadTree(ctx, dp.input.RepoDir, extraCfgArgs, dp.input.HeadSHA)
		if err != nil {
			return err
		}
	}
	return nil
}

func checkCommitTreeEntry(tree map[string]gitscope.HeadTreeEntry, norm, label string) error {
	e, ok := tree[norm]
	if !ok {
		return nil
	}
	if e.Mode == "120000" {
		return fmt.Errorf("%w: Symlink (120000) %q im %s-Baum blockiert", ErrPathNotAllowed, norm, label)
	}
	if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
		return fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q im %s-Baum blockiert", ErrPathNotAllowed, e.Type, e.Mode, norm, label)
	}
	return nil
}

func (dp *diffPreparer) checkDiffPath(rawPath string) error {
	norm, err := dp.input.Policy.CheckPath(rawPath)
	if err != nil {
		return err
	}
	if dp.input.SnapshotMode == gitscope.SnapshotModeCommit {
		if err := checkCommitTreeEntry(dp.headTree, norm, "HEAD"); err != nil {
			return err
		}
		return checkCommitTreeEntry(dp.baseTree, norm, "BASE")
	}

	// Arbeitsbaum-Modus: Snapshot-Metadaten prüfen + nicht-blockierendes os.Lstat auf Disk (kein Open auf FIFO!).
	if _, isSym := dp.skippedSymlinks[norm]; isSym {
		return fmt.Errorf("%w: Symlink %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
	}
	if _, isExcl := dp.snapshotExcluded[norm]; isExcl {
		return fmt.Errorf("%w: ausgeschlossener Pfad %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
	}
	if sf, ok := dp.snapshotFiles[norm]; ok {
		if sf.Mode&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: Symlink %q im Snapshot blockiert", ErrPathNotAllowed, norm)
		}
		if sf.Mode&os.ModeType != 0 {
			return fmt.Errorf("%w: nicht-reguläre Datei (%s) %q im Snapshot blockiert", ErrPathNotAllowed, sf.Mode.String(), norm)
		}
	}
	diskRoot := strings.TrimSpace(dp.input.RepoDir)
	if diskRoot == "" && dp.input.Snapshot != nil {
		diskRoot = strings.TrimSpace(dp.input.Snapshot.RepoDir)
	}
	if diskRoot != "" {
		return checkWorkingTreeDiskPathLstat(diskRoot, norm)
	}
	return nil
}

func (dp *diffPreparer) recordBlocked(p, reason string) error {
	cleanReason := redact.Scan(reason).Text
	if dp.input.FailOnDisallowed {
		return fmt.Errorf("%w: %s (%s)", ErrPathNotAllowed, p, cleanReason)
	}
	if _, exists := dp.blockedByPath[p]; !exists {
		dp.blockedByPath[p] = cleanReason
		dp.res.BlockedPaths = append(dp.res.BlockedPaths, BlockedDiffPath{
			Path:   p,
			Reason: cleanReason,
		})
	}
	dp.res.CoverageDeficit = true
	msg := fmt.Sprintf("Diff-Pfad %q ausgelassen: %s", p, cleanReason)
	if !slices.Contains(dp.res.CoverageDeficitReasons, msg) {
		dp.res.CoverageDeficitReasons = append(dp.res.CoverageDeficitReasons, msg)
	}
	if dp.input.Budget != nil {
		dp.input.Budget.RecordDeficit(msg)
	}
	return nil
}

func (dp *diffPreparer) filterManifest() ([]gitscope.ManifestEntry, error) {
	var filteredMan []gitscope.ManifestEntry
	for _, entry := range dp.input.Manifest {
		var entryErr error
		if entry.Path != "" {
			if err := dp.checkDiffPath(entry.Path); err != nil {
				entryErr = err
				if rErr := dp.recordBlocked(entry.Path, err.Error()); rErr != nil {
					return nil, rErr
				}
			}
		}
		if entryErr == nil && entry.OldPath != "" {
			if err := dp.checkDiffPath(entry.OldPath); err != nil {
				entryErr = err
				if rErr := dp.recordBlocked(entry.OldPath, err.Error()); rErr != nil {
					return nil, rErr
				}
			}
		}
		if entryErr == nil {
			filteredMan = append(filteredMan, entry)
		}
	}
	return filteredMan, nil
}

func (dp *diffPreparer) filterPatch() (string, error) {
	rawPatch := []byte(dp.input.Patch)
	if len(rawPatch) == 0 {
		return "", nil
	}
	var keptPatchBuf bytes.Buffer
	sections, prefix := gitscope.ParseDiffSections(rawPatch)
	if len(sections) == 0 && len(bytes.TrimSpace(prefix)) > 0 {
		// Nicht als diff --git strukturierter Text (z. B. einfaches Patch-Fragment):
		// zumindest keine unkontrollierten Spezialdateien; bei Strukturfehler fail-closed prüfen.
		if strings.Contains(string(prefix), "120000") {
			if rErr := dp.recordBlocked("<patch>", "Symlink-Modus 120000 im Diff blockiert"); rErr != nil {
				return "", rErr
			}
		} else {
			keptPatchBuf.Write(prefix)
		}
		return keptPatchBuf.String(), nil
	}
	if len(prefix) > 0 {
		keptPatchBuf.Write(prefix)
	}
	for _, sec := range sections {
		if err := dp.filterDiffSection(sec, &keptPatchBuf); err != nil {
			return "", err
		}
	}
	return keptPatchBuf.String(), nil
}

func (dp *diffPreparer) filterDiffSection(sec gitscope.ParsedDiffSection, dst *bytes.Buffer) error {
	paths, modeErr := inspectDiffSectionPathsAndModes(sec)
	if modeErr != nil {
		label := "<unknown>"
		if len(paths) > 0 {
			label = paths[0]
		}
		return dp.recordBlocked(label, modeErr.Error())
	}
	if len(paths) == 0 {
		return dp.recordBlocked(sec.HeaderLine, "Diff-Abschnitt ohne eindeutig zuordenbaren Pfad blockiert")
	}
	for _, p := range paths {
		if err := dp.checkDiffPath(p); err != nil {
			return dp.recordBlocked(p, err.Error())
		}
	}
	dst.Write(sec.Raw)
	return nil
}

func (dp *diffPreparer) applyDiffBudget(patchStr string) string {
	if len(patchStr) > dp.maxDiffBytes {
		dp.res.Truncated = true
		dp.res.CoverageDeficit = true
		const suffix = "\n[truncated: maxDiffBytes]\n"
		if dp.maxDiffBytes <= len(suffix) {
			patchStr = truncateUTF8Bytes(patchStr, dp.maxDiffBytes)
		} else {
			patchStr = truncateUTF8Bytes(patchStr, dp.maxDiffBytes-len(suffix)) + suffix
		}
		reason := fmt.Sprintf("maxDiffBytes-Budget (%d Bytes) überschritten", dp.maxDiffBytes)
		if !slices.Contains(dp.res.CoverageDeficitReasons, reason) {
			dp.res.CoverageDeficitReasons = append(dp.res.CoverageDeficitReasons, reason)
		}
		if dp.input.Budget != nil {
			dp.input.Budget.RecordDiffBytes(len(patchStr), true)
		}
		return patchStr
	}
	if dp.input.Budget != nil {
		dp.input.Budget.RecordDiffBytes(len(patchStr), false)
	}
	return patchStr
}

func PrepareDiffForReview(ctx context.Context, input DiffPrepareInput) (PreparedDiff, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dp, err := newDiffPreparer(ctx, input)
	if err != nil {
		return PreparedDiff{}, err
	}

	// 1. Manifest prüfen und filtern.
	filteredMan, err := dp.filterManifest()
	if err != nil {
		return PreparedDiff{}, err
	}

	// 2. Patch sektionsweise prüfen und filtern.
	keptPatch, err := dp.filterPatch()
	if err != nil {
		return PreparedDiff{}, err
	}

	// 3. SanitizeAndScan vor Promptaufbau und Persistierung.
	sanRes := redact.Scan(keptPatch)
	dp.res.Redacted = sanRes.Redacted

	// 4. maxDiffBytes-Budget erzwingen.
	patchStr := dp.applyDiffBudget(sanRes.Text)

	dp.res.Patch = patchStr
	dp.res.DiffBytes = len(patchStr)
	dp.res.DiffSHA256 = sha256HexBytes([]byte(patchStr))
	dp.res.Manifest = filteredMan
	return dp.res, nil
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

func inspectDiffSectionPathsAndModes(sec gitscope.ParsedDiffSection) ([]string, error) {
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

	add(sec.RenameFrom)
	add(sec.RenameTo)
	add(sec.CopyFrom)
	add(sec.CopyTo)
	add(sec.MinusPath)
	add(sec.PlusPath)

	if oldP, newP, ok := gitscope.ParseDiffGitQuotedPair(sec.HeaderLine); ok {
		add(oldP)
		add(newP)
	} else if oldP, newP, ok := parseDiffGitUnquotedPair(sec.HeaderLine); ok {
		add(oldP)
		add(newP)
	}

	// Header-Zeilen der Diff-Sektion (vor erstem Hunk @@) auf Symlink-/Submodul-Modi prüfen.
	lines := strings.SplitSeq(string(sec.Raw), "\n")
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

package review

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// SnapshotModeCommit kennzeichnet ein Commit-Review (BASE..HEAD).
	SnapshotModeCommit = "commit"
	// SnapshotModeWorkingTree kennzeichnet einen eingefrorenen Arbeitsbaum-Snapshot.
	SnapshotModeWorkingTree = "working-tree"
)

var canonicalGitConfigArgs = []string{
	"-c", "color.ui=false",
	"-c", "color.diff=false",
	"-c", "diff.noprefix=false",
	"-c", "diff.mnemonicPrefix=false",
	"-c", "diff.srcPrefix=a/",
	"-c", "diff.dstPrefix=b/",
	"-c", "diff.algorithm=myers",
	"-c", "diff.context=3",
	"-c", "diff.interHunkContext=0",
	"-c", "diff.indentHeuristic=false",
	"-c", "diff.renames=true",
	"-c", "diff.renameLimit=1000",
	"-c", "diff.suppressBlankEmpty=false",
	"-c", "diff.external=",
	"-c", "core.autocrlf=false",
	"-c", "core.quotePath=false",
	"-c", "core.fsmonitor=false",
	"-c", "core.fileMode=true",
	"-c", "core.ignoreStat=false",
	"-c", "core.attributesFile=/dev/null",
}

var canonicalDiffArgs = []string{
	"-O/dev/null",
	"--full-index",
	"--no-color",
	"--no-ext-diff",
	"--no-textconv",
	"--submodule=short",
}

// ManifestEntry beschreibt eine einzelne Änderung im kanonischen Diff- oder Snapshot-Manifest.
type ManifestEntry struct {
	Status    string `json:"status"`
	RawStatus string `json:"raw_status,omitempty"`
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Added     int    `json:"added,omitempty"`
	Deleted   int    `json:"deleted,omitempty"`
	Bundle    string `json:"bundle"`
}

// Bundle fasst geänderte Pfade deterministisch nach Top-Level-Verzeichnis zusammen.
type Bundle struct {
	Name  string   `json:"name"`
	Files []string `json:"files"`
}

// CommitCoverage enthält den kanonischen Coverage-Pass für einen Commit-Bereich BASE..HEAD.
type CommitCoverage struct {
	RepoDir    string          `json:"repo_dir"`
	BaseRef    string          `json:"base_ref"`
	HeadRef    string          `json:"head_ref"`
	BaseSHA    string          `json:"base_sha"`
	HeadSHA    string          `json:"head_sha"`
	Manifest   []ManifestEntry `json:"manifest"`
	Bundles    []Bundle        `json:"bundles"`
	Patch      string          `json:"patch"`
	DiffBytes  int             `json:"diff_bytes"`
	DiffSHA256 string          `json:"diff_sha256"`
}

// SnapshotFile repräsentiert eine eingefrorene reguläre Datei im Arbeitsbaum-Snapshot.
// Unveränderte getrackte Dateien ohne byteverändernde Konvertierungsattribute werden
// über BlobSHA (HEAD-Blob) eingefroren; geänderte, untracked sowie konvertierte Dateien
// (z. B. .gitattributes text/eol/crlf mit abweichender Dateigröße, ident,
// working-tree-encoding) werden bytegenau von Disk eingelesen und per SHA256 gehasht.
type SnapshotFile struct {
	Path    string      `json:"path"`
	Status  string      `json:"status"`
	Mode    os.FileMode `json:"mode"`
	Size    int64       `json:"size"`
	SHA256  string      `json:"sha256"`
	BlobSHA string      `json:"blob_sha,omitempty"`
	Content []byte      `json:"-"`
	Binary  bool        `json:"binary,omitempty"`
	Bundle  string      `json:"bundle"`
}

// WorkingTreeSnapshot repräsentiert einen eingefrorenen SHA-256-Snapshot des Arbeitsbaums.
type WorkingTreeSnapshot struct {
	RepoDir         string          `json:"repo_dir"`
	SnapshotMode    string          `json:"snapshot_mode"`
	HeadSHA         string          `json:"head_sha,omitempty"`
	Files           []SnapshotFile  `json:"files"`
	Deleted         []string        `json:"deleted,omitempty"`
	Manifest        []ManifestEntry `json:"manifest"`
	Bundles         []Bundle        `json:"bundles"`
	SkippedSymlinks []string        `json:"skipped_symlinks,omitempty"`
	Excluded        []string        `json:"excluded,omitempty"`
	SnapshotSHA256  string          `json:"snapshot_sha256"`
	CreatedAt       time.Time       `json:"created_at"`
}

// SnapshotOptions steuert Ausschlüsse und fail-closed Budgetgrenzen für den Arbeitsbaum-Snapshot.
type SnapshotOptions struct {
	ExcludeGlobs      []string
	MaxFilesScanned   int
	MaxReadBytesTotal int
}

// File liefert die eingefrorene Datei zu relPath aus dem Snapshot ohne erneuten Plattenzugriff.
func (s *WorkingTreeSnapshot) File(relPath string) (SnapshotFile, bool) {
	if s == nil {
		return SnapshotFile{}, false
	}
	target := normalizeRepoPath(relPath)
	if target == "" {
		return SnapshotFile{}, false
	}
	for _, f := range s.Files {
		if f.Path == target {
			cp := f
			cp.Content = slices.Clone(f.Content)
			return cp, true
		}
	}
	return SnapshotFile{}, false
}

// GitEnv liefert die strikte Whitelist-Umgebung für kontrollierte Git-Aufrufe.
// Alle geerbten GIT_*-Variablen (wie GIT_DIFF_OPTS, GIT_EXTERNAL_DIFF,
// GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT, GIT_DIR, GIT_WORK_TREE) werden entfernt.
func GitEnv() []string {
	env := make([]string, 0, 7)
	if pathVal, ok := os.LookupEnv("PATH"); ok {
		env = append(env, "PATH="+pathVal)
	}
	if homeVal, ok := os.LookupEnv("HOME"); ok {
		env = append(env, "HOME="+homeVal)
	}
	env = append(env,
		"LANG=C",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

// CanonicalGitConfigArgs liefert eine Kopie der verbindlichen -c-Konfigurations-Overrides.
func CanonicalGitConfigArgs() []string {
	return slices.Clone(canonicalGitConfigArgs)
}

// CanonicalDiffArgs liefert eine Kopie der kanonischen git-diff-Schalter.
func CanonicalDiffArgs() []string {
	return slices.Clone(canonicalDiffArgs)
}

type gitExecError struct {
	args     []string
	exitCode int
	stderr   string
	err      error
}

func (e *gitExecError) Error() string {
	if e.stderr == "" {
		return fmt.Errorf("git %s fehlgeschlagen: %w", strings.Join(e.args, " "), e.err).Error()
	}
	return fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(e.args, " "), e.err, e.stderr).Error()
}

func (e *gitExecError) Unwrap() error {
	return e.err
}

func runGitRaw(ctx context.Context, repoDir string, extraConfigArgs []string, args ...string) ([]byte, error) {
	return runGitRawWithStdin(ctx, repoDir, extraConfigArgs, nil, args...)
}

func runGitRawWithStdin(ctx context.Context, repoDir string, extraConfigArgs []string, stdin []byte, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cleanDir := strings.TrimSpace(repoDir)
	if cleanDir == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	fullArgs := make([]string, 0, len(canonicalGitConfigArgs)+len(extraConfigArgs)+len(args))
	fullArgs = append(fullArgs, canonicalGitConfigArgs...)
	fullArgs = append(fullArgs, extraConfigArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = cleanDir
	cmd.Env = GitEnv()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		exitCode := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		return nil, &gitExecError{
			args:     slices.Clone(args),
			exitCode: exitCode,
			stderr:   strings.TrimSpace(stderr.String()),
			err:      err,
		}
	}
	return stdout.Bytes(), nil
}

func runGit(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	return runGitRaw(ctx, repoDir, nil, args...)
}

// collectLocalConfigNeutralizationArgs liest lokal konfigurierte Filter- und
// Diff-Treiber aus allen aktiven Repo-Scopes (inkl. [include]/[includeIf] und
// .git/config.worktree, ohne System-/Global-Config durch GitEnv) und erzeugt
// -c-Overrides, um deren Ausführung zuverlässig zu neutralisieren.
func collectLocalConfigNeutralizationArgs(ctx context.Context, repoDir string) ([]string, error) {
	out, err := runGitRaw(
		ctx,
		repoDir,
		nil,
		"config",
		"--includes",
		"--null",
		"--get-regexp",
		`^(filter|diff)\..*\.(clean|smudge|process|required|textconv|command|binary)$`,
	)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ge *gitExecError
		if errors.As(err, &ge) && ge.exitCode == 1 {
			return nil, nil
		}
		return nil, err
	}

	tokens := splitNulTokens(out)
	if len(tokens) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tokens))
	var extra []string
	for _, tok := range tokens {
		key := tok
		if nl := strings.IndexByte(tok, '\n'); nl >= 0 {
			key = tok[:nl]
		}
		if key == "" {
			continue
		}
		if strings.ContainsRune(key, '=') {
			return nil, fmt.Errorf("lokaler Git-Konfigurationsschlüssel %q enthält unzulässiges '=' und kann nicht sicher neutralisiert werden", key)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		lowerKey := strings.ToLower(key)
		switch {
		case strings.HasSuffix(lowerKey, ".required"), strings.HasSuffix(lowerKey, ".binary"):
			extra = append(extra, "-c", key+"=false")
		default:
			extra = append(extra, "-c", key+"=")
		}
	}
	return extra, nil
}

func validateGitRef(label, ref string) (string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", fmt.Errorf("%s darf nicht leer sein", label)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%s %q darf nicht mit '-' beginnen", label, ref)
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return "", fmt.Errorf("%s %q enthält unzulässige Leer- oder Steuerzeichen", label, ref)
	}
	return trimmed, nil
}

// IsValidSHA40 prüft, ob s eine 40-stellige hexadezimale Git-SHA ist.
func IsValidSHA40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ResolveCommitSHA löst ref in repoDir zu einer vollständigen 40-stelligen Commit-SHA auf.
func ResolveCommitSHA(ctx context.Context, repoDir, ref string) (string, error) {
	cleanRef, err := validateGitRef("Git-Ref", ref)
	if err != nil {
		return "", err
	}
	out, err := runGit(ctx, repoDir, "rev-parse", "--verify", cleanRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("Ref %q nicht auf Commit auflösbar: %w", cleanRef, err)
	}
	sha := strings.ToLower(strings.TrimSpace(string(out)))
	if !IsValidSHA40(sha) {
		return "", fmt.Errorf("aufgelöste SHA %q für %q ist keine 40-stellige Hex-SHA", sha, cleanRef)
	}
	return sha, nil
}

// EnsureAncestor prüft über git merge-base --is-ancestor, ob baseSHA ein Vorgänger von headSHA ist.
func EnsureAncestor(ctx context.Context, repoDir, baseSHA, headSHA string) error {
	if !IsValidSHA40(baseSHA) {
		return fmt.Errorf("ungültige BASE-SHA %q", baseSHA)
	}
	if !IsValidSHA40(headSHA) {
		return fmt.Errorf("ungültige HEAD-SHA %q", headSHA)
	}
	if _, err := runGit(ctx, repoDir, "merge-base", "--is-ancestor", baseSHA, headSHA); err != nil {
		return fmt.Errorf("Vorgängerprüfung fehlgeschlagen (%s ist kein Vorgänger von %s): %w", baseSHA, headSHA, err)
	}
	return nil
}

// CollectCommitCoverage führt den kanonischen Git-Coverage-Pass für BASE..HEAD aus.
func CollectCommitCoverage(ctx context.Context, repoDir, baseRef, headRef string) (*CommitCoverage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	cleanDir := filepath.Clean(strings.TrimSpace(repoDir))
	cleanBase, err := validateGitRef("BASE", baseRef)
	if err != nil {
		return nil, err
	}
	cleanHead, err := validateGitRef("HEAD", headRef)
	if err != nil {
		return nil, err
	}

	baseSHA, err := ResolveCommitSHA(ctx, cleanDir, cleanBase)
	if err != nil {
		return nil, err
	}
	headSHA, err := ResolveCommitSHA(ctx, cleanDir, cleanHead)
	if err != nil {
		return nil, err
	}
	if err := EnsureAncestor(ctx, cleanDir, baseSHA, headSHA); err != nil {
		return nil, err
	}
	extraCfgArgs, err := collectLocalConfigNeutralizationArgs(ctx, cleanDir)
	if err != nil {
		return nil, err
	}

	nameStatusRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, buildDiffArgs("--name-status", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	numstatRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, buildDiffArgs("--numstat", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	patchRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, buildDiffArgs(baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}

	manifest, err := parseNameStatusZ(nameStatusRaw)
	if err != nil {
		return nil, err
	}
	numstats, err := parseNumstatZ(numstatRaw)
	if err != nil {
		return nil, err
	}

	applyNumstatsToManifest(manifest, numstats)
	sortManifest(manifest)

	// Inhaltsbasierte Absicherung gegen .gitattributes-Umgehung (z. B. "*.go -diff" oder "binary"):
	// Meldet --numstat Binary=true für Dateien, deren BASE- und HEAD-Blobs tatsächlich Text sind,
	// werden Zähler und Patch für diese Pfade explizit via --text erzeugt.
	spoofedIndices, err := detectAttributeSpoofedTextEntries(ctx, cleanDir, extraCfgArgs, baseSHA, headSHA, manifest)
	if err != nil {
		return nil, err
	}
	if len(spoofedIndices) > 0 {
		if err := repairSpoofedTextStatsAndPatch(ctx, cleanDir, extraCfgArgs, baseSHA, headSHA, manifest, spoofedIndices, &patchRaw); err != nil {
			return nil, err
		}
	}

	bundles := DeriveBundles(manifest)

	patch := string(patchRaw)
	patchSum := sha256.Sum256(patchRaw)

	return &CommitCoverage{
		RepoDir:    cleanDir,
		BaseRef:    cleanBase,
		HeadRef:    cleanHead,
		BaseSHA:    baseSHA,
		HeadSHA:    headSHA,
		Manifest:   manifest,
		Bundles:    bundles,
		Patch:      patch,
		DiffBytes:  len(patchRaw),
		DiffSHA256: hex.EncodeToString(patchSum[:]),
	}, nil
}

func buildDiffArgs(extra ...string) []string {
	args := make([]string, 0, 1+len(canonicalDiffArgs)+len(extra))
	args = append(args, "diff")
	args = append(args, canonicalDiffArgs...)
	args = append(args, extra...)
	return args
}

func splitNulTokens(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSuffix(raw, []byte{0})
	if len(trimmed) == 0 {
		return nil
	}
	parts := bytes.Split(trimmed, []byte{0})
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = string(p)
	}
	return out
}

func parseNameStatusZ(raw []byte) ([]ManifestEntry, error) {
	tokens := splitNulTokens(raw)
	if len(tokens) == 0 {
		return nil, nil
	}
	var out []ManifestEntry
	for i := 0; i < len(tokens); {
		rawStatus := strings.TrimSpace(tokens[i])
		i++
		if rawStatus == "" {
			continue
		}
		code := rawStatus[:1]
		if code == "R" || code == "C" {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("unvollständiger --name-status-Eintrag für %q", rawStatus)
			}
			oldPath := normalizeRepoPath(tokens[i])
			newPath := normalizeRepoPath(tokens[i+1])
			i += 2
			out = append(out, ManifestEntry{
				Status:    code,
				RawStatus: rawStatus,
				Path:      newPath,
				OldPath:   oldPath,
				Bundle:    TopLevelBundle(newPath),
			})
			continue
		}
		if i >= len(tokens) {
			return nil, fmt.Errorf("unvollständiger --name-status-Eintrag für %q", rawStatus)
		}
		p := normalizeRepoPath(tokens[i])
		i++
		out = append(out, ManifestEntry{
			Status:    code,
			RawStatus: rawStatus,
			Path:      p,
			Bundle:    TopLevelBundle(p),
		})
	}
	return out, nil
}

type numstatEntry struct {
	Added   int
	Deleted int
	Binary  bool
}

func parseNumstatZ(raw []byte) (map[string]numstatEntry, error) {
	tokens := splitNulTokens(raw)
	out := make(map[string]numstatEntry)
	for i := 0; i < len(tokens); {
		tok := tokens[i]
		i++
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("ungültiger --numstat-Eintrag %q", tok)
		}
		entry := numstatEntry{}
		if parts[0] == "-" && parts[1] == "-" {
			entry.Binary = true
		} else {
			addVal, errAdd := strconv.Atoi(parts[0])
			delVal, errDel := strconv.Atoi(parts[1])
			if errAdd != nil || errDel != nil {
				return nil, fmt.Errorf("ungültige --numstat-Zähler in %q", tok)
			}
			entry.Added = addVal
			entry.Deleted = delVal
		}

		// Bei Umbenennungen/Kopien im -z-Format ist parts[2] leer, gefolgt von oldPath\0newPath\0.
		if parts[2] == "" {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("unvollständiger Rename-Eintrag in --numstat -z")
			}
			oldPath := normalizeRepoPath(tokens[i])
			newPath := normalizeRepoPath(tokens[i+1])
			i += 2
			if newPath != "" {
				out[newPath] = entry
			}
			if oldPath != "" {
				if _, exists := out[oldPath]; !exists {
					out[oldPath] = entry
				}
			}
			continue
		}

		p := normalizeRepoPath(parts[2])
		if p != "" {
			out[p] = entry
		}
	}
	return out, nil
}

func applyNumstatsToManifest(manifest []ManifestEntry, numstats map[string]numstatEntry) {
	for i := range manifest {
		if ns, ok := numstats[manifest[i].Path]; ok {
			manifest[i].Binary = ns.Binary
			manifest[i].Added = ns.Added
			manifest[i].Deleted = ns.Deleted
			continue
		}
		if manifest[i].OldPath != "" {
			if ns, ok := numstats[manifest[i].OldPath]; ok {
				manifest[i].Binary = ns.Binary
				manifest[i].Added = ns.Added
				manifest[i].Deleted = ns.Deleted
			}
		}
	}
}

func sortManifest(manifest []ManifestEntry) {
	slices.SortFunc(manifest, func(a, b ManifestEntry) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := cmp.Compare(a.OldPath, b.OldPath); c != 0 {
			return c
		}
		return cmp.Compare(a.Status, b.Status)
	})
}

// TopLevelBundle leitet den deterministischen Bundle-Namen aus dem Top-Level-Verzeichnis ab.
func TopLevelBundle(relPath string) string {
	norm := normalizeRepoPath(relPath)
	if norm == "" {
		return "."
	}
	if slash := strings.IndexByte(norm, '/'); slash > 0 {
		return norm[:slash]
	}
	return "."
}

// DeriveBundles gruppiert Manifesteinträge deterministisch nach Top-Level-Verzeichnissen.
func DeriveBundles(entries []ManifestEntry) []Bundle {
	if len(entries) == 0 {
		return nil
	}
	grouped := make(map[string]map[string]struct{})
	for _, entry := range entries {
		p := normalizeRepoPath(entry.Path)
		if p == "" {
			continue
		}
		bundleName := entry.Bundle
		if bundleName == "" {
			bundleName = TopLevelBundle(p)
		}
		set, ok := grouped[bundleName]
		if !ok {
			set = make(map[string]struct{})
			grouped[bundleName] = set
		}
		set[p] = struct{}{}
	}
	names := make([]string, 0, len(grouped))
	for name := range grouped {
		names = append(names, name)
	}
	slices.Sort(names)

	bundles := make([]Bundle, 0, len(names))
	for _, name := range names {
		files := make([]string, 0, len(grouped[name]))
		for f := range grouped[name] {
			files = append(files, f)
		}
		slices.Sort(files)
		bundles = append(bundles, Bundle{
			Name:  name,
			Files: files,
		})
	}
	return bundles
}

// isCommitBlobBinary prüft inhaltsbasiert (NUL-Byte in den ersten 8000 Bytes),
// ob der Git-Eintrag unter commitSHA:repoPath ein regulärer binärer Blob ist.
// Nicht-Blob-Einträge (z. B. Symlinks 120000 oder Submodul-Gitlinks 160000) liefern
// found=true, isRegularBlob=false. Fehlt der Eintrag im Commit, ist found=false.
func isCommitBlobBinary(ctx context.Context, repoDir string, extraCfgArgs []string, commitSHA, repoPath string) (isBinary bool, isRegularBlob bool, found bool, err error) {
	treeRaw, err := runGitRaw(ctx, repoDir, extraCfgArgs, "--literal-pathspecs", "ls-tree", "-z", "-r", commitSHA, "--", repoPath)
	if err != nil {
		return false, false, false, err
	}
	for _, tok := range splitNulTokens(treeRaw) {
		meta, entryPath, ok := strings.Cut(tok, "\t")
		if !ok || normalizeRepoPath(entryPath) != repoPath {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			return false, false, false, fmt.Errorf("unvollständige ls-tree-Metadaten für %q", repoPath)
		}
		mode, objType, blobSHA := fields[0], fields[1], fields[2]
		if objType != "blob" || (mode != "100644" && mode != "100755") {
			return false, false, true, nil
		}
		blobData, err := runGitRaw(ctx, repoDir, extraCfgArgs, "cat-file", "blob", blobSHA)
		if err != nil {
			return false, false, true, err
		}
		return isBinaryContent(blobData), true, true, nil
	}
	return false, false, false, nil
}

func detectAttributeSpoofedTextEntries(
	ctx context.Context,
	repoDir string,
	extraCfgArgs []string,
	baseSHA, headSHA string,
	manifest []ManifestEntry,
) ([]int, error) {
	var spoofed []int
	for i, entry := range manifest {
		if !entry.Binary {
			continue
		}
		checkedBlob := false
		actuallyBinary := false
		foundAny := false

		if entry.Status != "D" {
			bin, isBlob, found, err := isCommitBlobBinary(ctx, repoDir, extraCfgArgs, headSHA, entry.Path)
			if err != nil {
				return nil, err
			}
			if found {
				foundAny = true
			}
			if isBlob {
				checkedBlob = true
				if bin {
					actuallyBinary = true
				}
			}
		}
		if !actuallyBinary && entry.Status != "A" {
			basePath := entry.Path
			if entry.OldPath != "" {
				basePath = entry.OldPath
			}
			bin, isBlob, found, err := isCommitBlobBinary(ctx, repoDir, extraCfgArgs, baseSHA, basePath)
			if err != nil {
				return nil, err
			}
			if found {
				foundAny = true
			}
			if isBlob {
				checkedBlob = true
				if bin {
					actuallyBinary = true
				}
			}
		}

		if !foundAny {
			return nil, fmt.Errorf("Binär-Eintrag %q (Status %q) weder als Blob noch als Symlink/Gitlink in BASE/HEAD gefunden", entry.Path, entry.Status)
		}
		if checkedBlob && !actuallyBinary {
			spoofed = append(spoofed, i)
		}
	}
	return spoofed, nil
}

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

func ensureGitWorkTree(ctx context.Context, repoDir string) error {
	out, err := runGit(ctx, repoDir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return fmt.Errorf("kein gültiger Git-Arbeitsbaum unter %q: %w", repoDir, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("Verzeichnis %q liegt nicht innerhalb eines Git-Arbeitsbaums", repoDir)
	}
	return nil
}

func resolveOptionalHeadSHA(ctx context.Context, repoDir string) (string, error) {
	out, err := runGit(ctx, repoDir, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err == nil {
		sha := strings.ToLower(strings.TrimSpace(string(out)))
		if !IsValidSHA40(sha) {
			return "", fmt.Errorf("aufgelöste HEAD-SHA %q ist keine 40-stellige Hex-SHA", sha)
		}
		return sha, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	var headErr *gitExecError
	if !errors.As(err, &headErr) || headErr.exitCode != 1 {
		return "", fmt.Errorf("HEAD nicht auflösbar: %w", err)
	}

	// Unborn HEAD gezielt erkennen: HEAD muss eine symbolische Ref sein, deren Ziel-Ref noch nicht existiert.
	symOut, symErr := runGit(ctx, repoDir, "symbolic-ref", "-q", "HEAD")
	if symErr != nil {
		return "", fmt.Errorf("HEAD verweist weder auf einen gültigen Commit noch auf einen Unborn-Branch: %w", err)
	}
	targetRef := strings.TrimSpace(string(symOut))
	if targetRef == "" {
		return "", fmt.Errorf("HEAD konnte nicht aufgelöst werden: %w", err)
	}
	_, refErr := runGit(ctx, repoDir, "show-ref", "--verify", "-q", targetRef)
	if refErr == nil {
		return "", fmt.Errorf("HEAD-Ref %q existiert, verweist aber nicht auf einen gültigen Commit: %w", targetRef, err)
	}
	var refExecErr *gitExecError
	if !errors.As(refErr, &refExecErr) || refExecErr.exitCode != 1 {
		return "", fmt.Errorf("Prüfung der HEAD-Ref %q fehlgeschlagen: %w", targetRef, refErr)
	}
	return "", nil
}

type headTreeEntry struct {
	Mode string
	Type string
	SHA  string
	Size int64
}

func loadHeadTree(ctx context.Context, repoDir string, extraCfgArgs []string, headSHA string) (map[string]headTreeEntry, error) {
	raw, err := runGitRaw(ctx, repoDir, extraCfgArgs, "ls-tree", "-z", "-r", "-l", headSHA, "--")
	if err != nil {
		return nil, err
	}
	out := make(map[string]headTreeEntry)
	for _, tok := range splitNulTokens(raw) {
		meta, p, ok := strings.Cut(tok, "\t")
		if !ok {
			return nil, fmt.Errorf("unerwartetes ls-tree-Format: %q", tok)
		}
		fields := strings.Fields(meta)
		if len(fields) < 4 {
			return nil, fmt.Errorf("unvollständige ls-tree-Metadaten: %q", tok)
		}
		var size int64
		if fields[1] == "blob" && fields[3] != "-" {
			parsedSize, sizeErr := strconv.ParseInt(fields[3], 10, 64)
			if sizeErr != nil {
				return nil, fmt.Errorf("ungültige ls-tree-Größe für %q: %w", p, sizeErr)
			}
			size = parsedSize
		}
		normPath := normalizeRepoPath(p)
		if normPath != "" {
			out[normPath] = headTreeEntry{
				Mode: fields[0],
				Type: fields[1],
				SHA:  strings.ToLower(fields[2]),
				Size: size,
			}
		}
	}
	return out, nil
}

type conversionAttrMode uint8

const (
	attrConvNone conversionAttrMode = iota
	attrConvSizeCheck
	attrConvForceRead
)

// collectConversionAttributedPaths ermittelt über git check-attr (inkl. in-tree
// .gitattributes und .git/info/attributes), welche unveränderten Pfade
// Checkin-Konvertierungsattribute tragen (text, eol, crlf, ident,
// working-tree-encoding), bei denen die Arbeitsbaum-Bytes vom HEAD-Blob
// abweichen können.
func collectConversionAttributedPaths(
	ctx context.Context,
	repoDir string,
	extraCfgArgs []string,
	paths []string,
) (map[string]conversionAttrMode, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	var stdinBuf bytes.Buffer
	for _, p := range paths {
		stdinBuf.WriteString(p)
		stdinBuf.WriteByte(0)
	}
	raw, err := runGitRawWithStdin(
		ctx,
		repoDir,
		extraCfgArgs,
		stdinBuf.Bytes(),
		"--literal-pathspecs",
		"check-attr",
		"-z",
		"--stdin",
		"text",
		"eol",
		"crlf",
		"ident",
		"working-tree-encoding",
	)
	if err != nil {
		return nil, err
	}
	tokens := splitNulTokens(raw)
	if len(tokens)%3 != 0 {
		return nil, fmt.Errorf("unerwartetes git check-attr -z Format (%d Tokens)", len(tokens))
	}
	out := make(map[string]conversionAttrMode)
	for i := 0; i < len(tokens); i += 3 {
		p := normalizeRepoPath(tokens[i])
		attr := tokens[i+1]
		val := tokens[i+2]
		if p == "" || val == "unspecified" || val == "unset" {
			continue
		}
		switch attr {
		case "ident", "working-tree-encoding":
			out[p] = attrConvForceRead
		case "text", "eol", "crlf":
			if out[p] < attrConvSizeCheck {
				out[p] = attrConvSizeCheck
			}
		}
	}
	return out, nil
}

func gitBlobSHA1Hex(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// CreateWorkingTreeSnapshot erzeugt einen eingefrorenen SHA-256-Snapshot regulärer Dateien
// im Arbeitsbaum (inkl. nicht-ignorierter untracked Dateien, Löschungen und Dateimodi,
// ohne Symlink-Verfolgung) unter Ausschluss von .git/**, .s0lite/** und excludeGlobs
// sowie Durchsetzung der Standard-Budgets (DefaultMaxFilesScanned, DefaultMaxReadBytesTotal).
func CreateWorkingTreeSnapshot(ctx context.Context, repoDir string, excludeGlobs []string) (*WorkingTreeSnapshot, error) {
	return CreateWorkingTreeSnapshotWithOptions(ctx, repoDir, SnapshotOptions{
		ExcludeGlobs: excludeGlobs,
	})
}

// CreateWorkingTreeSnapshotWithOptions erzeugt einen eingefrorenen SHA-256-Snapshot
// regulärer Dateien im Arbeitsbaum unter Berücksichtigung von .gitignore,
// Ausschlussmustern und fail-closed Budgetgrenzen (MaxFilesScanned, MaxReadBytesTotal).
// Unveränderte getrackte Dateien werden ohne Disk-Read über ihre HEAD-Blob-SHA
// eingefroren; für Pfade mit .gitattributes-Konvertierungsattributen (ident,
// working-tree-encoding sowie text/eol/crlf bei abweichender Disk-Größe) wird
// der bytegenaue Disk-Read erzwungen.
func CreateWorkingTreeSnapshotWithOptions(ctx context.Context, repoDir string, opts SnapshotOptions) (*WorkingTreeSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	cleanDir := filepath.Clean(repoDir)

	if opts.MaxFilesScanned < 0 {
		return nil, fmt.Errorf("maxFilesScanned darf nicht negativ sein (bekam %d)", opts.MaxFilesScanned)
	}
	if opts.MaxReadBytesTotal < 0 {
		return nil, fmt.Errorf("maxReadBytesTotal darf nicht negativ sein (bekam %d)", opts.MaxReadBytesTotal)
	}
	maxFilesScanned := opts.MaxFilesScanned
	if maxFilesScanned == 0 {
		maxFilesScanned = DefaultMaxFilesScanned
	}
	maxReadBytesTotal := opts.MaxReadBytesTotal
	if maxReadBytesTotal == 0 {
		maxReadBytesTotal = DefaultMaxReadBytesTotal
	}

	for idx, pat := range opts.ExcludeGlobs {
		if err := ValidateGlob(pat); err != nil {
			return nil, fmt.Errorf("excludeGlobs[%d]: ungültiges Glob-Muster %q: %w", idx, pat, err)
		}
	}

	if err := ensureGitWorkTree(ctx, cleanDir); err != nil {
		return nil, err
	}
	extraCfgArgs, err := collectLocalConfigNeutralizationArgs(ctx, cleanDir)
	if err != nil {
		return nil, err
	}
	headSHA, err := resolveOptionalHeadSHA(ctx, cleanDir)
	if err != nil {
		return nil, err
	}

	var (
		statusByPath   = make(map[string]ManifestEntry)
		numstatByPath  = make(map[string]numstatEntry)
		trackedPaths   = make(map[string]struct{})
		flaggedTracked = make(map[string]struct{})
		untrackedPaths = make(map[string]struct{})
		deletedSet     = make(map[string]struct{})
	)

	if headSHA != "" {
		nsRaw, nsErr := runGitRaw(ctx, cleanDir, extraCfgArgs, buildDiffArgs("--name-status", "-z", headSHA, "--")...)
		if nsErr != nil {
			return nil, nsErr
		}
		entries, parseErr := parseNameStatusZ(nsRaw)
		if parseErr != nil {
			return nil, parseErr
		}
		numRaw, numErr := runGitRaw(ctx, cleanDir, extraCfgArgs, buildDiffArgs("--numstat", "-z", headSHA, "--")...)
		if numErr != nil {
			return nil, numErr
		}
		numstats, numParseErr := parseNumstatZ(numRaw)
		if numParseErr != nil {
			return nil, numParseErr
		}
		numstatByPath = numstats
		for _, e := range entries {
			if e.Status == "D" {
				if !isSnapshotExcluded(e.Path, opts.ExcludeGlobs) {
					deletedSet[e.Path] = struct{}{}
				}
				continue
			}
			if e.Status == "R" && e.OldPath != "" && e.OldPath != e.Path {
				if !isSnapshotExcluded(e.OldPath, opts.ExcludeGlobs) {
					deletedSet[e.OldPath] = struct{}{}
				}
			}
			statusByPath[e.Path] = e
		}
	}

	lsRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, "ls-files", "-v", "-z", "--")
	if err != nil {
		return nil, err
	}
	for _, tok := range splitNulTokens(lsRaw) {
		if len(tok) < 3 || tok[1] != ' ' {
			return nil, fmt.Errorf("unerwartetes git ls-files -v Format: %q", tok)
		}
		tag := tok[0]
		p := normalizeRepoPath(tok[2:])
		if p == "" {
			continue
		}
		trackedPaths[p] = struct{}{}
		if tag == 'S' || (tag >= 'a' && tag <= 'z') {
			flaggedTracked[p] = struct{}{}
		}
	}

	delRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, "ls-files", "--deleted", "-z", "--")
	if err != nil {
		return nil, err
	}
	for _, tok := range splitNulTokens(delRaw) {
		p := normalizeRepoPath(tok)
		if p != "" && !isSnapshotExcluded(p, opts.ExcludeGlobs) {
			deletedSet[p] = struct{}{}
		}
	}

	othersRaw, err := runGitRaw(ctx, cleanDir, extraCfgArgs, "ls-files", "-z", "--others", "--exclude-standard", "--")
	if err != nil {
		return nil, err
	}
	for _, tok := range splitNulTokens(othersRaw) {
		if strings.HasSuffix(tok, "/") {
			continue
		}
		p := normalizeRepoPath(tok)
		if p != "" {
			untrackedPaths[p] = struct{}{}
		}
	}

	var headTree map[string]headTreeEntry
	if headSHA != "" {
		headTree, err = loadHeadTree(ctx, cleanDir, extraCfgArgs, headSHA)
		if err != nil {
			return nil, err
		}
	}

	candidateSet := make(map[string]struct{}, len(trackedPaths)+len(untrackedPaths))
	for p := range trackedPaths {
		candidateSet[p] = struct{}{}
	}
	for p := range untrackedPaths {
		candidateSet[p] = struct{}{}
	}
	candidates := make([]string, 0, len(candidateSet))
	for p := range candidateSet {
		candidates = append(candidates, p)
	}
	slices.Sort(candidates)

	var conversionAttrs map[string]conversionAttrMode
	if headSHA != "" {
		fastPathCandidates := make([]string, 0, len(candidates))
		for _, relSlash := range candidates {
			if isReservedSnapshotDir(relSlash) || MatchAnyGlob(opts.ExcludeGlobs, relSlash) {
				continue
			}
			_, isUntracked := untrackedPaths[relSlash]
			_, isChanged := statusByPath[relSlash]
			_, isFlagged := flaggedTracked[relSlash]
			_, isDeleted := deletedSet[relSlash]
			if !isUntracked && !isChanged && !isFlagged && !isDeleted {
				if headEntry, inHead := headTree[relSlash]; inHead && headEntry.Type == "blob" && (headEntry.Mode == "100644" || headEntry.Mode == "100755") {
					fastPathCandidates = append(fastPathCandidates, relSlash)
				}
			}
		}
		if len(fastPathCandidates) > 0 {
			conversionAttrs, err = collectConversionAttributedPaths(ctx, cleanDir, extraCfgArgs, fastPathCandidates)
			if err != nil {
				return nil, err
			}
		}
	}

	var (
		files           []SnapshotFile
		skippedSymlinks []string
		excluded        []string
		scannedFiles    int
		totalReadBytes  int64
	)

	for _, relSlash := range candidates {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if isReservedSnapshotDir(relSlash) {
			continue
		}
		if MatchAnyGlob(opts.ExcludeGlobs, relSlash) {
			excluded = append(excluded, relSlash)
			continue
		}

		_, isUntracked := untrackedPaths[relSlash]
		_, isChanged := statusByPath[relSlash]
		_, isFlagged := flaggedTracked[relSlash]
		_, isDeleted := deletedSet[relSlash]
		if headSHA != "" && !isUntracked && !isChanged && !isFlagged && !isDeleted {
			if headEntry, inHead := headTree[relSlash]; inHead {
				if headEntry.Type == "blob" && headEntry.Mode == "120000" {
					skippedSymlinks = append(skippedSymlinks, relSlash)
					continue
				}
				if headEntry.Type != "blob" || (headEntry.Mode != "100644" && headEntry.Mode != "100755") {
					continue
				}
				canFreezeFromHead := true
				switch conversionAttrs[relSlash] {
				case attrConvForceRead:
					canFreezeFromHead = false
				case attrConvSizeCheck:
					fullPath := filepath.Join(cleanDir, filepath.FromSlash(relSlash))
					linfo, lerr := os.Lstat(fullPath)
					if lerr != nil || !linfo.Mode().IsRegular() || linfo.Size() != headEntry.Size {
						canFreezeFromHead = false
					}
				}
				if canFreezeFromHead {
					var mode os.FileMode = 0o644
					if headEntry.Mode == "100755" {
						mode = 0o755
					}
					files = append(files, SnapshotFile{
						Path:    relSlash,
						Status:  "unmodified",
						Mode:    mode,
						Size:    headEntry.Size,
						BlobSHA: headEntry.SHA,
						Bundle:  TopLevelBundle(relSlash),
					})
					continue
				}
			}
		}

		fullPath := filepath.Join(cleanDir, filepath.FromSlash(relSlash))
		linfo, lerr := os.Lstat(fullPath)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				if _, isTracked := trackedPaths[relSlash]; isTracked {
					deletedSet[relSlash] = struct{}{}
				}
				continue
			}
			return nil, lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			skippedSymlinks = append(skippedSymlinks, relSlash)
			continue
		}
		if !linfo.Mode().IsRegular() {
			continue
		}

		scannedFiles++
		if scannedFiles+len(deletedSet) > maxFilesScanned {
			return nil, fmt.Errorf("Working-Tree-Snapshot überschreitet maxFilesScanned-Budget (%d Dateien)", maxFilesScanned)
		}
		remainingBytes := int64(maxReadBytesTotal) - totalReadBytes
		if linfo.Size() > remainingBytes {
			return nil, fmt.Errorf("Working-Tree-Snapshot überschreitet maxReadBytesTotal-Budget (%d Bytes) bei %q", maxReadBytesTotal, relSlash)
		}

		content, mode, readErr := readRegularFileNoFollow(fullPath, linfo, remainingBytes)
		if readErr != nil {
			if errors.Is(readErr, errNotRegularOrSymlink) {
				skippedSymlinks = append(skippedSymlinks, relSlash)
				continue
			}
			if errors.Is(readErr, errSnapshotReadBudgetExceeded) {
				return nil, fmt.Errorf("Working-Tree-Snapshot überschreitet maxReadBytesTotal-Budget (%d Bytes) bei %q", maxReadBytesTotal, relSlash)
			}
			return nil, readErr
		}
		totalReadBytes += int64(len(content))

		// assume-unchanged / skip-worktree über Hash- und Modus-Abgleich gegen HEAD absichern.
		if headSHA != "" {
			if _, isFlagged := flaggedTracked[relSlash]; isFlagged {
				if _, alreadyChanged := statusByPath[relSlash]; !alreadyChanged {
					diskGitMode := "100644"
					if mode&0o111 != 0 {
						diskGitMode = "100755"
					}
					headEntry, inHead := headTree[relSlash]
					if !inHead {
						statusByPath[relSlash] = ManifestEntry{
							Status:    "A",
							RawStatus: "A",
							Path:      relSlash,
							Bundle:    TopLevelBundle(relSlash),
						}
					} else if headEntry.Type == "blob" && (headEntry.SHA != gitBlobSHA1Hex(content) || headEntry.Mode != diskGitMode) {
						statusByPath[relSlash] = ManifestEntry{
							Status:    "M",
							RawStatus: "M",
							Path:      relSlash,
							Bundle:    TopLevelBundle(relSlash),
						}
					}
				}
			}
		}

		sum := sha256.Sum256(content)
		fileStatus := classifyWorkingTreeFileStatus(relSlash, statusByPath, trackedPaths, headSHA)
		isBin := isBinaryContent(content)
		if !isBin && headSHA != "" {
			if ns, ok := numstatByPath[relSlash]; ok && ns.Binary {
				headPath := relSlash
				if st, hasSt := statusByPath[relSlash]; hasSt && st.OldPath != "" {
					headPath = st.OldPath
				}
				headBin, isBlob, _, binErr := isCommitBlobBinary(ctx, cleanDir, extraCfgArgs, headSHA, headPath)
				if binErr != nil {
					return nil, binErr
				}
				if isBlob && headBin {
					isBin = true
				}
			}
		}

		files = append(files, SnapshotFile{
			Path:    relSlash,
			Status:  fileStatus,
			Mode:    mode,
			Size:    int64(len(content)),
			SHA256:  hex.EncodeToString(sum[:]),
			Content: content,
			Binary:  isBin,
			Bundle:  TopLevelBundle(relSlash),
		})
	}

	if scannedFiles+len(deletedSet) > maxFilesScanned {
		return nil, fmt.Errorf("Working-Tree-Snapshot überschreitet maxFilesScanned-Budget (%d Dateien)", maxFilesScanned)
	}

	slices.SortFunc(files, func(a, b SnapshotFile) int {
		return cmp.Compare(a.Path, b.Path)
	})
	slices.Sort(skippedSymlinks)
	slices.Sort(excluded)

	deleted := make([]string, 0, len(deletedSet))
	for p := range deletedSet {
		deleted = append(deleted, p)
	}
	slices.Sort(deleted)

	manifest := buildWorkingTreeManifest(files, deleted, statusByPath, numstatByPath)
	sortManifest(manifest)
	bundles := DeriveBundles(manifest)
	snapSHA := computeSnapshotSHA256(files, deleted)

	return &WorkingTreeSnapshot{
		RepoDir:         cleanDir,
		SnapshotMode:    SnapshotModeWorkingTree,
		HeadSHA:         headSHA,
		Files:           files,
		Deleted:         deleted,
		Manifest:        manifest,
		Bundles:         bundles,
		SkippedSymlinks: skippedSymlinks,
		Excluded:        excluded,
		SnapshotSHA256:  snapSHA,
		CreatedAt:       time.Now().UTC(),
	}, nil
}

var (
	errNotRegularOrSymlink        = errors.New("kein regulärer Dateityp oder Symlink")
	errSnapshotReadBudgetExceeded = errors.New("maxReadBytesTotal-Budget überschritten")
)

func readRegularFileNoFollow(fullPath string, expectedLstat os.FileInfo, maxBytes int64) ([]byte, os.FileMode, error) {
	f, err := os.OpenFile(fullPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, errNotRegularOrSymlink
		}
		return nil, 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(expectedLstat, info) {
		return nil, 0, errNotRegularOrSymlink
	}
	if maxBytes >= 0 && info.Size() > maxBytes {
		return nil, 0, errSnapshotReadBudgetExceeded
	}
	var r io.Reader = f
	if maxBytes >= 0 {
		r = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, err
	}
	if maxBytes >= 0 && int64(len(data)) > maxBytes {
		return nil, 0, errSnapshotReadBudgetExceeded
	}
	return data, info.Mode().Perm(), nil
}

// isReservedSnapshotDir schließt .git und .s0lite auf jeder Pfadtiefe (inkl. Submodule/Sub-Repos) aus.
func isReservedSnapshotDir(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == ".git" || seg == ".s0lite" {
			return true
		}
	}
	return false
}

func isSnapshotExcluded(relSlash string, excludeGlobs []string) bool {
	if isReservedSnapshotDir(relSlash) {
		return true
	}
	return MatchAnyGlob(excludeGlobs, relSlash)
}

func classifyWorkingTreeFileStatus(relSlash string, statusByPath map[string]ManifestEntry, trackedPaths map[string]struct{}, headSHA string) string {
	if entry, ok := statusByPath[relSlash]; ok {
		switch entry.Status {
		case "A":
			return "added"
		case "R", "C":
			return "modified"
		case "M", "T":
			return "modified"
		default:
			return strings.ToLower(entry.Status)
		}
	}
	if _, tracked := trackedPaths[relSlash]; tracked {
		if headSHA == "" {
			return "added"
		}
		return "unmodified"
	}
	return "untracked"
}

func buildWorkingTreeManifest(
	files []SnapshotFile,
	deleted []string,
	statusByPath map[string]ManifestEntry,
	numstatByPath map[string]numstatEntry,
) []ManifestEntry {
	var manifest []ManifestEntry
	for _, f := range files {
		if f.Status == "unmodified" {
			continue
		}
		code := "A"
		rawStatus := ""
		oldPath := ""
		if entry, ok := statusByPath[f.Path]; ok {
			code = entry.Status
			rawStatus = entry.RawStatus
			oldPath = entry.OldPath
		} else if f.Status == "untracked" {
			code = "?"
			rawStatus = "untracked"
		}
		ns := numstatByPath[f.Path]
		manifest = append(manifest, ManifestEntry{
			Status:    code,
			RawStatus: rawStatus,
			Path:      f.Path,
			OldPath:   oldPath,
			Binary:    f.Binary,
			Added:     ns.Added,
			Deleted:   ns.Deleted,
			Bundle:    f.Bundle,
		})
	}
	for _, delPath := range deleted {
		ns := numstatByPath[delPath]
		manifest = append(manifest, ManifestEntry{
			Status:  "D",
			Path:    delPath,
			Binary:  ns.Binary,
			Added:   ns.Added,
			Deleted: ns.Deleted,
			Bundle:  TopLevelBundle(delPath),
		})
	}
	return manifest
}

func isBinaryContent(data []byte) bool {
	limit := min(len(data), 8000)
	return bytes.IndexByte(data[:limit], 0) >= 0
}

func computeSnapshotSHA256(files []SnapshotFile, deleted []string) string {
	h := sha256.New()
	for _, f := range files {
		if f.SHA256 != "" {
			_, _ = fmt.Fprintf(h, "F\x00%s\x00%04o\x00%s\n", f.Path, f.Mode, f.SHA256)
			continue
		}
		_, _ = fmt.Fprintf(h, "B\x00%s\x00%04o\x00%s\n", f.Path, f.Mode, f.BlobSHA)
	}
	for _, p := range deleted {
		_, _ = fmt.Fprintf(h, "D\x00%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

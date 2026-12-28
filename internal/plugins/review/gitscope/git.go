package gitscope

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	target := NormalizeRepoPath(relPath)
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

func RunGitRaw(ctx context.Context, repoDir string, extraConfigArgs []string, args ...string) ([]byte, error) {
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
	cfgArgs := CanonicalGitConfigArgs()
	fullArgs := make([]string, 0, len(cfgArgs)+len(extraConfigArgs)+len(args))
	fullArgs = append(fullArgs, cfgArgs...)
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
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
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

func RunGit(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	return RunGitRaw(ctx, repoDir, nil, args...)
}

// CollectLocalConfigNeutralizationArgs liest lokal konfigurierte Filter- und
// Diff-Treiber aus allen aktiven Repo-Scopes (inkl. [include]/[includeIf] und
// .git/config.worktree, ohne System-/Global-Config durch GitEnv) und erzeugt
// -c-Overrides, um deren Ausführung zuverlässig zu neutralisieren.
func CollectLocalConfigNeutralizationArgs(ctx context.Context, repoDir string) ([]string, error) {
	out, err := RunGitRaw(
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

	tokens := SplitNulTokens(out)
	if len(tokens) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tokens))
	var extra []string
	for _, tok := range tokens {
		key := tok
		if before, _, ok := strings.Cut(tok, "\n"); ok {
			key = before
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

func ValidateGitRef(label, ref string) (string, error) {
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
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ResolveCommitSHA löst ref in repoDir zu einer vollständigen 40-stelligen Commit-SHA auf.
func ResolveCommitSHA(ctx context.Context, repoDir, ref string) (string, error) {
	cleanRef, err := ValidateGitRef("Git-Ref", ref)
	if err != nil {
		return "", err
	}
	out, err := RunGit(ctx, repoDir, "rev-parse", "--verify", cleanRef+"^{commit}")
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
	if _, err := RunGit(ctx, repoDir, "merge-base", "--is-ancestor", baseSHA, headSHA); err != nil {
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
	cleanBase, err := ValidateGitRef("BASE", baseRef)
	if err != nil {
		return nil, err
	}
	cleanHead, err := ValidateGitRef("HEAD", headRef)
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
	extraCfgArgs, err := CollectLocalConfigNeutralizationArgs(ctx, cleanDir)
	if err != nil {
		return nil, err
	}

	nameStatusRaw, err := RunGitRaw(ctx, cleanDir, extraCfgArgs, BuildDiffArgs("--name-status", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	numstatRaw, err := RunGitRaw(ctx, cleanDir, extraCfgArgs, BuildDiffArgs("--numstat", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	patchRaw, err := RunGitRaw(ctx, cleanDir, extraCfgArgs, BuildDiffArgs(baseSHA, headSHA, "--")...)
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

func BuildDiffArgs(extra ...string) []string {
	diffArgs := CanonicalDiffArgs()
	args := make([]string, 0, 1+len(diffArgs)+len(extra))
	args = append(args, "diff")
	args = append(args, diffArgs...)
	args = append(args, extra...)
	return args
}

func SplitNulTokens(raw []byte) []string {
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
	tokens := SplitNulTokens(raw)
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
			oldPath := NormalizeRepoPath(tokens[i])
			newPath := NormalizeRepoPath(tokens[i+1])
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
		p := NormalizeRepoPath(tokens[i])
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
	tokens := SplitNulTokens(raw)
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
				return nil, errors.New("unvollständiger Rename-Eintrag in --numstat -z")
			}
			oldPath := NormalizeRepoPath(tokens[i])
			newPath := NormalizeRepoPath(tokens[i+1])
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

		p := NormalizeRepoPath(parts[2])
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
	norm := NormalizeRepoPath(relPath)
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
		p := NormalizeRepoPath(entry.Path)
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
	treeRaw, err := RunGitRaw(ctx, repoDir, extraCfgArgs, "--literal-pathspecs", "ls-tree", "-z", "-r", commitSHA, "--", repoPath)
	if err != nil {
		return false, false, false, err
	}
	for _, tok := range SplitNulTokens(treeRaw) {
		meta, entryPath, ok := strings.Cut(tok, "\t")
		if !ok || NormalizeRepoPath(entryPath) != repoPath {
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
		blobData, err := RunGitRaw(ctx, repoDir, extraCfgArgs, "cat-file", "blob", blobSHA)
		if err != nil {
			return false, false, true, err
		}
		return IsBinaryContent(blobData), true, true, nil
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

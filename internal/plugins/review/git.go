package review

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	"-c", "core.autocrlf=false",
	"-c", "core.quotePath=false",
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
type SnapshotFile struct {
	Path    string      `json:"path"`
	Status  string      `json:"status"`
	Mode    os.FileMode `json:"mode"`
	Size    int64       `json:"size"`
	SHA256  string      `json:"sha256"`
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

// File liefert die eingefrorene Datei zu relPath aus dem Snapshot ohne erneuten Plattenzugriff.
func (s *WorkingTreeSnapshot) File(relPath string) (SnapshotFile, bool) {
	if s == nil {
		return SnapshotFile{}, false
	}
	target := normalizeSlashPath(relPath)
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

func runGit(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cleanDir := strings.TrimSpace(repoDir)
	if cleanDir == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	fullArgs := make([]string, 0, len(canonicalGitConfigArgs)+len(args))
	fullArgs = append(fullArgs, canonicalGitConfigArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = cleanDir
	cmd.Env = GitEnv()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			return nil, fmt.Errorf("git %s fehlgeschlagen: %w", strings.Join(args, " "), err)
		}
		return nil, fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(args, " "), err, errMsg)
	}
	return stdout.Bytes(), nil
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

	nameStatusRaw, err := runGit(ctx, cleanDir, buildDiffArgs("--name-status", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	numstatRaw, err := runGit(ctx, cleanDir, buildDiffArgs("--numstat", "-z", baseSHA, headSHA, "--")...)
	if err != nil {
		return nil, err
	}
	patchRaw, err := runGit(ctx, cleanDir, buildDiffArgs(baseSHA, headSHA, "--")...)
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
			oldPath := normalizeSlashPath(tokens[i])
			newPath := normalizeSlashPath(tokens[i+1])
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
		p := normalizeSlashPath(tokens[i])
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
			oldPath := normalizeSlashPath(tokens[i])
			newPath := normalizeSlashPath(tokens[i+1])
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

		p := normalizeSlashPath(parts[2])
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
	norm := normalizeSlashPath(relPath)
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
		p := normalizeSlashPath(entry.Path)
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

// CreateWorkingTreeSnapshot erzeugt einen eingefrorenen SHA-256-Snapshot regulärer Dateien
// im Arbeitsbaum (inkl. untracked, Löschungen und Dateimodi, ohne Symlink-Verfolgung)
// unter Ausschluss von .git/**, .s0lite/** und excludeGlobs.
func CreateWorkingTreeSnapshot(ctx context.Context, repoDir string, excludeGlobs []string) (*WorkingTreeSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	cleanDir := filepath.Clean(repoDir)

	for idx, pat := range excludeGlobs {
		if err := ValidateGlob(pat); err != nil {
			return nil, fmt.Errorf("excludeGlobs[%d]: ungültiges Glob-Muster %q: %w", idx, pat, err)
		}
	}

	var (
		headSHA       string
		statusByPath  = make(map[string]ManifestEntry)
		numstatByPath = make(map[string]numstatEntry)
		trackedPaths  = make(map[string]struct{})
		deletedSet    = make(map[string]struct{})
	)

	if sha, err := ResolveCommitSHA(ctx, cleanDir, "HEAD"); err == nil {
		headSHA = sha
		nsRaw, nsErr := runGit(ctx, cleanDir, buildDiffArgs("--name-status", "-z", headSHA, "--")...)
		if nsErr != nil {
			return nil, nsErr
		}
		entries, parseErr := parseNameStatusZ(nsRaw)
		if parseErr != nil {
			return nil, parseErr
		}
		numRaw, numErr := runGit(ctx, cleanDir, buildDiffArgs("--numstat", "-z", headSHA, "--")...)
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
				if !isSnapshotExcluded(e.Path, excludeGlobs) {
					deletedSet[e.Path] = struct{}{}
				}
				continue
			}
			if e.Status == "R" && e.OldPath != "" && e.OldPath != e.Path {
				if !isSnapshotExcluded(e.OldPath, excludeGlobs) {
					deletedSet[e.OldPath] = struct{}{}
				}
			}
			statusByPath[e.Path] = e
		}
	}

	if lsRaw, lsErr := runGit(ctx, cleanDir, "ls-files", "-z", "--"); lsErr == nil {
		for _, tok := range splitNulTokens(lsRaw) {
			if p := normalizeSlashPath(tok); p != "" {
				trackedPaths[p] = struct{}{}
			}
		}
	}
	if delRaw, delErr := runGit(ctx, cleanDir, "ls-files", "--deleted", "-z", "--"); delErr == nil {
		for _, tok := range splitNulTokens(delRaw) {
			p := normalizeSlashPath(tok)
			if p != "" && !isSnapshotExcluded(p, excludeGlobs) {
				deletedSet[p] = struct{}{}
			}
		}
	}

	var (
		files           []SnapshotFile
		skippedSymlinks []string
		excluded        []string
	)

	walkErr := filepath.WalkDir(cleanDir, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if fullPath == cleanDir {
			return nil
		}

		rel, relErr := filepath.Rel(cleanDir, fullPath)
		if relErr != nil {
			return relErr
		}
		relSlash := normalizeSlashPath(rel)
		if relSlash == "" {
			return nil
		}

		if isReservedSnapshotDir(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.Type()&os.ModeSymlink != 0 {
			skippedSymlinks = append(skippedSymlinks, relSlash)
			return nil
		}

		if d.IsDir() {
			if shouldSkipDirByExclude(relSlash, excludeGlobs) {
				excluded = append(excluded, relSlash)
				return filepath.SkipDir
			}
			return nil
		}

		if isSnapshotExcluded(relSlash, excludeGlobs) {
			excluded = append(excluded, relSlash)
			return nil
		}

		linfo, lerr := os.Lstat(fullPath)
		if lerr != nil {
			return lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			skippedSymlinks = append(skippedSymlinks, relSlash)
			return nil
		}
		if !linfo.Mode().IsRegular() {
			return nil
		}

		content, mode, readErr := readRegularFileNoFollow(fullPath, linfo)
		if readErr != nil {
			if errors.Is(readErr, errNotRegularOrSymlink) {
				skippedSymlinks = append(skippedSymlinks, relSlash)
				return nil
			}
			return readErr
		}

		sum := sha256.Sum256(content)
		fileStatus := classifyWorkingTreeFileStatus(relSlash, statusByPath, trackedPaths, headSHA)
		isBin := isBinaryContent(content)
		if ns, ok := numstatByPath[relSlash]; ok && ns.Binary {
			isBin = true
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
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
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

var errNotRegularOrSymlink = errors.New("kein regulärer Dateityp oder Symlink")

func readRegularFileNoFollow(fullPath string, expectedLstat os.FileInfo) ([]byte, os.FileMode, error) {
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
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	return data, info.Mode().Perm(), nil
}

func isReservedSnapshotDir(relSlash string) bool {
	return relSlash == ".git" || strings.HasPrefix(relSlash, ".git/") ||
		relSlash == ".s0lite" || strings.HasPrefix(relSlash, ".s0lite/")
}

func isSnapshotExcluded(relSlash string, excludeGlobs []string) bool {
	if isReservedSnapshotDir(relSlash) {
		return true
	}
	return MatchAnyGlob(excludeGlobs, relSlash)
}

func shouldSkipDirByExclude(relSlash string, excludeGlobs []string) bool {
	for _, pat := range excludeGlobs {
		normPat := normalizeSlashPath(pat)
		if normPat == "" {
			continue
		}
		if normPat == relSlash {
			return true
		}
		if strings.HasSuffix(normPat, "/**") {
			prefix := strings.TrimSuffix(normPat, "/**")
			if prefix == "" || MatchGlob(prefix, relSlash) {
				return true
			}
		}
	}
	return false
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
			Binary:    f.Binary || ns.Binary,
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
		_, _ = fmt.Fprintf(h, "F\x00%s\x00%04o\x00%s\n", f.Path, f.Mode, f.SHA256)
	}
	for _, p := range deleted {
		_, _ = fmt.Fprintf(h, "D\x00%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

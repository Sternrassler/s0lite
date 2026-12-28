package gitscope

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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func ensureGitWorkTree(ctx context.Context, repoDir string) error {
	out, err := RunGit(ctx, repoDir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return fmt.Errorf("kein gültiger Git-Arbeitsbaum unter %q: %w", repoDir, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("Verzeichnis %q liegt nicht innerhalb eines Git-Arbeitsbaums", repoDir)
	}
	return nil
}

func resolveOptionalHeadSHA(ctx context.Context, repoDir string) (string, error) {
	out, err := RunGit(ctx, repoDir, "rev-parse", "--verify", "-q", "HEAD^{commit}")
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
	symOut, symErr := RunGit(ctx, repoDir, "symbolic-ref", "-q", "HEAD")
	if symErr != nil {
		return "", fmt.Errorf("HEAD verweist weder auf einen gültigen Commit noch auf einen Unborn-Branch: %w", err)
	}
	targetRef := strings.TrimSpace(string(symOut))
	if targetRef == "" {
		return "", fmt.Errorf("HEAD konnte nicht aufgelöst werden: %w", err)
	}
	_, refErr := RunGit(ctx, repoDir, "show-ref", "--verify", "-q", targetRef)
	if refErr == nil {
		return "", fmt.Errorf("HEAD-Ref %q existiert, verweist aber nicht auf einen gültigen Commit: %w", targetRef, err)
	}
	var refExecErr *gitExecError
	if !errors.As(refErr, &refExecErr) || refExecErr.exitCode != 1 {
		return "", fmt.Errorf("Prüfung der HEAD-Ref %q fehlgeschlagen: %w", targetRef, refErr)
	}
	return "", nil
}

type HeadTreeEntry struct {
	Mode string
	Type string
	SHA  string
	Size int64
}

func LoadHeadTree(ctx context.Context, repoDir string, extraCfgArgs []string, headSHA string) (map[string]HeadTreeEntry, error) {
	raw, err := RunGitRaw(ctx, repoDir, extraCfgArgs, "ls-tree", "-z", "-r", "-l", headSHA, "--")
	if err != nil {
		return nil, err
	}
	out := make(map[string]HeadTreeEntry)
	for _, tok := range SplitNulTokens(raw) {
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
		normPath := NormalizeRepoPath(p)
		if normPath != "" {
			out[normPath] = HeadTreeEntry{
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
	tokens := SplitNulTokens(raw)
	if len(tokens)%3 != 0 {
		return nil, fmt.Errorf("unerwartetes git check-attr -z Format (%d Tokens)", len(tokens))
	}
	out := make(map[string]conversionAttrMode)
	for i := 0; i < len(tokens); i += 3 {
		p := NormalizeRepoPath(tokens[i])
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

// CreateWorkingTreeSnapshotWithOptions erzeugt einen eingefrorenen SHA-256-Snapshot
// regulärer Dateien im Arbeitsbaum unter Berücksichtigung von .gitignore,
// Ausschlussmustern und fail-closed Budgetgrenzen (MaxFilesScanned, MaxReadBytesTotal).
// Unveränderte getrackte Dateien werden ohne Disk-Read über ihre HEAD-Blob-SHA
// eingefroren; für Pfade mit .gitattributes-Konvertierungsattributen (ident,
// working-tree-encoding sowie text/eol/crlf bei abweichender Disk-Größe) wird
// der bytegenaue Disk-Read erzwungen.
type wtSnapshotBuilder struct {
	cleanDir          string
	opts              SnapshotOptions
	maxFilesScanned   int
	maxReadBytesTotal int
	extraCfgArgs      []string
	headSHA           string

	statusByPath    map[string]ManifestEntry
	numstatByPath   map[string]numstatEntry
	trackedPaths    map[string]struct{}
	flaggedTracked  map[string]struct{}
	untrackedPaths  map[string]struct{}
	deletedSet      map[string]struct{}
	headTree        map[string]HeadTreeEntry
	conversionAttrs map[string]conversionAttrMode
	candidates      []string

	files           []SnapshotFile
	skippedSymlinks []string
	excluded        []string
	scannedFiles    int
	totalReadBytes  int64
}

func newWTSnapshotBuilder(repoDir string, opts SnapshotOptions) (*wtSnapshotBuilder, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, errors.New("Repository-Verzeichnis darf nicht leer sein")
	}
	if opts.MaxFilesScanned < 0 {
		return nil, fmt.Errorf("maxFilesScanned darf nicht negativ sein (bekam %d)", opts.MaxFilesScanned)
	}
	if opts.MaxReadBytesTotal < 0 {
		return nil, fmt.Errorf("maxReadBytesTotal darf nicht negativ sein (bekam %d)", opts.MaxReadBytesTotal)
	}
	for idx, pat := range opts.ExcludeGlobs {
		if err := ValidateGlob(pat); err != nil {
			return nil, fmt.Errorf("excludeGlobs[%d]: ungültiges Glob-Muster %q: %w", idx, pat, err)
		}
	}
	maxFiles := opts.MaxFilesScanned
	if maxFiles == 0 {
		maxFiles = DefaultMaxFilesScanned
	}
	maxBytes := opts.MaxReadBytesTotal
	if maxBytes == 0 {
		maxBytes = DefaultMaxReadBytesTotal
	}
	return &wtSnapshotBuilder{
		cleanDir:          filepath.Clean(repoDir),
		opts:              opts,
		maxFilesScanned:   maxFiles,
		maxReadBytesTotal: maxBytes,
		statusByPath:      make(map[string]ManifestEntry),
		numstatByPath:     make(map[string]numstatEntry),
		trackedPaths:      make(map[string]struct{}),
		flaggedTracked:    make(map[string]struct{}),
		untrackedPaths:    make(map[string]struct{}),
		deletedSet:        make(map[string]struct{}),
	}, nil
}

func (b *wtSnapshotBuilder) collectGitState(ctx context.Context) error {
	if err := ensureGitWorkTree(ctx, b.cleanDir); err != nil {
		return err
	}
	var err error
	if b.extraCfgArgs, err = CollectLocalConfigNeutralizationArgs(ctx, b.cleanDir); err != nil {
		return err
	}
	if b.headSHA, err = resolveOptionalHeadSHA(ctx, b.cleanDir); err != nil {
		return err
	}
	if b.headSHA != "" {
		if err := b.collectHeadDiffStatus(ctx); err != nil {
			return err
		}
	}
	if err := b.collectTrackedAndUntracked(ctx); err != nil {
		return err
	}
	if b.headSHA != "" {
		if b.headTree, err = LoadHeadTree(ctx, b.cleanDir, b.extraCfgArgs, b.headSHA); err != nil {
			return err
		}
	}
	b.buildSortedCandidates()
	return b.collectFastPathConversionAttrs(ctx)
}

func (b *wtSnapshotBuilder) collectHeadDiffStatus(ctx context.Context) error {
	nsRaw, err := RunGitRaw(ctx, b.cleanDir, b.extraCfgArgs, BuildDiffArgs("--name-status", "-z", b.headSHA, "--")...)
	if err != nil {
		return err
	}
	entries, err := parseNameStatusZ(nsRaw)
	if err != nil {
		return err
	}
	numRaw, err := RunGitRaw(ctx, b.cleanDir, b.extraCfgArgs, BuildDiffArgs("--numstat", "-z", b.headSHA, "--")...)
	if err != nil {
		return err
	}
	numstats, err := parseNumstatZ(numRaw)
	if err != nil {
		return err
	}
	b.numstatByPath = numstats
	for _, e := range entries {
		if e.Status == "D" {
			if !isSnapshotExcluded(e.Path, b.opts.ExcludeGlobs) {
				b.deletedSet[e.Path] = struct{}{}
			}
			continue
		}
		if e.Status == "R" && e.OldPath != "" && e.OldPath != e.Path {
			if !isSnapshotExcluded(e.OldPath, b.opts.ExcludeGlobs) {
				b.deletedSet[e.OldPath] = struct{}{}
			}
		}
		b.statusByPath[e.Path] = e
	}
	return nil
}

func (b *wtSnapshotBuilder) collectTrackedAndUntracked(ctx context.Context) error {
	lsRaw, err := RunGitRaw(ctx, b.cleanDir, b.extraCfgArgs, "ls-files", "-v", "-z", "--")
	if err != nil {
		return err
	}
	for _, tok := range SplitNulTokens(lsRaw) {
		if len(tok) < 3 || tok[1] != ' ' {
			return fmt.Errorf("unerwartetes git ls-files -v Format: %q", tok)
		}
		tag := tok[0]
		p := NormalizeRepoPath(tok[2:])
		if p == "" {
			continue
		}
		b.trackedPaths[p] = struct{}{}
		if tag == 'S' || (tag >= 'a' && tag <= 'z') {
			b.flaggedTracked[p] = struct{}{}
		}
	}

	delRaw, err := RunGitRaw(ctx, b.cleanDir, b.extraCfgArgs, "ls-files", "--deleted", "-z", "--")
	if err != nil {
		return err
	}
	for _, tok := range SplitNulTokens(delRaw) {
		p := NormalizeRepoPath(tok)
		if p != "" && !isSnapshotExcluded(p, b.opts.ExcludeGlobs) {
			b.deletedSet[p] = struct{}{}
		}
	}

	othersRaw, err := RunGitRaw(ctx, b.cleanDir, b.extraCfgArgs, "ls-files", "-z", "--others", "--exclude-standard", "--")
	if err != nil {
		return err
	}
	for _, tok := range SplitNulTokens(othersRaw) {
		if strings.HasSuffix(tok, "/") {
			continue
		}
		if p := NormalizeRepoPath(tok); p != "" {
			b.untrackedPaths[p] = struct{}{}
		}
	}
	return nil
}

func (b *wtSnapshotBuilder) buildSortedCandidates() {
	candidateSet := make(map[string]struct{}, len(b.trackedPaths)+len(b.untrackedPaths))
	for p := range b.trackedPaths {
		candidateSet[p] = struct{}{}
	}
	for p := range b.untrackedPaths {
		candidateSet[p] = struct{}{}
	}
	b.candidates = make([]string, 0, len(candidateSet))
	for p := range candidateSet {
		b.candidates = append(b.candidates, p)
	}
	slices.Sort(b.candidates)
}

func (b *wtSnapshotBuilder) isCleanHeadCandidate(relSlash string) bool {
	if b.headSHA == "" {
		return false
	}
	_, isUntracked := b.untrackedPaths[relSlash]
	_, isChanged := b.statusByPath[relSlash]
	_, isFlagged := b.flaggedTracked[relSlash]
	_, isDeleted := b.deletedSet[relSlash]
	return !isUntracked && !isChanged && !isFlagged && !isDeleted
}

func (b *wtSnapshotBuilder) collectFastPathConversionAttrs(ctx context.Context) error {
	if b.headSHA == "" {
		return nil
	}
	fastPathCandidates := make([]string, 0, len(b.candidates))
	for _, relSlash := range b.candidates {
		if IsReservedSnapshotDir(relSlash) || MatchAnyGlob(b.opts.ExcludeGlobs, relSlash) {
			continue
		}
		if b.isCleanHeadCandidate(relSlash) {
			if headEntry, inHead := b.headTree[relSlash]; inHead && headEntry.Type == "blob" && (headEntry.Mode == "100644" || headEntry.Mode == "100755") {
				fastPathCandidates = append(fastPathCandidates, relSlash)
			}
		}
	}
	if len(fastPathCandidates) == 0 {
		return nil
	}
	var err error
	b.conversionAttrs, err = collectConversionAttributedPaths(ctx, b.cleanDir, b.extraCfgArgs, fastPathCandidates)
	return err
}

func (b *wtSnapshotBuilder) tryHandleCleanHeadEntry(relSlash string) bool {
	if !b.isCleanHeadCandidate(relSlash) {
		return false
	}
	headEntry, inHead := b.headTree[relSlash]
	if !inHead {
		return false
	}
	if headEntry.Type == "blob" && headEntry.Mode == "120000" {
		b.skippedSymlinks = append(b.skippedSymlinks, relSlash)
		return true
	}
	if headEntry.Type != "blob" || (headEntry.Mode != "100644" && headEntry.Mode != "100755") {
		return true
	}
	switch b.conversionAttrs[relSlash] {
	case attrConvForceRead:
		return false
	case attrConvSizeCheck:
		fullPath := filepath.Join(b.cleanDir, filepath.FromSlash(relSlash))
		linfo, lerr := os.Lstat(fullPath)
		if lerr != nil || !linfo.Mode().IsRegular() || linfo.Size() != headEntry.Size {
			return false
		}
	}
	var mode os.FileMode = 0o644
	if headEntry.Mode == "100755" {
		mode = 0o755
	}
	b.files = append(b.files, SnapshotFile{
		Path:    relSlash,
		Status:  "unmodified",
		Mode:    mode,
		Size:    headEntry.Size,
		BlobSHA: headEntry.SHA,
		Bundle:  TopLevelBundle(relSlash),
	})
	return true
}

func (b *wtSnapshotBuilder) reconcileFlaggedStatus(relSlash string, content []byte, mode os.FileMode) {
	if b.headSHA == "" {
		return
	}
	if _, isFlagged := b.flaggedTracked[relSlash]; !isFlagged {
		return
	}
	if _, alreadyChanged := b.statusByPath[relSlash]; alreadyChanged {
		return
	}
	diskGitMode := "100644"
	if mode&0o111 != 0 {
		diskGitMode = "100755"
	}
	headEntry, inHead := b.headTree[relSlash]
	if !inHead {
		b.statusByPath[relSlash] = ManifestEntry{
			Status:    "A",
			RawStatus: "A",
			Path:      relSlash,
			Bundle:    TopLevelBundle(relSlash),
		}
		return
	}
	if headEntry.Type == "blob" && (headEntry.SHA != gitBlobSHA1Hex(content) || headEntry.Mode != diskGitMode) {
		b.statusByPath[relSlash] = ManifestEntry{
			Status:    "M",
			RawStatus: "M",
			Path:      relSlash,
			Bundle:    TopLevelBundle(relSlash),
		}
	}
}

func (b *wtSnapshotBuilder) isBinaryContentWithHead(ctx context.Context, relSlash string, content []byte) (bool, error) {
	if IsBinaryContent(content) {
		return true, nil
	}
	if b.headSHA == "" {
		return false, nil
	}
	ns, ok := b.numstatByPath[relSlash]
	if !ok || !ns.Binary {
		return false, nil
	}
	headPath := relSlash
	if st, hasSt := b.statusByPath[relSlash]; hasSt && st.OldPath != "" {
		headPath = st.OldPath
	}
	headBin, isBlob, _, err := isCommitBlobBinary(ctx, b.cleanDir, b.extraCfgArgs, b.headSHA, headPath)
	if err != nil {
		return false, err
	}
	return isBlob && headBin, nil
}

func (b *wtSnapshotBuilder) scanCandidate(ctx context.Context, relSlash string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if IsReservedSnapshotDir(relSlash) {
		return nil
	}
	if MatchAnyGlob(b.opts.ExcludeGlobs, relSlash) {
		b.excluded = append(b.excluded, relSlash)
		return nil
	}
	if b.tryHandleCleanHeadEntry(relSlash) {
		return nil
	}

	fullPath := filepath.Join(b.cleanDir, filepath.FromSlash(relSlash))
	linfo, lerr := os.Lstat(fullPath)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			if _, isTracked := b.trackedPaths[relSlash]; isTracked {
				b.deletedSet[relSlash] = struct{}{}
			}
			return nil
		}
		return lerr
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		b.skippedSymlinks = append(b.skippedSymlinks, relSlash)
		return nil
	}
	if !linfo.Mode().IsRegular() {
		return nil
	}

	b.scannedFiles++
	if b.scannedFiles+len(b.deletedSet) > b.maxFilesScanned {
		return fmt.Errorf("Working-Tree-Snapshot überschreitet maxFilesScanned-Budget (%d Dateien)", b.maxFilesScanned)
	}
	remainingBytes := int64(b.maxReadBytesTotal) - b.totalReadBytes
	if linfo.Size() > remainingBytes {
		return fmt.Errorf("Working-Tree-Snapshot überschreitet maxReadBytesTotal-Budget (%d Bytes) bei %q", b.maxReadBytesTotal, relSlash)
	}

	content, mode, readErr := readRegularFileNoFollow(fullPath, linfo, remainingBytes)
	if readErr != nil {
		if errors.Is(readErr, errNotRegularOrSymlink) {
			b.skippedSymlinks = append(b.skippedSymlinks, relSlash)
			return nil
		}
		if errors.Is(readErr, errSnapshotReadBudgetExceeded) {
			return fmt.Errorf("Working-Tree-Snapshot überschreitet maxReadBytesTotal-Budget (%d Bytes) bei %q", b.maxReadBytesTotal, relSlash)
		}
		return readErr
	}
	b.totalReadBytes += int64(len(content))

	// assume-unchanged / skip-worktree über Hash- und Modus-Abgleich gegen HEAD absichern.
	b.reconcileFlaggedStatus(relSlash, content, mode)

	sum := sha256.Sum256(content)
	fileStatus := classifyWorkingTreeFileStatus(relSlash, b.statusByPath, b.trackedPaths, b.headSHA)
	isBin, err := b.isBinaryContentWithHead(ctx, relSlash, content)
	if err != nil {
		return err
	}

	b.files = append(b.files, SnapshotFile{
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
}

func (b *wtSnapshotBuilder) finalize() (*WorkingTreeSnapshot, error) {
	if b.scannedFiles+len(b.deletedSet) > b.maxFilesScanned {
		return nil, fmt.Errorf("Working-Tree-Snapshot überschreitet maxFilesScanned-Budget (%d Dateien)", b.maxFilesScanned)
	}
	slices.SortFunc(b.files, func(a, c SnapshotFile) int {
		return cmp.Compare(a.Path, c.Path)
	})
	slices.Sort(b.skippedSymlinks)
	slices.Sort(b.excluded)

	deleted := make([]string, 0, len(b.deletedSet))
	for p := range b.deletedSet {
		deleted = append(deleted, p)
	}
	slices.Sort(deleted)

	manifest := buildWorkingTreeManifest(b.files, deleted, b.statusByPath, b.numstatByPath)
	sortManifest(manifest)
	bundles := DeriveBundles(manifest)
	snapSHA := computeSnapshotSHA256(b.files, deleted)

	return &WorkingTreeSnapshot{
		RepoDir:         b.cleanDir,
		SnapshotMode:    SnapshotModeWorkingTree,
		HeadSHA:         b.headSHA,
		Files:           b.files,
		Deleted:         deleted,
		Manifest:        manifest,
		Bundles:         bundles,
		SkippedSymlinks: b.skippedSymlinks,
		Excluded:        b.excluded,
		SnapshotSHA256:  snapSHA,
		CreatedAt:       time.Now().UTC(),
	}, nil
}

func CreateWorkingTreeSnapshotWithOptions(ctx context.Context, repoDir string, opts SnapshotOptions) (*WorkingTreeSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	b, err := newWTSnapshotBuilder(repoDir, opts)
	if err != nil {
		return nil, err
	}
	if err := b.collectGitState(ctx); err != nil {
		return nil, err
	}
	for _, relSlash := range b.candidates {
		if err := b.scanCandidate(ctx, relSlash); err != nil {
			return nil, err
		}
	}
	return b.finalize()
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
	defer func() { _ = f.Close() }()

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

// IsReservedSnapshotDir schließt .git und .s0lite auf jeder Pfadtiefe (inkl. Submodule/Sub-Repos) aus.
func IsReservedSnapshotDir(relSlash string) bool {
	for seg := range strings.SplitSeq(relSlash, "/") {
		if seg == ".git" || seg == ".s0lite" {
			return true
		}
	}
	return false
}

func isSnapshotExcluded(relSlash string, excludeGlobs []string) bool {
	if IsReservedSnapshotDir(relSlash) {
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

func IsBinaryContent(data []byte) bool {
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

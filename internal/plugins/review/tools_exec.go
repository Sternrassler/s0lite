package review

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type ReviewToolExecutorConfig struct {
	Config       cascade.Config
	Policy       ReadPolicy
	Budget       *BudgetTracker
	SnapshotMode string
	RepoDir      string
	BaseSHA      string
	HeadSHA      string
	Snapshot     *gitscope.WorkingTreeSnapshot
}

// ReviewToolExecutor führt ausschließlich die drei Read-only-Tools gegen den fixierten
// Quellstand (Commit BASE/HEAD oder eingefrorenes WorkingTreeSnapshot) unter strikter
// Durchsetzung von allowedReads[], harten Ausschlüssen und allen Budgets aus.
type ReviewToolExecutor struct {
	cfg           cascade.Config
	seenReads     map[string]struct{}
	policy        ReadPolicy
	budget        *BudgetTracker
	mode          string
	repoDir       string
	baseSHA       string
	headSHA       string
	snapshot      *gitscope.WorkingTreeSnapshot
	snapshotIndex map[string]gitscope.SnapshotFile

	mu             sync.Mutex
	extraCfgLoaded bool
	extraCfgArgs   []string
}

// NewReviewToolExecutor erstellt und validiert einen ReviewToolExecutor.
func NewReviewToolExecutor(cfg ReviewToolExecutorConfig) (*ReviewToolExecutor, error) {
	if err := cfg.Config.Validate(); err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(cfg.SnapshotMode)
	if mode != gitscope.SnapshotModeCommit && mode != gitscope.SnapshotModeWorkingTree {
		return nil, fmt.Errorf("ungültiger snapshotMode %q (erlaubt: commit, working-tree)", cfg.SnapshotMode)
	}
	if mode == gitscope.SnapshotModeCommit {
		if strings.TrimSpace(cfg.RepoDir) == "" {
			return nil, errors.New("Commit-Modus erfordert RepoDir")
		}
		if !gitscope.IsValidSHA40(cfg.BaseSHA) {
			return nil, fmt.Errorf("Commit-Modus erfordert gültige BaseSHA (bekam %q)", cfg.BaseSHA)
		}
		if !gitscope.IsValidSHA40(cfg.HeadSHA) {
			return nil, fmt.Errorf("Commit-Modus erfordert gültige HeadSHA (bekam %q)", cfg.HeadSHA)
		}
	}
	var snapIdx map[string]gitscope.SnapshotFile
	if mode == gitscope.SnapshotModeWorkingTree {
		if cfg.Snapshot == nil {
			return nil, errors.New("Arbeitsbaum-Modus erfordert einen eingefrorenen WorkingTreeSnapshot")
		}
		snapIdx = make(map[string]gitscope.SnapshotFile, len(cfg.Snapshot.Files))
		for _, f := range cfg.Snapshot.Files {
			snapIdx[f.Path] = f
		}
	}

	budget := cfg.Budget
	if budget == nil {
		budget = newBudgetTracker(cfg.Config)
	}
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" && cfg.Snapshot != nil {
		repoDir = strings.TrimSpace(cfg.Snapshot.RepoDir)
	}

	return &ReviewToolExecutor{
		cfg:           cfg.Config,
		seenReads:     make(map[string]struct{}),
		policy:        cfg.Policy,
		budget:        budget,
		mode:          mode,
		repoDir:       repoDir,
		baseSHA:       strings.ToLower(strings.TrimSpace(cfg.BaseSHA)),
		headSHA:       strings.ToLower(strings.TrimSpace(cfg.HeadSHA)),
		snapshot:      cfg.Snapshot,
		snapshotIndex: snapIdx,
	}, nil
}

func (e *ReviewToolExecutor) gitNeutralizationArgs(ctx context.Context) ([]string, error) {
	e.mu.Lock()
	if e.extraCfgLoaded {
		args := slices.Clone(e.extraCfgArgs)
		e.mu.Unlock()
		return args, nil
	}
	e.mu.Unlock()

	if strings.TrimSpace(e.repoDir) == "" {
		return nil, nil
	}
	args, err := gitscope.CollectLocalConfigNeutralizationArgs(ctx, e.repoDir)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if !e.extraCfgLoaded {
		e.extraCfgArgs = slices.Clone(args)
		e.extraCfgLoaded = true
	}
	out := slices.Clone(e.extraCfgArgs)
	e.mu.Unlock()
	return out, nil
}

func (e *ReviewToolExecutor) resolveCommitRefSHA(ref string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(ref))
	switch norm {
	case "", "head":
		return e.headSHA, nil
	case "base":
		return e.baseSHA, nil
	default:
		return "", fmt.Errorf("ungültiger ref %q im Commit-Modus (erlaubt: head, base)", ref)
	}
}

func (e *ReviewToolExecutor) validateWorkingTreeRef(ref string) error {
	norm := strings.ToLower(strings.TrimSpace(ref))
	switch norm {
	case "", "head", "snapshot":
		return nil
	default:
		return fmt.Errorf("ungültiger ref %q im Arbeitsbaum-Modus (erlaubt: head, snapshot)", ref)
	}
}

// Execute führt genau eines der drei erlaubten Read-only-Tools aus, begrenzt die Ausgabe auf
// maxToolOutputBytes und bereinigt sie per SanitizeAndScan. Unbekannte Tool-Namen werden
// strikt fail-closed mit ErrDisallowedTool abgelehnt.
func (e *ReviewToolExecutor) Execute(ctx context.Context, toolName, rawArgs string) (string, error) {
	if e == nil {
		return "", errors.New("ReviewToolExecutor darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(toolName)
	if !isAllowedReviewTool(name) {
		return "", fmt.Errorf("%w: %q", ErrDisallowedTool, name)
	}
	if err := e.budget.ConsumeToolCall(); err != nil {
		return "", err
	}

	var (
		rawOut string
		err    error
	)
	switch name {
	case ToolReviewReadFile:
		rawOut, err = e.execReadFile(ctx, rawArgs)
	case ToolReviewListFiles:
		rawOut, err = e.execListFiles(ctx, rawArgs)
	case ToolReviewGrep:
		rawOut, err = e.execGrep(ctx, rawArgs)
	default:
		return "", fmt.Errorf("%w: %q", ErrDisallowedTool, name)
	}
	if err != nil {
		return "", err
	}

	clamped, _ := e.budget.ClampToolOutput(rawOut)
	return clamped, nil
}

type readFileArgs struct {
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func (e *ReviewToolExecutor) execReadFile(ctx context.Context, rawArgs string) (string, error) {
	var args readFileArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_read_file Argumente ungültig: %w", err)
		}
	}
	normPath, err := e.policy.CheckPath(args.Path)
	if err != nil {
		return "", err
	}
	if args.StartLine < 0 || args.EndLine < 0 {
		return "", errors.New("start_line und end_line dürfen nicht negativ sein")
	}
	if args.StartLine > 0 && args.EndLine > 0 && args.EndLine < args.StartLine {
		return "", errors.New("end_line darf nicht kleiner als start_line sein")
	}
	readKey := fmt.Sprintf("%s|%s|%d|%d", normPath, strings.TrimSpace(args.Ref), args.StartLine, args.EndLine)
	if _, seen := e.seenReads[readKey]; seen {
		return fmt.Sprintf("[Bereits in diesem Review gelesen: %s (ref=%q, start_line=%d, end_line=%d) – siehe vorherige Tool-Ausgabe]", normPath, strings.TrimSpace(args.Ref), args.StartLine, args.EndLine), nil
	}

	if err := e.budget.ConsumeFileScan(); err != nil {
		return "", err
	}

	var data []byte
	switch e.mode {
	case gitscope.SnapshotModeCommit:
		targetSHA, err := e.resolveCommitRefSHA(args.Ref)
		if err != nil {
			return "", err
		}
		data, err = e.readCommitBlob(ctx, targetSHA, normPath)
		if err != nil {
			return "", err
		}
	case gitscope.SnapshotModeWorkingTree:
		if err := e.validateWorkingTreeRef(args.Ref); err != nil {
			return "", err
		}
		data, err = e.readSnapshotBlob(ctx, normPath)
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unbekannter snapshotMode %q", e.mode)
	}

	e.seenReads[readKey] = struct{}{}
	if gitscope.IsBinaryContent(data) {
		return fmt.Sprintf("[Binärdatei %s (%d Bytes) – Inhalt nicht als Text darstellbar]", normPath, len(data)), nil
	}
	text := string(data)
	if args.StartLine > 0 || args.EndLine > 0 {
		text = sliceLines(text, args.StartLine, args.EndLine)
	} else {
		lines := strings.Split(text, "\n")
		const defaultReadMaxLines = 200
		if len(lines) > defaultReadMaxLines {
			text = strings.Join(lines[:defaultReadMaxLines], "\n") +
				fmt.Sprintf("\n\n[Ausgabe auf Zeilen 1-%d von %d gekürzt; für weitere Bereiche start_line/end_line angeben]", defaultReadMaxLines, len(lines))
		}
	}
	return text, nil
}

func (e *ReviewToolExecutor) readCommitBlob(ctx context.Context, commitSHA, normPath string) ([]byte, error) {
	extraCfg, err := e.gitNeutralizationArgs(ctx)
	if err != nil {
		return nil, err
	}
	treeRaw, err := gitscope.RunGitRaw(ctx, e.repoDir, extraCfg, "--literal-pathspecs", "ls-tree", "-z", "-l", commitSHA, "--", normPath)
	if err != nil {
		return nil, err
	}
	var (
		found   bool
		mode    string
		objType string
		blobSHA string
		size    int64
	)
	for _, tok := range gitscope.SplitNulTokens(treeRaw) {
		meta, entryPath, ok := strings.Cut(tok, "\t")
		if !ok || gitscope.NormalizeRepoPath(entryPath) != normPath {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 4 {
			return nil, fmt.Errorf("unvollständige ls-tree-Metadaten für %q", normPath)
		}
		mode, objType, blobSHA = fields[0], fields[1], fields[2]
		if fields[3] != "-" {
			parsedSize, parseErr := strconv.ParseInt(fields[3], 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("ungültige Blob-Größe für %q: %w", normPath, parseErr)
			}
			size = parsedSize
		}
		found = true
		break
	}
	if !found {
		return nil, fmt.Errorf("Datei %q im Commit %s nicht gefunden", normPath, commitSHA)
	}
	if mode == "120000" {
		return nil, fmt.Errorf("%w: Symlink (120000) %q blockiert", ErrPathNotAllowed, normPath)
	}
	if objType != "blob" || (mode != "100644" && mode != "100755") {
		return nil, fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q blockiert", ErrPathNotAllowed, objType, mode, normPath)
	}
	if err := e.budget.CheckReadBytes(size); err != nil {
		return nil, err
	}
	blobData, err := gitscope.RunGitRaw(ctx, e.repoDir, extraCfg, "cat-file", "blob", blobSHA)
	if err != nil {
		return nil, err
	}
	if err := e.budget.ConsumeReadBytes(len(blobData)); err != nil {
		return nil, err
	}
	return blobData, nil
}

func (e *ReviewToolExecutor) readSnapshotBlob(ctx context.Context, normPath string) ([]byte, error) {
	sf, ok := e.snapshotIndex[normPath]
	if !ok {
		return nil, fmt.Errorf("Datei %q nicht im eingefrorenen Snapshot vorhanden", normPath)
	}
	if sf.Mode&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: Symlink %q im Snapshot blockiert", ErrPathNotAllowed, normPath)
	}
	if sf.Mode&os.ModeType != 0 {
		return nil, fmt.Errorf("%w: nicht-reguläre Datei %q im Snapshot blockiert", ErrPathNotAllowed, normPath)
	}

	if sf.SHA256 == "" && sf.BlobSHA != "" {
		if !gitscope.IsValidSHA40(sf.BlobSHA) {
			return nil, fmt.Errorf("ungültige BlobSHA %q für %q im Snapshot", sf.BlobSHA, normPath)
		}
		if err := e.budget.CheckReadBytes(sf.Size); err != nil {
			return nil, err
		}
		extraCfg, err := e.gitNeutralizationArgs(ctx)
		if err != nil {
			return nil, err
		}
		data, err := gitscope.RunGitRaw(ctx, e.repoDir, extraCfg, "cat-file", "blob", sf.BlobSHA)
		if err != nil {
			return nil, err
		}
		if err := e.budget.ConsumeReadBytes(len(data)); err != nil {
			return nil, err
		}
		return data, nil
	}

	if err := e.budget.CheckReadBytes(int64(len(sf.Content))); err != nil {
		return nil, err
	}
	if err := e.budget.ConsumeReadBytes(len(sf.Content)); err != nil {
		return nil, err
	}
	return slices.Clone(sf.Content), nil
}

type listFilesArgs struct {
	Ref    string `json:"ref"`
	Prefix string `json:"prefix"`
	Glob   string `json:"glob"`
}

func (e *ReviewToolExecutor) execListFiles(ctx context.Context, rawArgs string) (string, error) {
	var args listFilesArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_list_files Argumente ungültig: %w", err)
		}
	}
	if strings.TrimSpace(args.Glob) != "" {
		if err := gitscope.ValidateGlob(args.Glob); err != nil {
			return "", fmt.Errorf("ungültiges glob-Muster %q: %w", args.Glob, err)
		}
	}
	prefix := ""
	if strings.TrimSpace(args.Prefix) != "" {
		normPref, err := validateSafeRepoPath(args.Prefix)
		if err != nil {
			return "", err
		}
		prefix = normPref
	}

	candidates, err := e.listAllowedCandidatePaths(ctx, args.Ref, prefix, args.Glob)
	if err != nil {
		return "", err
	}

	var listed []string
	truncatedByScanBudget := false
	for _, p := range candidates {
		if err := e.budget.ConsumeFileScan(); err != nil {
			truncatedByScanBudget = true
			break
		}
		listed = append(listed, p)
	}
	if truncatedByScanBudget {
		listed = append(listed, "[truncated: maxFilesScanned]")
	}
	return strings.Join(listed, "\n"), nil
}

func (e *ReviewToolExecutor) listAllowedCandidatePaths(ctx context.Context, ref, prefix, glob string) ([]string, error) {
	var rawPaths []string

	switch e.mode {
	case gitscope.SnapshotModeCommit:
		targetSHA, err := e.resolveCommitRefSHA(ref)
		if err != nil {
			return nil, err
		}
		extraCfg, err := e.gitNeutralizationArgs(ctx)
		if err != nil {
			return nil, err
		}
		treeRaw, err := gitscope.RunGitRaw(ctx, e.repoDir, extraCfg, "--literal-pathspecs", "ls-tree", "-z", "-r", targetSHA, "--")
		if err != nil {
			return nil, err
		}
		for _, tok := range gitscope.SplitNulTokens(treeRaw) {
			meta, entryPath, ok := strings.Cut(tok, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) < 3 {
				continue
			}
			mode, objType := fields[0], fields[1]
			if objType != "blob" || (mode != "100644" && mode != "100755") {
				continue
			}
			norm, err := e.policy.CheckPath(entryPath)
			if err != nil {
				continue
			}
			rawPaths = append(rawPaths, norm)
		}
	case gitscope.SnapshotModeWorkingTree:
		if err := e.validateWorkingTreeRef(ref); err != nil {
			return nil, err
		}
		for _, f := range e.snapshot.Files {
			if f.Mode&os.ModeSymlink != 0 || f.Mode&os.ModeType != 0 {
				continue
			}
			norm, err := e.policy.CheckPath(f.Path)
			if err != nil {
				continue
			}
			rawPaths = append(rawPaths, norm)
		}
	default:
		return nil, fmt.Errorf("unbekannter snapshotMode %q", e.mode)
	}

	var out []string
	for _, p := range rawPaths {
		if prefix != "" && p != prefix && !strings.HasPrefix(p, prefix+"/") {
			continue
		}
		if strings.TrimSpace(glob) != "" && !gitscope.MatchGlob(glob, p) {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, cmp.Compare)
	return out, nil
}

type grepArgs struct {
	Pattern         string `json:"pattern"`
	Ref             string `json:"ref"`
	Path            string `json:"path"`
	Glob            string `json:"glob"`
	CaseInsensitive bool   `json:"case_insensitive"`
	MaxMatches      int    `json:"max_matches"`
}

func (e *ReviewToolExecutor) execGrep(ctx context.Context, rawArgs string) (string, error) {
	var args grepArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_grep Argumente ungültig: %w", err)
		}
	}
	if args.Pattern == "" {
		return "", errors.New("review_grep erfordert ein nicht-leeres pattern")
	}
	if strings.TrimSpace(args.Glob) != "" {
		if err := gitscope.ValidateGlob(args.Glob); err != nil {
			return "", fmt.Errorf("ungültiges glob-Muster %q: %w", args.Glob, err)
		}
	}

	expr := args.Pattern
	if args.CaseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", fmt.Errorf("ungültiges Suchmuster %q: %w", args.Pattern, err)
	}

	maxMatches := args.MaxMatches
	if maxMatches <= 0 {
		maxMatches = 200
	}

	var targetPaths []string
	if strings.TrimSpace(args.Path) != "" {
		normPath, err := e.policy.CheckPath(args.Path)
		if err != nil {
			return "", err
		}
		targetPaths = []string{normPath}
	} else {
		var err error
		targetPaths, err = e.listAllowedCandidatePaths(ctx, args.Ref, "", args.Glob)
		if err != nil {
			return "", err
		}
	}

	var targetCommitSHA string
	if e.mode == gitscope.SnapshotModeCommit {
		targetCommitSHA, err = e.resolveCommitRefSHA(args.Ref)
		if err != nil {
			return "", err
		}
	} else {
		if err := e.validateWorkingTreeRef(args.Ref); err != nil {
			return "", err
		}
	}

	var matches []string
	budgetStopped := false
	for _, p := range targetPaths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.budget.ConsumeFileScan(); err != nil {
			budgetStopped = true
			break
		}
		var data []byte
		if e.mode == gitscope.SnapshotModeCommit {
			data, err = e.readCommitBlob(ctx, targetCommitSHA, p)
		} else {
			data, err = e.readSnapshotBlob(ctx, p)
		}
		if err != nil {
			if errors.Is(err, ErrBudgetExceeded) {
				budgetStopped = true
				break
			}
			// Falls explizit ein einzelner Pfad angefragt wurde, Fehler propagieren.
			if strings.TrimSpace(args.Path) != "" {
				return "", err
			}
			continue
		}
		var hitLimit bool
		matches, hitLimit = appendGrepBlobMatches(matches, p, data, re, maxMatches)
		if hitLimit {
			return strings.Join(matches, "\n"), nil
		}
	}

	if budgetStopped {
		matches = append(matches, "[truncated: budget exceeded]")
	}
	return strings.Join(matches, "\n"), nil
}

func appendGrepBlobMatches(matches []string, path string, data []byte, re *regexp.Regexp, maxMatches int) ([]string, bool) {
	if gitscope.IsBinaryContent(data) {
		return matches, false
	}
	for idx, line := range strings.Split(string(data), "\n") {
		if re.MatchString(line) {
			matches = append(matches, fmt.Sprintf("%s:%d:%s", path, idx+1, line))
			if len(matches) >= maxMatches {
				return matches, true
			}
		}
	}
	return matches, false
}

func sliceLines(text string, startLine, endLine int) string {
	lines := strings.Split(text, "\n")
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > len(lines) || startLine > endLine {
		return ""
	}
	return strings.Join(lines[startLine-1:endLine], "\n")
}

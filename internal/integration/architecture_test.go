package integration

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	modulePrefix                     = "github.com/Sternrassler/s0lite"
	internalPrefix                   = modulePrefix + "/internal"
	cmdPrefix                        = modulePrefix + "/cmd"
	pluginsImportPrefix              = internalPrefix + "/plugins/"
	extensionsImportPath             = internalPrefix + "/extensions"
	defaultMaxProductionFileLines    = 1000
	defaultMaxProductionFuncLines    = 120
	defaultMaxTestFileLines          = 1500
	defaultMaxPackageProdFiles       = 20
	defaultMaxPackageProdLines       = 10000
	maxProductionMapStringAnyASTNode = 526
)

var (
	frozenCrossPluginEdges = map[string]struct{}{}

	frozenExtensionPlugins = map[string]struct{}{}

	// Explicit allowlist of production Go files permitted to exceed
	// defaultMaxProductionFileLines (kept empty unless justified).
	productionFileLineExceptions = map[string]int{}

	// Explicit allowlist of package-level sync.Mutex/RWMutex/Map variables
	// (process boot env, FS path locks, and embedded prices lazy init only).
	frozenGlobalSyncLocks = map[string]struct{}{
		"internal/core/config.go:startedEnvMu":         {},
		"internal/core/config.go:defaultConfigMu":      {},
		"internal/core/paths.go:dirLocksMu":            {},
		"internal/core/paths.go:warnedRejectedRootsMu": {},
		"internal/usage/pricing.go:shippedMu":          {},
	}

	// Explicit allowlist of exported package-level map variables.
	frozenExportedGlobalMaps = map[string]struct{}{}

	// Explicit shrinking ratchet of production functions exceeding
	// defaultMaxProductionFuncLines (120 lines). New oversized functions are
	// rejected; refactored entries must be removed immediately.
	frozenOversizedProductionFuncs = map[string]struct{}{
		"internal/auth/oauth.go:(*Manager).StartLoopbackLogin":                                {},
		"internal/extensions/compact/compact_commands.go:(*CompactExtension).Compact":         {},
		"internal/extensions/cwd.go:(*CwdExtension).runCwdCommand":                            {},
		"internal/extensions/github.go:extractGitHubTarball":                                  {},
		"internal/extensions/info.go:(*InfoExtension).Collect":                                {},
		"internal/extensions/plugins.go:(*PluginsExtension).Scan":                             {},
		"internal/extensions/session/wait.go:(*WaitExtension).runWaitCommand":                 {},
		"internal/extensions/tui/input_render.go:renderMenuLines":                             {},
		"internal/plugins/codex/auth.go:(*codexAdapter).onChooseProvider":                     {},
		"internal/plugins/gemini/oauth_flow.go:(*geminiAdapter).onChooseProvider":             {},
		"internal/plugins/goal/goal_commands.go:(*Extension).runGoalCommand":                  {},
		"internal/plugins/review/cascade/cascade_select.go:(*CascadeSelector).SelectAndRun":   {},
		"internal/plugins/review/cascade/cascade_select.go:(*cascadeRunContext).tryCandidate": {},
		"internal/plugins/review/cascade/cascade_select.go:EvaluateLimitSelfReview":           {},
		"internal/plugins/review/commands.go:(*Extension).runReviewStatus":                    {},
		"internal/plugins/review/plan_review.go:(*Extension).runReviewPlanTool":               {},
		"internal/plugins/review/plan_review.go:runPlanReview":                                {},
		"internal/plugins/review/plugin_run.go:(*Extension).executeRun":                       {},
		"internal/plugins/review/record.go:PublishRun":                                        {},
		"internal/plugins/router/router.go:(*Extension).LoadConfig":                           {},
		"internal/plugins/update/update_install.go:(*Extension).installRelease":               {},
		"internal/terminal/shell_manager.go:(*Manager).executeRaw":                            {},
		"internal/tools/registry.go:(*Registry).Run":                                          {},
	}

	chronologicalRoundTestRe = regexp.MustCompile(`^Test.*Round[0-9]`)
)

type productionGoFile struct {
	relPath string
	imports []string
	lines   int
}

func scanProductionGoFiles(root string) ([]productionGoFile, error) {
	var files []productionGoFile
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("relative path for %s: %w", path, err)
		}
		relSlash := filepath.ToSlash(rel)

		if d.IsDir() {
			name := d.Name()
			if relSlash != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}

		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}

		src, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", relSlash, err)
		}

		parsed, err := parser.ParseFile(fset, path, src, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse imports in %s: %w", relSlash, err)
		}

		imports := make([]string, 0, len(parsed.Imports))
		for _, imp := range parsed.Imports {
			unquoted, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return fmt.Errorf("unquote import %s in %s: %w", imp.Path.Value, relSlash, err)
			}
			imports = append(imports, unquoted)
		}

		files = append(files, productionGoFile{
			relPath: relSlash,
			imports: imports,
			lines:   countLines(src),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(files, func(a, b productionGoFile) int {
		return strings.Compare(a.relPath, b.relPath)
	})
	return files, nil
}

func countLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	lines := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

func matchesPackagePrefix(importPath, prefix string) bool {
	return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
}

func pluginNameFromRelPath(relPath string) (string, bool) {
	rest, ok := strings.CutPrefix(relPath, "internal/plugins/")
	if !ok {
		return "", false
	}
	plugin, _, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || plugin == "" {
		return "", false
	}
	return plugin, true
}

func compareRatchetSet(kind string, observed, allowed map[string]struct{}) error {
	var unexpected []string
	for item := range observed {
		if _, ok := allowed[item]; !ok {
			unexpected = append(unexpected, item)
		}
	}
	var stale []string
	for item := range allowed {
		if _, ok := observed[item]; !ok {
			stale = append(stale, item)
		}
	}
	slices.Sort(unexpected)
	slices.Sort(stale)

	if len(unexpected) == 0 && len(stale) == 0 {
		return nil
	}

	var problems []string
	if len(unexpected) > 0 {
		problems = append(problems, fmt.Sprintf("unexpected %s: %s", kind, strings.Join(unexpected, ", ")))
	}
	if len(stale) > 0 {
		problems = append(problems, fmt.Sprintf("stale %s allowlist entries (remove obsolete entries): %s", kind, strings.Join(stale, ", ")))
	}
	return fmt.Errorf("%s ratchet mismatch: %s", kind, strings.Join(problems, "; "))
}

func checkKernelPurity(files []productionGoFile) error {
	const ring0Termtext = internalPrefix + "/termtext"
	var violations []string
	for _, f := range files {
		switch {
		case strings.HasPrefix(f.relPath, "internal/termtext/"):
			for _, imp := range f.imports {
				if matchesPackagePrefix(imp, internalPrefix) || matchesPackagePrefix(imp, cmdPrefix) {
					violations = append(violations, fmt.Sprintf("%s imports %q", f.relPath, imp))
				}
			}
		case strings.HasPrefix(f.relPath, "internal/core/"):
			for _, imp := range f.imports {
				if imp == ring0Termtext {
					continue
				}
				if matchesPackagePrefix(imp, internalPrefix) || matchesPackagePrefix(imp, cmdPrefix) {
					violations = append(violations, fmt.Sprintf("%s imports %q", f.relPath, imp))
				}
			}
		}
	}
	slices.Sort(violations)
	if len(violations) > 0 {
		return fmt.Errorf("internal/core kernel purity violations: %s", strings.Join(violations, "; "))
	}
	return nil
}

func checkCrossPluginRatchet(files []productionGoFile, allowed map[string]struct{}) error {
	observed := make(map[string]struct{})
	for _, f := range files {
		sourcePlugin, ok := pluginNameFromRelPath(f.relPath)
		if !ok {
			continue
		}
		for _, imp := range f.imports {
			targetRest, ok := strings.CutPrefix(imp, pluginsImportPrefix)
			if !ok {
				continue
			}
			targetPlugin, _, _ := strings.Cut(targetRest, "/")
			if targetPlugin == "" || targetPlugin == sourcePlugin {
				continue
			}
			edge := sourcePlugin + " -> " + targetPlugin
			observed[edge] = struct{}{}
		}
	}
	return compareRatchetSet("cross-plugin edges", observed, allowed)
}

func checkPluginExtensionsRatchet(files []productionGoFile, allowed map[string]struct{}) error {
	observed := make(map[string]struct{})
	for _, f := range files {
		plugin, ok := pluginNameFromRelPath(f.relPath)
		if !ok {
			continue
		}
		for _, imp := range f.imports {
			if matchesPackagePrefix(imp, extensionsImportPath) {
				observed[plugin] = struct{}{}
			}
		}
	}
	return compareRatchetSet("plugin-to-extensions imports", observed, allowed)
}

func checkProductionFileLineBudget(files []productionGoFile, defaultLimit int, exceptions map[string]int) error {
	var violations []string
	for _, f := range files {
		limit := defaultLimit
		if override, ok := exceptions[f.relPath]; ok {
			limit = override
		}
		if f.lines > limit {
			violations = append(violations, fmt.Sprintf("%s has %d lines (budget %d)", f.relPath, f.lines, limit))
		}
	}
	slices.Sort(violations)
	if len(violations) > 0 {
		return fmt.Errorf("production file line budget exceeded: %s", strings.Join(violations, "; "))
	}
	return nil
}

func loadRepoProductionFiles(t *testing.T) []productionGoFile {
	t.Helper()
	root := findRepoRoot(t)
	files, err := scanProductionGoFiles(root)
	if err != nil {
		t.Fatalf("scan repository Go files: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("expected production Go files under %s, got none", root)
	}
	return files
}

func TestArchitectureKernelPurity(t *testing.T) {
	files := loadRepoProductionFiles(t)
	if err := checkKernelPurity(files); err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureCrossPluginRatchet(t *testing.T) {
	files := loadRepoProductionFiles(t)
	if err := checkCrossPluginRatchet(files, frozenCrossPluginEdges); err != nil {
		t.Fatal(err)
	}
}

func TestArchitecturePluginExtensionsRatchet(t *testing.T) {
	files := loadRepoProductionFiles(t)
	if err := checkPluginExtensionsRatchet(files, frozenExtensionPlugins); err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureProductionFileLineBudget(t *testing.T) {
	files := loadRepoProductionFiles(t)
	if err := checkProductionFileLineBudget(files, defaultMaxProductionFileLines, productionFileLineExceptions); err != nil {
		t.Fatal(err)
	}
}

func writeSyntheticGoFile(t *testing.T, root, relPath, content string) {
	t.Helper()
	fullPath := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", relPath, err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relPath, err)
	}
}

func TestArchitectureRatchetHelpersDeterministicFailure(t *testing.T) {
	t.Run("cross-plugin ratchet rejects new edge", func(t *testing.T) {
		dir := t.TempDir()
		writeSyntheticGoFile(t, dir, "internal/plugins/memory/p.go", `package memory
import _ "github.com/Sternrassler/s0lite/internal/plugins/mcp"
`)
		writeSyntheticGoFile(t, dir, "internal/plugins/alpha/a.go", `//go:build windows

package alpha
import _ "github.com/Sternrassler/s0lite/internal/plugins/beta"
`)
		// Test files must be ignored by production ratchet checks.
		writeSyntheticGoFile(t, dir, "internal/plugins/gamma/g_test.go", `package gamma
import _ "github.com/Sternrassler/s0lite/internal/plugins/delta"
`)

		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}
		err = checkCrossPluginRatchet(files, map[string]struct{}{"memory -> mcp": {}})
		if err == nil {
			t.Fatal("expected error for new cross-plugin edge alpha -> beta, got nil")
		}
		if !strings.Contains(err.Error(), "alpha -> beta") {
			t.Fatalf("expected error to mention alpha -> beta, got: %v", err)
		}
		if strings.Contains(err.Error(), "gamma -> delta") {
			t.Fatalf("expected test file edge gamma -> delta to be ignored, got: %v", err)
		}
	})

	t.Run("global mutable registry ratchet rejects new exported map and mutex", func(t *testing.T) {
		dir := t.TempDir()
		writeSyntheticGoFile(t, dir, "internal/plugins/demo/p.go", `package demo
import "sync"
var (
	methodsMu sync.RWMutex
	METHODS = map[string]any{}
)
`)
		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}
		locks, exportedMaps, err := collectGlobalMutableRegistries(dir, files)
		if err != nil {
			t.Fatal(err)
		}
		if err := compareRatchetSet("package-level sync locks", locks, map[string]struct{}{}); err == nil {
			t.Fatal("expected error for new package-level sync.RWMutex")
		}
		if err := compareRatchetSet("exported package-level maps", exportedMaps, map[string]struct{}{}); err == nil {
			t.Fatal("expected error for new exported package-level map")
		}
	})

	t.Run("cross-plugin ratchet rejects stale allowlist entry", func(t *testing.T) {
		dir := t.TempDir()
		writeSyntheticGoFile(t, dir, "internal/plugins/memory/p.go", `package memory
`)
		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}
		err = checkCrossPluginRatchet(files, map[string]struct{}{"memory -> mcp": {}})
		if err == nil {
			t.Fatal("expected error for stale allowlist entry memory -> mcp, got nil")
		}
		if !strings.Contains(err.Error(), "memory -> mcp") {
			t.Fatalf("expected error to mention stale entry memory -> mcp, got: %v", err)
		}
	})

	t.Run("plugin-to-extensions ratchet rejects new plugin and stale entry", func(t *testing.T) {
		dir := t.TempDir()
		writeSyntheticGoFile(t, dir, "internal/plugins/alpha/a.go", `//go:build darwin

package alpha
import _ "github.com/Sternrassler/s0lite/internal/extensions"
`)
		writeSyntheticGoFile(t, dir, "internal/plugins/beta/b.go", `package beta
import _ "github.com/Sternrassler/s0lite/internal/extensions"
`)

		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}

		// New plugin "beta" not in allowlist, and "retired" stale in allowlist.
		err = checkPluginExtensionsRatchet(files, map[string]struct{}{
			"alpha":   {},
			"retired": {},
		})
		if err == nil {
			t.Fatal("expected bidirectional ratchet failure, got nil")
		}
		msg := err.Error()
		if !strings.Contains(msg, "unexpected plugin-to-extensions imports: beta") {
			t.Fatalf("expected unexpected beta in error, got: %s", msg)
		}
		if !strings.Contains(msg, "stale plugin-to-extensions imports allowlist entries (remove obsolete entries): retired") {
			t.Fatalf("expected stale retired in error, got: %s", msg)
		}
	})

	t.Run("kernel purity rejects internal and cmd imports regardless of build tags", func(t *testing.T) {
		dir := t.TempDir()
		writeSyntheticGoFile(t, dir, "internal/core/ok.go", `package core
import _ "github.com/Sternrassler/s0lite/assets"
`)
		writeSyntheticGoFile(t, dir, "internal/core/bad_internal.go", `//go:build windows

package core
import _ "github.com/Sternrassler/s0lite/internal/tools"
`)
		writeSyntheticGoFile(t, dir, "internal/core/bad_cmd.go", `package core
import _ "github.com/Sternrassler/s0lite/cmd/s0lite"
`)
		writeSyntheticGoFile(t, dir, "internal/core/ok_test.go", `package core
import _ "github.com/Sternrassler/s0lite/internal/tools"
`)

		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}
		err = checkKernelPurity(files)
		if err == nil {
			t.Fatal("expected kernel purity error, got nil")
		}
		msg := err.Error()
		if !strings.Contains(msg, "internal/core/bad_internal.go") || !strings.Contains(msg, "internal/core/bad_cmd.go") {
			t.Fatalf("expected both bad_internal.go and bad_cmd.go in error, got: %s", msg)
		}
		if strings.Contains(msg, "ok_test.go") || strings.Contains(msg, "ok.go") {
			t.Fatalf("unexpected file reported in kernel purity error: %s", msg)
		}
	})
}

func TestArchitectureFileLineBudgetDetectsExceedingFiles(t *testing.T) {
	dir := t.TempDir()

	// Exactly 1000 lines (package + 999 comment lines) -> must pass.
	writeSyntheticGoFile(t, dir, "internal/sample/exact.go", "package sample\n"+strings.Repeat("// line\n", 999))

	// 1001 lines with a non-native build tag -> must fail.
	writeSyntheticGoFile(t, dir, "internal/sample/over.go", "//go:build customtag\npackage sample\n"+strings.Repeat("// line\n", 999))

	// 1500-line test file -> must be ignored.
	writeSyntheticGoFile(t, dir, "internal/sample/ignored_test.go", "package sample\n"+strings.Repeat("// line\n", 1499))

	// 1050-line file explicitly permitted via exception map.
	writeSyntheticGoFile(t, dir, "internal/sample/exempt.go", "package sample\n"+strings.Repeat("// line\n", 1049))

	files, err := scanProductionGoFiles(dir)
	if err != nil {
		t.Fatalf("scan synthetic repo: %v", err)
	}

	exceptions := map[string]int{
		"internal/sample/exempt.go": 1050,
	}
	err = checkProductionFileLineBudget(files, defaultMaxProductionFileLines, exceptions)
	if err == nil {
		t.Fatal("expected line budget violation for internal/sample/over.go, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "internal/sample/over.go has 1001 lines (budget 1000)") {
		t.Fatalf("expected 1001-line violation for over.go, got: %s", msg)
	}
	for _, allowedFile := range []string{"exact.go", "ignored_test.go", "exempt.go"} {
		if strings.Contains(msg, allowedFile) {
			t.Fatalf("expected %s to pass budget check, got: %s", allowedFile, msg)
		}
	}
}

func TestArchitectureNoGlobalRegistriesOrGoroutineIDHack(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)
	files, err := scanProductionGoFiles(root)
	if err != nil {
		t.Fatalf("scan production go files: %v", err)
	}

	forbiddenGlobals := map[string]struct{}{
		"Hooks":           {},
		"Commands":        {},
		"Plugins":         {},
		"Presets":         {},
		"DefaultRegistry": {},
	}
	forbiddenSymbols := map[string]struct{}{
		"currentGoroutineID": {},
		"activePluginScopes": {},
	}
	allowedInitFiles := map[string]struct{}{
		"internal/core/config.go": {}, // CaptureStartedEnv beim Prozessstart
	}

	var violations []string
	fset := token.NewFileSet()
	for _, f := range files {
		raw, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.relPath)))
		if readErr != nil {
			t.Fatalf("read %s: %v", f.relPath, readErr)
		}
		parsed, parseErr := parser.ParseFile(fset, f.relPath, raw, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", f.relPath, parseErr)
		}
		for _, decl := range parsed.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, name := range vs.Names {
						if _, bad := forbiddenGlobals[name.Name]; bad {
							violations = append(violations, fmt.Sprintf("%s: verbotene globale Registry-Variable %s", f.relPath, name.Name))
						}
						if _, bad := forbiddenSymbols[name.Name]; bad {
							violations = append(violations, fmt.Sprintf("%s: verbotenes Symbol %s", f.relPath, name.Name))
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "init" {
					if _, ok := allowedInitFiles[f.relPath]; !ok {
						violations = append(violations, fmt.Sprintf("%s: unerlaubte init()-Funktion", f.relPath))
					}
				}
				if _, bad := forbiddenSymbols[d.Name.Name]; bad {
					violations = append(violations, fmt.Sprintf("%s: verbotene Funktion %s", f.relPath, d.Name.Name))
				}
			}
		}
	}
	if len(violations) > 0 {
		slices.Sort(violations)
		t.Fatalf("Architektur-Verstoß (globale Registries / init / Goroutine-ID-Hack):\n%s", strings.Join(violations, "\n"))
	}

	locks, exportedMaps, err := collectGlobalMutableRegistries(root, files)
	if err != nil {
		t.Fatal(err)
	}
	if err := compareRatchetSet("package-level sync locks", locks, frozenGlobalSyncLocks); err != nil {
		t.Fatal(err)
	}
	if err := compareRatchetSet("exported package-level maps", exportedMaps, frozenExportedGlobalMaps); err != nil {
		t.Fatal(err)
	}
}
func isSyncLockExpr(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != "sync" {
		return false
	}
	switch sel.Sel.Name {
	case "Mutex", "RWMutex", "Map":
		return true
	default:
		return false
	}
}

func isMapVarSpec(vs *ast.ValueSpec, idx int) bool {
	if _, ok := vs.Type.(*ast.MapType); ok {
		return true
	}
	if idx >= len(vs.Values) {
		return false
	}
	switch val := vs.Values[idx].(type) {
	case *ast.CompositeLit:
		_, ok := val.Type.(*ast.MapType)
		return ok
	case *ast.CallExpr:
		if fn, ok := val.Fun.(*ast.Ident); ok && fn.Name == "make" && len(val.Args) > 0 {
			_, isMap := val.Args[0].(*ast.MapType)
			return isMap
		}
	}
	return false
}

func collectGlobalMutableRegistries(root string, files []productionGoFile) (locks, exportedMaps map[string]struct{}, err error) {
	locks = make(map[string]struct{})
	exportedMaps = make(map[string]struct{})
	fset := token.NewFileSet()
	for _, f := range files {
		raw, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.relPath)))
		if readErr != nil {
			return nil, nil, fmt.Errorf("read %s: %w", f.relPath, readErr)
		}
		parsed, parseErr := parser.ParseFile(fset, f.relPath, raw, 0)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", f.relPath, parseErr)
		}
		for _, decl := range parsed.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for idx, name := range vs.Names {
					key := f.relPath + ":" + name.Name
					if isSyncLockExpr(vs.Type) {
						locks[key] = struct{}{}
					}
					if ast.IsExported(name.Name) && isMapVarSpec(vs, idx) {
						exportedMaps[key] = struct{}{}
					}
				}
			}
		}
	}
	return locks, exportedMaps, nil
}

// TestArchitectureHookContract erzwingt, dass Produktionscode Hook-Namen
// ausschließlich über die kanonischen Konstanten in internal/core/hook_names.go
// registriert und aufruft (keine rohen String-Literale).
func TestArchitectureHookContract(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()

	hookNamesPath := filepath.Join(root, "internal", "core", "hook_names.go")
	hookFile, err := parser.ParseFile(fset, hookNamesPath, nil, 0)
	if err != nil {
		t.Fatalf("parse hook_names.go: %v", err)
	}

	canonicalConsts := make(map[string]string)
	seenValues := make(map[string]string)
	for _, decl := range hookFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, "Hook") {
					continue
				}
				if i >= len(vs.Values) {
					t.Fatalf("hook_names.go: Konstante %s ohne expliziten Wert", ident.Name)
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("hook_names.go: Konstante %s muss ein String-Literal sein", ident.Name)
				}
				val, unqErr := strconv.Unquote(lit.Value)
				if unqErr != nil || strings.TrimSpace(val) == "" {
					t.Fatalf("hook_names.go: Konstante %s hat ungültigen Wert %s", ident.Name, lit.Value)
				}
				if prev, dup := seenValues[val]; dup {
					t.Fatalf("hook_names.go: doppelter Hook-Wert %q (%s und %s)", val, prev, ident.Name)
				}
				seenValues[val] = ident.Name
				canonicalConsts[ident.Name] = val
			}
		}
	}
	if len(canonicalConsts) == 0 {
		t.Fatal("hook_names.go definiert keine Hook*-Konstanten")
	}

	files := loadRepoProductionFiles(t)

	var violations []string
	for _, f := range files {
		if f.relPath == "internal/core/hook_names.go" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.relPath)))
		if readErr != nil {
			t.Fatalf("read %s: %v", f.relPath, readErr)
		}
		parsed, parseErr := parser.ParseFile(fset, f.relPath, raw, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", f.relPath, parseErr)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ce.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			var argIdx int
			switch sel.Sel.Name {
			case "Before", "After", "Wrap":
				if len(ce.Args) != 3 {
					return true
				}
				argIdx = 0
			case "Invoke":
				if len(ce.Args) < 2 {
					return true
				}
				argIdx = 0
			case "InvokeContext":
				if len(ce.Args) < 3 {
					return true
				}
				argIdx = 1
			default:
				return true
			}
			if argIdx >= len(ce.Args) {
				return true
			}
			arg := ce.Args[argIdx]
			if lit, isLit := arg.(*ast.BasicLit); isLit && lit.Kind == token.STRING {
				pos := fset.Position(ce.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: %s verwendet rohes String-Literal %s statt core.Hook*-Konstante", f.relPath, pos.Line, sel.Sel.Name, lit.Value))
			}
			return true
		})
	}
	if len(violations) > 0 {
		slices.Sort(violations)
		t.Fatalf("Architektur-Verstoß (Hook-Vertrag — rohe Hook-Namen im Produktionscode):\n%s", strings.Join(violations, "\n"))
	}
}

// TestArchitectureExtensionsLayering erzwingt die gerichtete Schichtung innerhalb
// von internal/extensions/... sowie internal/plugins/review/{gitscope,shellguard}:
//   - internal/extensions/tui: reines Blattpaket ohne Import auf Geschwister/Wurzel
//   - internal/extensions/session: darf nur internal/extensions/tui importieren
//   - internal/extensions: darf nur internal/extensions/tui importieren
//   - internal/extensions/compact: darf nur internal/extensions und internal/extensions/tui importieren
//   - internal/plugins/review/gitscope: darf nicht review oder shellguard importieren
//   - internal/plugins/review/shellguard: darf nur gitscope importieren, nicht review
func TestArchitectureExtensionsLayering(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)
	files, err := scanProductionGoFiles(root)
	if err != nil {
		t.Fatalf("scan production go files: %v", err)
	}

	allowedInternal := map[string]map[string]bool{
		"github.com/Sternrassler/s0lite/internal/extensions/tui": {},
		"github.com/Sternrassler/s0lite/internal/extensions/session": {
			"github.com/Sternrassler/s0lite/internal/extensions/tui": true,
		},
		"github.com/Sternrassler/s0lite/internal/extensions": {
			"github.com/Sternrassler/s0lite/internal/extensions/tui": true,
		},
		"github.com/Sternrassler/s0lite/internal/extensions/compact": {
			"github.com/Sternrassler/s0lite/internal/extensions":     true,
			"github.com/Sternrassler/s0lite/internal/extensions/tui": true,
		},
		"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope": {},
		"github.com/Sternrassler/s0lite/internal/plugins/review/cascade": {
			"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope": true,
		},
		"github.com/Sternrassler/s0lite/internal/plugins/review/shellguard": {
			"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope": true,
		},
	}

	var violations []string
	for _, f := range files {
		pkgPath := "github.com/Sternrassler/s0lite/" + filepath.ToSlash(filepath.Dir(f.relPath))
		allowed, tracked := allowedInternal[pkgPath]
		if !tracked {
			continue
		}
		isReviewSub := strings.HasPrefix(pkgPath, "github.com/Sternrassler/s0lite/internal/plugins/review/")
		for _, imp := range f.imports {
			if isReviewSub {
				if matchesPackagePrefix(imp, "github.com/Sternrassler/s0lite/internal/plugins/review") && !allowed[imp] {
					violations = append(violations, fmt.Sprintf("%s (%s) -> %s", f.relPath, pkgPath, imp))
				}
				continue
			}
			if matchesPackagePrefix(imp, extensionsImportPath) && !allowed[imp] {
				violations = append(violations, fmt.Sprintf("%s (%s) -> %s", f.relPath, pkgPath, imp))
			}
		}
	}
	if len(violations) > 0 {
		slices.Sort(violations)
		t.Fatalf("Architektur-Verstoß (Subpaket-Schichtung verletzt):\n%s", strings.Join(violations, "\n"))
	}
}

func formatReceiverTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		inner := formatReceiverTypeName(t.X)
		if inner != "" {
			return "(*" + inner + ")"
		}
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return formatReceiverTypeName(t.X)
	case *ast.IndexListExpr:
		return formatReceiverTypeName(t.X)
	}
	return ""
}

func formatFuncDeclKey(relPath string, fn *ast.FuncDecl) string {
	name := fn.Name.Name
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		if recv := formatReceiverTypeName(fn.Recv.List[0].Type); recv != "" {
			name = recv + "." + name
		}
	}
	return relPath + ":" + name
}

func checkProductionFuncLineRatchet(root string, files []productionGoFile, maxLines int, allowed map[string]struct{}) error {
	fset := token.NewFileSet()
	observed := make(map[string]struct{})
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.relPath)))
		if err != nil {
			return fmt.Errorf("read %s: %w", f.relPath, err)
		}
		parsed, err := parser.ParseFile(fset, f.relPath, raw, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", f.relPath, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			lines := fset.PositionFor(fn.End(), false).Line - fset.PositionFor(fn.Pos(), false).Line + 1
			if lines > maxLines {
				observed[formatFuncDeclKey(f.relPath, fn)] = struct{}{}
			}
		}
	}
	return compareRatchetSet(fmt.Sprintf("oversized production functions (>%d lines)", maxLines), observed, allowed)
}

func checkTestGoHygiene(root string, maxFileLines int) error {
	fset := token.NewFileSet()
	var violations []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("relative path for %s: %w", path, err)
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if relSlash != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", relSlash, err)
		}
		if lines := countLines(raw); lines > maxFileLines {
			violations = append(violations, fmt.Sprintf("%s has %d lines (test file budget %d)", relSlash, lines, maxFileLines))
		}
		parsed, err := parser.ParseFile(fset, path, raw, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", relSlash, err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			if chronologicalRoundTestRe.MatchString(fn.Name.Name) {
				violations = append(violations, fmt.Sprintf("%s:%s uses chronological RoundN naming instead of domain specification", relSlash, fn.Name.Name))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(violations)
	if len(violations) > 0 {
		return fmt.Errorf("test hygiene violations: %s", strings.Join(violations, "; "))
	}
	return nil
}

func TestArchitectureProductionFuncLineRatchet(t *testing.T) {
	root := findRepoRoot(t)
	files := loadRepoProductionFiles(t)
	if err := checkProductionFuncLineRatchet(root, files, defaultMaxProductionFuncLines, frozenOversizedProductionFuncs); err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureTestHygiene(t *testing.T) {
	root := findRepoRoot(t)
	if err := checkTestGoHygiene(root, defaultMaxTestFileLines); err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureAntiSlopFitnessDetectors(t *testing.T) {
	t.Run("production function line ratchet rejects new oversized func and stale allowlist entry", func(t *testing.T) {
		dir := t.TempDir()
		body := strings.Repeat("\t_ = 1\n", 8)
		writeSyntheticGoFile(t, dir, "internal/foo/bar.go", "package foo\n\nfunc Huge() {\n"+body+"}\n")
		files, err := scanProductionGoFiles(dir)
		if err != nil {
			t.Fatalf("scan synthetic repo: %v", err)
		}
		err = checkProductionFuncLineRatchet(dir, files, 5, map[string]struct{}{
			"internal/foo/old.go:Retired": {},
		})
		if err == nil {
			t.Fatal("expected ratchet error, got nil")
		}
		if !strings.Contains(err.Error(), "internal/foo/bar.go:Huge") || !strings.Contains(err.Error(), "internal/foo/old.go:Retired") {
			t.Fatalf("unexpected ratchet error: %v", err)
		}
	})

	t.Run("test hygiene rejects oversized test monolith and chronological RoundN test names", func(t *testing.T) {
		dir := t.TempDir()
		src := "package foo\n\nimport \"testing\"\n\nfunc TestGuardRound4Bypass(t *testing.T) {\n" + strings.Repeat("\t_ = t\n", 10) + "}\n"
		writeSyntheticGoFile(t, dir, "internal/foo/guard_test.go", src)
		err := checkTestGoHygiene(dir, 10)
		if err == nil {
			t.Fatal("expected test hygiene error, got nil")
		}
		if !strings.Contains(err.Error(), "test file budget 10") || !strings.Contains(err.Error(), "TestGuardRound4Bypass") {
			t.Fatalf("unexpected test hygiene error: %v", err)
		}
	})
}

// TestArchitecturePackageSizeBudgets erzwingt die ADR-0005-Paketbudgets
// (maximal 20 Produktionsdateien und maximal 10.000 Produktions-LOC je Go-Paket).
func TestArchitecturePackageSizeBudgets(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)
	files, err := scanProductionGoFiles(root)
	if err != nil {
		t.Fatalf("scan production go files: %v", err)
	}
	if err := checkPackageSizeBudgets(files, defaultMaxPackageProdFiles, defaultMaxPackageProdLines); err != nil {
		t.Fatalf("Architektur-Verstoß (ADR-0005 Paketgrößen-Budget):\n%v", err)
	}
}

func checkPackageSizeBudgets(files []productionGoFile, maxFiles, maxLines int) error {
	type pkgStat struct {
		files int
		lines int
	}
	stats := make(map[string]*pkgStat)
	for _, f := range files {
		dir := filepath.ToSlash(filepath.Dir(f.relPath))
		st := stats[dir]
		if st == nil {
			st = &pkgStat{}
			stats[dir] = st
		}
		st.files++
		st.lines += f.lines
	}
	var dirs []string
	for dir := range stats {
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	var violations []string
	for _, dir := range dirs {
		st := stats[dir]
		if st.files > maxFiles {
			violations = append(violations, fmt.Sprintf("%s has %d production files (budget %d)", dir, st.files, maxFiles))
		}
		if st.lines > maxLines {
			violations = append(violations, fmt.Sprintf("%s has %d production lines (budget %d)", dir, st.lines, maxLines))
		}
	}
	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "\n"))
	}
	return nil
}

// TestArchitectureMapStringAnyRatchet begrenzt untypisierte map[string]any-AST-Knoten
// im Produktionscode (außerhalb examples/), um neuen Stringly-Typed-Drift zu verhindern.
func TestArchitectureMapStringAnyRatchet(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)
	files, err := scanProductionGoFiles(root)
	if err != nil {
		t.Fatalf("scan production go files: %v", err)
	}
	fset := token.NewFileSet()
	total := 0
	for _, f := range files {
		if strings.HasPrefix(f.relPath, "examples/") {
			continue
		}
		parsed, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(f.relPath)), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f.relPath, err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			mt, ok := n.(*ast.MapType)
			if !ok {
				return true
			}
			keyIdent, ok := mt.Key.(*ast.Ident)
			if !ok || keyIdent.Name != "string" {
				return true
			}
			switch v := mt.Value.(type) {
			case *ast.Ident:
				if v.Name == "any" {
					total++
				}
			case *ast.InterfaceType:
				if v.Methods == nil || len(v.Methods.List) == 0 {
					total++
				}
			}
			return true
		})
	}
	if total > maxProductionMapStringAnyASTNode {
		t.Fatalf("map[string]any AST ratchet exceeded: observed %d > budget %d (use core.DecodeSection[T] or typed structs)", total, maxProductionMapStringAnyASTNode)
	}
}

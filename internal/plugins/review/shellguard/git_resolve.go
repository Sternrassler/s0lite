package shellguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func pathHasDotDotSegment(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}

func resolvePhysicalDirStep(baseDir, target string) (string, error) {
	cur := filepath.Clean(baseDir)
	if resolved, err := filepath.EvalSymlinks(cur); err == nil && strings.TrimSpace(resolved) != "" {
		cur = filepath.Clean(resolved)
	}
	if filepath.IsAbs(target) {
		cur = string(filepath.Separator)
	}
	for seg := range strings.SplitSeq(target, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, seg)
			resolved, err := filepath.EvalSymlinks(next)
			if err != nil {
				return "", err
			}
			info, statErr := os.Stat(resolved)
			if statErr != nil {
				return "", statErr
			}
			if !info.IsDir() {
				return "", fmt.Errorf("%q ist kein Verzeichnis", next)
			}
			cur = filepath.Clean(resolved)
		}
	}
	info, err := os.Stat(cur)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q ist kein Verzeichnis", cur)
	}
	return cur, nil
}

// CheckInheritedProcessEnv prüft geerbte Umgebungsvariablen des s0lite-Prozesses
// (nicht Laufzeit-Mutationen innerhalb einer bereits laufenden Terminal-Shell,
// z. B. vor einem Moduswechsel auf enforce).
func CheckInheritedProcessEnv(isGh bool, hasRelativeCd bool) string {
	gitVars := []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_COMMON_DIR",
		"GIT_INDEX_FILE",
		"GIT_NAMESPACE",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_EXEC_PATH",
		"GIT_CONFIG",
		"GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_PARAMETERS",
		"GIT_CONFIG_COUNT",
	}
	for _, key := range gitVars {
		if val, ok := os.LookupEnv(key); ok && strings.TrimSpace(val) != "" {
			return fmt.Sprintf("geerbte Prozess-Umgebungsvariable %s ist im Modus enforce für Delivery-Kommandos blockiert", key)
		}
	}
	if hasRelativeCd {
		if val, ok := os.LookupEnv("CDPATH"); ok && val != "" {
			return "geerbte Prozess-Umgebungsvariable CDPATH ist im Modus enforce bei relativem cd vor Delivery-Kommandos blockiert"
		}
	}
	if isGh {
		for _, key := range []string{"GH_REPO", "GH_CONFIG_DIR", "GH_HOST"} {
			if val, ok := os.LookupEnv(key); ok && strings.TrimSpace(val) != "" {
				return fmt.Sprintf("geerbte Prozess-Umgebungsvariable %s ist im Modus enforce für gh-Delivery-Kommandos blockiert", key)
			}
		}
	}
	return ""
}

// gitConfigQueryEnv liefert die minimale Umgebung für Git-Konfigurationsabfragen
// auf Basis der s0lite-Prozessumgebung (HOME, XDG_CONFIG_HOME, PATH). Etwaige
// zuvor außerhalb von enforce in der PTY-Shell geänderte Werte werden nicht aus
// der Shell ausgelesen; beim Wechsel auf enforce empfiehlt sich ein Shell-Reset.
func gitConfigQueryEnv() []string {
	env := make([]string, 0, 6)
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	env = append(env,
		"LANG=C",
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

func queryGitConfigValues(ctx context.Context, dir string, args ...string) ([]string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fullArgs := append([]string{"config", "--includes", "--null"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitConfigQueryEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(stderr.String()))
	}
	raw := strings.TrimSuffix(stdout.String(), "\x00")
	if raw == "" {
		return []string{""}, true, nil
	}
	return strings.Split(raw, "\x00"), true, nil
}

type gitConfigScopedEntry struct {
	Scope    string
	Key      string
	Value    string
	HasValue bool
}

func queryGitConfigScopedEntries(ctx context.Context, dir string) ([]gitConfigScopedEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fullArgs := []string{"config", "--includes", "--null", "--show-scope", "--list"}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitConfigQueryEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(stderr.String()))
	}
	raw := stdout.String()
	if raw == "" {
		return nil, nil
	}
	if !strings.HasSuffix(raw, "\x00") {
		return nil, fmt.Errorf("unerwartete Ausgabe von git %s ohne NUL-Abschluss", strings.Join(fullArgs, " "))
	}
	parts := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	if len(parts)%2 != 0 {
		return nil, fmt.Errorf("unerwartete Feldanzahl (%d) in git %s", len(parts), strings.Join(fullArgs, " "))
	}
	entries := make([]gitConfigScopedEntry, 0, len(parts)/2)
	for i := 0; i < len(parts); i += 2 {
		scope := strings.ToLower(strings.TrimSpace(parts[i]))
		key, val, hasVal := strings.Cut(parts[i+1], "\n")
		keyLower := strings.ToLower(strings.TrimSpace(key))
		if keyLower == "" {
			continue
		}
		entries = append(entries, gitConfigScopedEntry{
			Scope:    scope,
			Key:      keyLower,
			Value:    val,
			HasValue: hasVal,
		})
	}
	return entries, nil
}

func queryGitConfigValue(ctx context.Context, dir string, args ...string) (string, bool, error) {
	vals, found, err := queryGitConfigValues(ctx, dir, args...)
	if err != nil || !found || len(vals) == 0 {
		return "", found, err
	}
	return vals[len(vals)-1], true, nil
}

func QueryGitExecPath(ctx context.Context, dir string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "--exec-path")
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitConfigQueryEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func IsExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func pathHasRelativeEntries() bool {
	pathEnv, hasPath := os.LookupEnv("PATH")
	if !hasPath {
		return false
	}
	for entry := range strings.SplitSeq(pathEnv, string(os.PathListSeparator)) {
		if entry == "" || !filepath.IsAbs(entry) {
			return true
		}
	}
	return false
}

func gitSubcommandSearchDependsOnDir(ctx context.Context) bool {
	if pathHasRelativeEntries() {
		return true
	}
	if execPath := QueryGitExecPath(ctx, ""); execPath != "" {
		for execDir := range strings.SplitSeq(execPath, string(os.PathListSeparator)) {
			if execDir != "" && !filepath.IsAbs(execDir) {
				return true
			}
		}
	}
	return false
}

func FindGitSubcommandBinary(ctx context.Context, dir, sub string) (string, bool) {
	if strings.TrimSpace(sub) == "" || strings.ContainsAny(sub, "/\\") {
		return "", false
	}
	binName := "git-" + sub
	cleanDir := strings.TrimSpace(dir)
	if execPath := QueryGitExecPath(ctx, cleanDir); execPath != "" {
		for execDir := range strings.SplitSeq(execPath, string(os.PathListSeparator)) {
			if execDir == "" {
				continue
			}
			searchDir := execDir
			if !filepath.IsAbs(searchDir) {
				if cleanDir == "" {
					continue
				}
				searchDir = filepath.Join(cleanDir, searchDir)
			}
			candidate := filepath.Join(searchDir, binName)
			if IsExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	pathEnv, hasPath := os.LookupEnv("PATH")
	if !hasPath {
		pathEnv = "/usr/bin" + string(os.PathListSeparator) + "/bin"
	}
	for entry := range strings.SplitSeq(pathEnv, string(os.PathListSeparator)) {
		searchDir := entry
		if searchDir == "" {
			if !hasPath {
				continue
			}
			searchDir = "."
		}
		if !filepath.IsAbs(searchDir) {
			if cleanDir == "" {
				continue
			}
			searchDir = filepath.Join(cleanDir, searchDir)
		}
		candidate := filepath.Join(searchDir, binName)
		if IsExecutableFile(candidate) {
			return candidate, true
		}
	}
	return "", false
}

func isGitBuiltinSubcommand(ctx context.Context, dir, sub string) bool {
	if sub == "" || strings.ContainsAny(sub, " \t\n\r\v\f/\\") {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "--list-cmds=builtins")
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitConfigQueryEnv()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.TrimSpace(line) == sub {
			return true
		}
	}
	return false
}

// isValidGitAliasConfigKey prüft, ob "alias."+sub ein syntaktisch gültiger
// Git-Konfigurationsschlüssel gemäß Gits git_config_parse_key ist: kein NUL oder
// Zeilenumbruch, und der Variablenname (nach dem letzten '.') beginnt mit einem
// ASCII-Buchstaben und besteht nur aus ASCII-Alphanumerika oder '-'.
func isValidGitAliasConfigKey(sub string) bool {
	if sub == "" || strings.ContainsAny(sub, "\x00\n") {
		return false
	}
	varName := sub
	if lastDot := strings.LastIndexByte(sub, '.'); lastDot >= 0 {
		varName = sub[lastDot+1:]
	}
	if varName == "" {
		return false
	}
	first := varName[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return false
	}
	for i := 1; i < len(varName); i++ {
		c := varName[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

const maxGitAliasDepth = 8

func isGitAliasSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// parseGitAliasWords zerlegt einen nicht-Shell-Git-Alias gemäß Git-Argumentsemantik
// (analog zu Gits split_cmdline: Whitespace-Trennung, '...' ohne Backslash-Escapes,
// "..." mit Backslash-Escapes sowie Backslash-Escapes außerhalb von Quotes; keine
// Shell-Umleitungen, Kommentare, Pipes oder Substitutionen).
func parseGitAliasWords(aliasName, aliasVal string) ([]shellWord, string) {
	trimmedLeft := strings.TrimLeft(aliasVal, " \t\n\r\v\f")
	if trimmedLeft == "" {
		return nil, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}
	if strings.HasPrefix(trimmedLeft, "!") {
		return nil, fmt.Sprintf("Git-Shell-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}

	var words []shellWord
	var cur strings.Builder
	var quoted byte
	inToken := false
	anyQuoted := false
	hasWildcard := false

	flush := func() {
		if !inToken {
			return
		}
		words = append(words, shellWord{
			value:       cur.String(),
			anyQuoted:   anyQuoted,
			hasWildcard: hasWildcard,
		})
		cur.Reset()
		inToken = false
		anyQuoted = false
		hasWildcard = false
	}

	n := len(trimmedLeft)
	for i := 0; i < n; i++ {
		c := trimmedLeft[i]
		if quoted == 0 && isGitAliasSpace(c) {
			flush()
			continue
		}
		if quoted == 0 && (c == '\'' || c == '"') {
			quoted = c
			inToken = true
			anyQuoted = true
			continue
		}
		if quoted != 0 && c == quoted {
			quoted = 0
			continue
		}
		inToken = true
		if c == '\\' && quoted != '\'' {
			i++
			if i >= n {
				return nil, fmt.Sprintf("Git-Alias alias.%s konnte im Modus enforce nicht sicher aufgelöst werden", aliasName)
			}
			c = trimmedLeft[i]
		}
		if c == '*' || c == '?' || c == '[' {
			hasWildcard = true
		}
		cur.WriteByte(c)
	}
	if quoted != 0 {
		return nil, fmt.Sprintf("Git-Alias alias.%s konnte im Modus enforce nicht sicher aufgelöst werden", aliasName)
	}
	flush()
	if len(words) == 0 {
		return nil, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}
	return words, ""
}

func lookupConfiguredGitAliasValue(ctx context.Context, curCwd, sub, subKey string, inlineAliases map[string]string) (string, string) {
	if binPath, ok := FindGitSubcommandBinary(ctx, curCwd, sub); ok {
		return "", fmt.Sprintf("externes Git-Subkommando %q (%s) ist im Modus enforce blockiert", "git "+sub, binPath)
	}
	if isGitBuiltinSubcommand(ctx, curCwd, sub) {
		return "", fmt.Sprintf("unbekanntes Git-Subkommando %q (nicht freigegebenes Builtin) ist im Modus enforce blockiert", sub)
	}
	if aliasVal, found := inlineAliases[subKey]; found {
		return aliasVal, ""
	}
	if !isValidGitAliasConfigKey(sub) {
		return "", fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub)
	}
	aliasVal, found, err := queryGitConfigValue(ctx, curCwd, "--get", "alias."+sub)
	if err != nil {
		return "", fmt.Sprintf("Git-Alias alias.%s konnte nicht geprüft werden: %v", sub, err)
	}
	if !found {
		return "", fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub)
	}
	return aliasVal, ""
}

func resolveConfiguredGitAlias(ctx context.Context, effectiveCwd string, intent *DeliveryIntent) (*DeliveryIntent, bool, []DirChange, string) {
	visited := maps.Clone(intent.GitAliasVisited)
	if visited == nil {
		visited = make(map[string]bool)
	}
	inlineAliases := maps.Clone(intent.GitInlineAliases)
	curSub := intent.GitSubcommand
	curArgs := intent.GitSubArgs
	curCwd := effectiveCwd
	var extraDirs []DirChange
	forbiddenOpt := intent.GitForbiddenOpt

	for depth := intent.GitAliasDepth; depth < maxGitAliasDepth; depth++ {
		if strings.TrimSpace(curSub) == "" {
			return nil, false, nil, "leeres git-Subkommando ist im Modus enforce blockiert"
		}
		sub := curSub
		if isBlockedGitDeliverySubcommand(sub) {
			return nil, false, nil, fmt.Sprintf("git %s ist im Modus enforce blockiert", sub)
		}
		subKey := strings.ToLower(sub)
		if visited[subKey] {
			return nil, false, nil, fmt.Sprintf("zyklischer Git-Alias alias.%s ist im Modus enforce blockiert", sub)
		}
		visited[subKey] = true

		aliasVal, lookupReason := lookupConfiguredGitAliasValue(ctx, curCwd, sub, subKey, inlineAliases)
		if lookupReason != "" {
			return nil, false, nil, lookupReason
		}

		aliasWords, parseReason := parseGitAliasWords(sub, aliasVal)
		if parseReason != "" {
			return nil, false, nil, parseReason
		}

		expandedArgs := make([]shellWord, 0, len(aliasWords)+len(curArgs))
		expandedArgs = append(expandedArgs, aliasWords...)
		expandedArgs = append(expandedArgs, curArgs...)

		res := analyzeGitCommandWithAliases(intent.GitAssigns, nil, expandedArgs, false, inlineAliases, visited, depth+1)
		if res.reason != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", sub, res.reason)
		}
		if res.forbiddenOptReason != "" && forbiddenOpt == "" {
			forbiddenOpt = res.forbiddenOptReason
		}
		for _, dc := range res.dirChanges {
			nextDir, dirErr := resolvePhysicalDirStep(curCwd, dc.Path)
			if dirErr != nil {
				return nil, false, nil, fmt.Sprintf("git %s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", intent.GitSubcommand, dc.Path)
			}
			curCwd = nextDir
			extraDirs = append(extraDirs, dc)
		}

		if res.pendingAlias {
			curSub = res.gitSubcommand
			curArgs = res.gitSubArgs
			if len(res.inlineAliases) > 0 {
				inlineAliases = maps.Clone(res.inlineAliases)
			}
			if len(res.aliasVisited) > 0 {
				visited = maps.Clone(res.aliasVisited)
			}
			if res.aliasDepth > depth+1 {
				depth = res.aliasDepth - 1
			}
			continue
		}
		if !res.isDelivery {
			return nil, false, nil, ""
		}
		if forbiddenOpt != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", intent.GitSubcommand, forbiddenOpt)
		}
		if envErr := hasForbiddenGitEnv(intent.GitAssigns); envErr != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", intent.GitSubcommand, envErr)
		}

		resolved := &DeliveryIntent{
			CommandLabel:        fmt.Sprintf("git %s (Alias -> git push)", intent.GitSubcommand),
			DirChanges:          intent.DirChanges,
			TargetRef:           res.targetRef,
			IsGitPush:           true,
			ImplicitPushRefspec: res.implicitPushRefspec,
			PushRemote:          res.pushRemote,
			PushSafeRecurse:     res.pushSafeRecurse,
			PushNoFollowTags:    res.pushNoFollowTags,
			PushNoVerify:        res.pushNoVerify,
		}
		return resolved, true, extraDirs, ""
	}
	return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s überschreitet die maximale Rekursionstiefe im Modus enforce", intent.GitSubcommand)
}

func resolveEffectiveGitPushRemote(ctx context.Context, repoRoot, explicitRemote string) (string, string, string) {
	curBranch := ""
	if curRaw, branchErr := gitscope.RunGit(ctx, repoRoot, "symbolic-ref", "--short", "-q", "HEAD"); branchErr == nil {
		curBranch = strings.TrimSpace(string(curRaw))
	}

	if remote := strings.TrimSpace(explicitRemote); remote != "" {
		return remote, curBranch, ""
	}
	var keys []string
	if curBranch != "" {
		keys = append(keys, "branch."+curBranch+".pushRemote")
	}
	keys = append(keys, "remote.pushDefault")
	if curBranch != "" {
		keys = append(keys, "branch."+curBranch+".remote")
	}
	for _, key := range keys {
		val, found, err := queryGitConfigValue(ctx, repoRoot, "--get", key)
		if err != nil {
			return "", curBranch, fmt.Sprintf("%s konnte nicht geprüft werden: %v", key, err)
		}
		if found && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val), curBranch, ""
		}
	}
	return "origin", curBranch, ""
}

func checkGitPushRepoConfig(ctx context.Context, repoRoot string, intent *DeliveryIntent) (string, string) {
	if !intent.PushSafeRecurse {
		if subVal, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "push.recurseSubmodules"); err != nil {
			return "", fmt.Sprintf("push.recurseSubmodules konnte nicht geprüft werden: %v", err)
		} else if found {
			mode := strings.ToLower(strings.TrimSpace(subVal))
			switch mode {
			case "", "no", "false", "0", "off", "check":
			default:
				return "", fmt.Sprintf("git push mit push.recurseSubmodules=%q ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert", subVal)
			}
		}
		if subRecVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "submodule.recurse"); err != nil {
			return "", fmt.Sprintf("submodule.recurse konnte nicht geprüft werden: %v", err)
		} else if found && strings.EqualFold(strings.TrimSpace(subRecVal), "true") {
			return "", "git push mit submodule.recurse=true ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert"
		}
	}

	if !intent.PushNoFollowTags {
		if ftVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "push.followTags"); err != nil {
			return "", fmt.Sprintf("push.followTags konnte nicht geprüft werden: %v", err)
		} else if found && strings.EqualFold(strings.TrimSpace(ftVal), "true") {
			return "", "git push mit push.followTags=true ist im Modus enforce wegen zusätzlicher Tag-Refs blockiert"
		}
	}

	scopedEntries, scopedErr := queryGitConfigScopedEntries(ctx, repoRoot)
	if scopedErr != nil {
		return "", fmt.Sprintf("repo-lokale/Worktree-Git-Konfiguration konnte nicht geprüft werden: %v", scopedErr)
	}
	for _, entry := range scopedEntries {
		switch entry.Scope {
		case "system", "global":
			continue
		default:
			if isCommandExecutingGitConfigKey(entry.Key) {
				return "", fmt.Sprintf("repo-lokale kommando-ausführende Git-Konfiguration %q (Scope %s) ist bei git push im Modus enforce blockiert", entry.Key, entry.Scope)
			}
		}
	}

	remote, _, remoteErr := resolveEffectiveGitPushRemote(ctx, repoRoot, intent.PushRemote)
	if remoteErr != "" {
		return "", remoteErr
	}
	if remote != "" && !looksLikeRemoteURL(remote) && !strings.ContainsAny(remote, `/\`) {
		if rpVal, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "remote."+remote+".receivepack"); err != nil {
			return "", fmt.Sprintf("remote.%s.receivepack konnte nicht geprüft werden: %v", remote, err)
		} else if found && strings.TrimSpace(rpVal) != "" {
			return "", fmt.Sprintf("remote.%s.receivepack ist bei git push im Modus enforce blockiert", remote)
		}
	}

	if !intent.PushNoVerify {
		hookPathRaw, hookErr := gitscope.RunGit(ctx, repoRoot, "rev-parse", "--git-path", "hooks/pre-push")
		if hookErr != nil {
			return "", fmt.Sprintf("Git-Hook-Pfad hooks/pre-push konnte nicht geprüft werden: %v", hookErr)
		}
		hookPath := strings.TrimSpace(string(hookPathRaw))
		if hookPath != "" {
			if !filepath.IsAbs(hookPath) {
				hookPath = filepath.Join(repoRoot, hookPath)
			}
			if info, statErr := os.Stat(hookPath); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return "", fmt.Sprintf("ausführbarer Git-Hook %q ist bei git push im Modus enforce ohne --no-verify blockiert", hookPath)
			}
		}
	}

	return remote, ""
}

func resolveGhReleaseTargetRef(ctx context.Context, repoRoot, releaseTag, explicitTarget string) (string, string) {
	tag := strings.TrimSpace(releaseTag)
	target := strings.TrimSpace(explicitTarget)
	if tag == "" {
		if target != "" {
			return target, ""
		}
		return "HEAD", ""
	}

	tagRef := "refs/tags/" + tag
	localTagSHA := ""
	if _, err := gitscope.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", tagRef); err == nil {
		commitRaw, commitErr := gitscope.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", tagRef+"^{commit}")
		if commitErr != nil || strings.TrimSpace(string(commitRaw)) == "" {
			return "", fmt.Sprintf("lokaler Tag %q verweist auf keinen gültigen Commit", tag)
		}
		localTagSHA = strings.TrimSpace(string(commitRaw))
	}

	if target == "" {
		if localTagSHA != "" {
			return tagRef, ""
		}
		return "HEAD", ""
	}

	if localTagSHA != "" {
		targetRaw, targetErr := gitscope.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", target+"^{commit}")
		if targetErr != nil || strings.TrimSpace(string(targetRaw)) == "" {
			return "", fmt.Sprintf("Ziel-Ref --target=%q ist nicht auflösbar", target)
		}
		if strings.TrimSpace(string(targetRaw)) != localTagSHA {
			return "", fmt.Sprintf("lokaler Tag %q existiert bereits und weicht von --target=%q ab", tag, target)
		}
	}
	return target, ""
}

func resolveImplicitGitPushTargetRef(ctx context.Context, repoRoot, explicitRemote string) (string, string) {
	if pushDef, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "push.default"); err != nil {
		return "", fmt.Sprintf("push.default konnte nicht geprüft werden: %v", err)
	} else if found {
		mode := strings.ToLower(strings.TrimSpace(pushDef))
		switch mode {
		case "", "simple", "current", "upstream", "tracking", "nothing":
		case "matching":
			return "", "git push ohne explizite Refspec ist bei push.default=matching im Modus enforce blockiert"
		default:
			return "", fmt.Sprintf("git push ohne explizite Refspec ist bei unbekanntem push.default=%q im Modus enforce blockiert", pushDef)
		}
	}

	remote, curBranch, remoteErr := resolveEffectiveGitPushRemote(ctx, repoRoot, explicitRemote)
	if remoteErr != "" {
		return "", remoteErr
	}

	if remote != "" && !looksLikeRemoteURL(remote) && !strings.ContainsAny(remote, `/\`) {
		if parsedRef, hasSpec, blockReason := resolveConfiguredRemotePushRefspec(ctx, repoRoot, remote); blockReason != "" || hasSpec {
			return parsedRef, blockReason
		}
	}

	if curBranch == "" {
		return "", "git push ohne explizite Refspec auf detached HEAD ist im Modus enforce nicht eindeutig"
	}
	return "HEAD", ""
}

func resolveConfiguredRemotePushRefspec(ctx context.Context, repoRoot, remote string) (parsedRef string, hasSpec bool, blockReason string) {
	if mirrorVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "remote."+remote+".mirror"); err != nil {
		return "", false, fmt.Sprintf("remote.%s.mirror konnte nicht geprüft werden: %v", remote, err)
	} else if found && strings.EqualFold(strings.TrimSpace(mirrorVal), "true") {
		return "", false, fmt.Sprintf("git push mit remote.%s.mirror=true ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert", remote)
	}
	specs, found, err := queryGitConfigValues(ctx, repoRoot, "--get-all", "remote."+remote+".push")
	if err != nil {
		return "", false, fmt.Sprintf("remote.%s.push konnte nicht geprüft werden: %v", remote, err)
	}
	if !found || len(specs) == 0 {
		return "", false, ""
	}
	if len(specs) > 1 {
		return "", false, fmt.Sprintf("mehrere konfigurierte Push-Refspecs in remote.%s.push sind im Modus enforce nicht eindeutig", remote)
	}
	rawSpec := strings.TrimSpace(specs[0])
	ref, specErr := parseGitPushRefspec(shellWord{
		value:       rawSpec,
		hasWildcard: strings.ContainsAny(rawSpec, "*?["),
	})
	if specErr != "" {
		return "", false, fmt.Sprintf("konfigurierte Push-Refspec remote.%s.push=%q blockiert: %s", remote, rawSpec, specErr)
	}
	return ref, true, ""
}

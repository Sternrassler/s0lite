package shellguard

import (
	"context"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

func isGitConfigOverrideEnv(name string) bool {
	if strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
		return true
	}
	switch name {
	case "HOME", "XDG_CONFIG_HOME",
		"GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_EXEC_PATH":
		return true
	default:
		return false
	}
}

func checkGitConfigOverrideAssigns(assigns []envAssign, cmdLabel string) string {
	for _, a := range assigns {
		if isGitConfigOverrideEnv(a.name) {
			return fmt.Sprintf("Umgebungsvariable %s bei %s ist im Modus enforce blockiert", a.name, cmdLabel)
		}
		if a.dynamic && (a.name == "PATH" || strings.HasPrefix(a.name, "GIT_")) {
			return fmt.Sprintf("dynamische Zuweisung an %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

// gitDashSubcommand erkennt Dashed-Git-Aufrufe (git-<subcommand>). Im Modus enforce
// gilt jeder Befehlsname mit Präfix "git-" fail-closed als Git-Subkommando; externe
// Werkzeuge (z. B. git-lfs, git-crypt, git-filter-repo) sowie nicht in
// isKnownNonDeliveryGitBuiltin gelistete Builtins werden daher strikt blockiert.
func gitDashSubcommand(cmdBase string) (string, bool) {
	if strings.HasPrefix(cmdBase, "git-") && len(cmdBase) > len("git-") {
		return strings.TrimPrefix(cmdBase, "git-"), true
	}
	return "", false
}

// isTrustedGitExecPathBinary prüft bei Dashed-Git-Aufrufen mit Pfadpräfix (z. B.
// /usr/lib/git-core/git-push), ob das Binary direkt im echten git --exec-path liegt.
// Relative oder beliebige andere Pfade (z. B. ./git-status, /tmp/git-push) werden
// fail-closed abgelehnt.
func isTrustedGitExecPathBinary(ctx context.Context, rawPath string) bool {
	if !strings.ContainsAny(rawPath, "/\\") {
		return true
	}
	if strings.ContainsRune(rawPath, '\\') || !filepath.IsAbs(rawPath) {
		return false
	}
	cleanPath := filepath.Clean(rawPath)
	if !strings.HasPrefix(filepath.Base(cleanPath), "git-") {
		return false
	}
	parentDir := filepath.Dir(cleanPath)
	if parentDir == "" || parentDir == "." || parentDir == cleanPath {
		return false
	}
	execPath := QueryGitExecPath(ctx, "")
	if execPath == "" {
		return false
	}
	for execDir := range strings.SplitSeq(execPath, string(os.PathListSeparator)) {
		execDir = strings.TrimSpace(execDir)
		if execDir == "" || !filepath.IsAbs(execDir) {
			continue
		}
		if gitscope.SameCanonicalPath(parentDir, execDir) {
			return true
		}
	}
	return false
}

func prependShellWord(val string, rest []shellWord) []shellWord {
	out := make([]shellWord, 0, len(rest)+1)
	out = append(out, shellWord{value: val})
	out = append(out, rest...)
	return out
}

func isBlockedGitDeliverySubcommand(sub string) bool {
	switch sub {
	case "send-email", "send-pack", "http-push", "subtree", "svn", "p4",
		"receive-pack", "upload-pack", "upload-archive",
		"imap-send", "request-pull", "cvsexportcommit", "cvsimport",
		"archimport", "quiltimport":
		return true
	default:
		return false
	}
}

func hasForbiddenGitEnv(assigns []envAssign) string {
	for _, a := range assigns {
		if a.name == "GIT_DIR" || a.name == "GIT_WORK_TREE" || a.name == "GIT_COMMON_DIR" ||
			a.name == "GIT_INDEX_FILE" || a.name == "GIT_NAMESPACE" ||
			a.name == "GIT_ALTERNATE_OBJECT_DIRECTORIES" || isGitConfigOverrideEnv(a.name) {
			return fmt.Sprintf("Umgebungsvariable %s ist im Modus enforce für Delivery-Kommandos blockiert", a.name)
		}
		if a.dynamic && (a.name == "PATH" || strings.HasPrefix(a.name, "GIT_") || strings.HasPrefix(a.name, "GH_")) {
			return fmt.Sprintf("dynamische Zuweisung an %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

func hasForbiddenGhEnv(assigns []envAssign) string {
	if errMsg := hasForbiddenGitEnv(assigns); errMsg != "" {
		return errMsg
	}
	for _, a := range assigns {
		if a.name == "GH_REPO" || a.name == "GH_CONFIG_DIR" || a.name == "GH_HOST" {
			return fmt.Sprintf("Umgebungsvariable %s ist im Modus enforce für gh-Delivery-Kommandos blockiert", a.name)
		}
	}
	return ""
}

type gitCommandAnalysis struct {
	isDelivery          bool
	pendingAlias        bool
	hasSubcommand       bool
	dirChanges          []DirChange
	targetRef           string
	implicitPushRefspec bool
	pushRemote          string
	pushSafeRecurse     bool
	pushNoFollowTags    bool
	pushNoVerify        bool
	gitSubcommand       string
	gitSubArgs          []shellWord
	inlineAliases       map[string]string
	aliasVisited        map[string]bool
	aliasDepth          int
	forbiddenOptReason  string
	reason              string
}

func isCommandExecutingGitConfigKey(keyLower string) bool {
	switch keyLower {
	case "core.hookspath", "core.sshcommand", "core.pager", "core.editor",
		"core.fsmonitor", "core.askpass", "core.gitproxy",
		"sequence.editor", "diff.external", "credential.helper",
		"gpg.program", "gpg.ssh.defaultkeycommand",
		"sendemail.sendmailcmd", "web.browser":
		return true
	}
	if strings.HasPrefix(keyLower, "pager.") || strings.HasPrefix(keyLower, "filter.") || strings.HasPrefix(keyLower, "protocol.") {
		return true
	}
	if strings.HasPrefix(keyLower, "credential.") && strings.HasSuffix(keyLower, ".helper") {
		return true
	}
	if strings.HasPrefix(keyLower, "diff.") && (strings.HasSuffix(keyLower, ".command") || strings.HasSuffix(keyLower, ".textconv")) {
		return true
	}
	if strings.HasPrefix(keyLower, "merge.") && strings.HasSuffix(keyLower, ".driver") {
		return true
	}
	if strings.HasPrefix(keyLower, "gpg.") && strings.HasSuffix(keyLower, ".program") {
		return true
	}
	if (strings.HasPrefix(keyLower, "difftool.") || strings.HasPrefix(keyLower, "mergetool.") ||
		strings.HasPrefix(keyLower, "browser.") || strings.HasPrefix(keyLower, "man.") ||
		strings.HasPrefix(keyLower, "guitool.")) && strings.HasSuffix(keyLower, ".cmd") {
		return true
	}
	if strings.HasPrefix(keyLower, "remote.") && (strings.HasSuffix(keyLower, ".uploadpack") || strings.HasSuffix(keyLower, ".receivepack")) {
		return true
	}
	if strings.HasPrefix(keyLower, "submodule.") && strings.HasSuffix(keyLower, ".update") {
		return true
	}
	return false
}

func isForbiddenGitConfigKey(keyLower string) bool {
	if isCommandExecutingGitConfigKey(keyLower) {
		return true
	}
	if strings.HasPrefix(keyLower, "alias.") || strings.HasPrefix(keyLower, "push.") || strings.HasPrefix(keyLower, "includeif.") {
		return true
	}
	if strings.HasPrefix(keyLower, "remote.") && (strings.HasSuffix(keyLower, ".push") ||
		strings.HasSuffix(keyLower, ".mirror") || strings.HasSuffix(keyLower, ".url") || strings.HasSuffix(keyLower, ".pushurl")) {
		return true
	}
	if strings.HasPrefix(keyLower, "url.") && (strings.HasSuffix(keyLower, ".insteadof") || strings.HasSuffix(keyLower, ".pushinsteadof")) {
		return true
	}
	switch keyLower {
	case "core.worktree", "include.path", "submodule.recurse":
		return true
	default:
		return false
	}
}

func inspectGitInlineConfigOpt(rawKV string) (aliasName string, aliasVal string, isAlias bool, immediateErr string, deliveryErr string) {
	key, val, hasEq := strings.Cut(rawKV, "=")
	keyLower := strings.ToLower(strings.TrimSpace(key))
	if after, ok := strings.CutPrefix(keyLower, "alias."); ok {
		name := after
		if name == "" || strings.ContainsAny(name, " \t\n") || !hasEq || !isValidGitAliasConfigKey(name) {
			return "", "", false, fmt.Sprintf("ungültige git -c Alias-Definition %q ist im Modus enforce blockiert", rawKV), ""
		}
		trimmedLeft := strings.TrimLeft(val, " \t\n\r\v\f")
		if trimmedLeft == "" {
			return "", "", false, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", name), ""
		}
		if strings.HasPrefix(trimmedLeft, "!") {
			return "", "", false, fmt.Sprintf("Git-Shell-Alias alias.%s ist im Modus enforce blockiert", name), ""
		}
		return name, trimmedLeft, true, "", ""
	}
	if keyLower == "include.path" || strings.HasPrefix(keyLower, "includeif.") || isCommandExecutingGitConfigKey(keyLower) {
		return "", "", false, fmt.Sprintf("git -c %s ist im Modus enforce blockiert", keyLower), ""
	}
	if keyLower == "core.worktree" {
		return "", "", false, "", "-c core.worktree ist im Modus enforce bei Delivery-Kommandos blockiert"
	}
	if strings.HasPrefix(keyLower, "push.") || strings.HasPrefix(keyLower, "remote.") ||
		keyLower == "submodule.recurse" ||
		(strings.HasPrefix(keyLower, "url.") && (strings.HasSuffix(keyLower, ".insteadof") || strings.HasSuffix(keyLower, ".pushinsteadof"))) {
		return "", "", false, "", fmt.Sprintf("-c %s ist im Modus enforce bei Delivery-Kommandos blockiert", keyLower)
	}
	return "", "", false, "", ""
}

func analyzeGitCommand(assigns []envAssign, envDirs []DirChange, args []shellWord, dashed bool) gitCommandAnalysis {
	return analyzeGitCommandWithAliases(assigns, envDirs, args, dashed, nil, nil, 0)
}

func analyzeGitCommandWithAliases(
	assigns []envAssign,
	envDirs []DirChange,
	args []shellWord,
	dashed bool,
	inheritedAliases map[string]string,
	inheritedVisited map[string]bool,
	aliasDepth int,
) gitCommandAnalysis {
	var out gitCommandAnalysis
	out.dirChanges = append(out.dirChanges, envDirs...)
	inlineAliases := maps.Clone(inheritedAliases)
	visited := maps.Clone(inheritedVisited)

	if reason := checkGitConfigOverrideAssigns(assigns, "git"); reason != "" {
		out.reason = reason
		return out
	}

	i, inlineAliases, errReason := parseGitGlobalOptions(args, &out, inlineAliases)
	if errReason != "" {
		out.reason = errReason
		return out
	}
	if i >= len(args) {
		return out
	}
	sub := args[i]
	if sub.isDynamic() {
		out.reason = "dynamisches git-Subkommando ist im Modus enforce blockiert"
		return out
	}
	if strings.TrimSpace(sub.value) == "" {
		out.reason = "leeres git-Subkommando ist im Modus enforce blockiert"
		return out
	}
	out.hasSubcommand = true

	return dispatchGitSubcommand(sub, args[i+1:], assigns, dashed, out, inlineAliases, visited, aliasDepth)
}

func parseGitGlobalOptions(args []shellWord, out *gitCommandAnalysis, inlineAliases map[string]string) (int, map[string]string, string) {
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			return i + 1, inlineAliases, ""
		}
		if w.isDynamic() && (strings.HasPrefix(val, "-") || i == 0) {
			return i, inlineAliases, "dynamische Option oder Subkommando bei git ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			return i, inlineAliases, ""
		}
		step, updatedAliases, errReason := consumeGitGlobalOption(args, i, out, inlineAliases)
		if errReason != "" {
			return i, updatedAliases, errReason
		}
		inlineAliases = updatedAliases
		i += step
	}
	return i, inlineAliases, ""
}

func consumeGitGlobalOption(args []shellWord, i int, out *gitCommandAnalysis, inlineAliases map[string]string) (int, map[string]string, string) {
	w := args[i]
	val := w.value
	if reason := blockedGitGlobalOptionReason(val); reason != "" {
		return 0, inlineAliases, reason
	}
	switch {
	case val == "-C":
		if i+1 >= len(args) {
			return 0, inlineAliases, "git -C ohne Verzeichnisangabe"
		}
		if errMsg := validateLiteralDirWord(args[i+1], "git -C"); errMsg != "" {
			return 0, inlineAliases, errMsg
		}
		out.dirChanges = append(out.dirChanges, DirChange{Path: args[i+1].value, Physical: true})
		return 2, inlineAliases, ""
	case strings.HasPrefix(val, "-C") && len(val) > 2:
		dir := val[2:]
		if errMsg := validateLiteralDirString(dir, "git -C"); errMsg != "" {
			return 0, inlineAliases, errMsg
		}
		out.dirChanges = append(out.dirChanges, DirChange{Path: dir, Physical: true})
		return 1, inlineAliases, ""
	case val == "-c":
		if i+1 >= len(args) {
			return 0, inlineAliases, `git-Option "-c" ohne Wert`
		}
		if args[i+1].isDynamic() {
			return 0, inlineAliases, "dynamische git -c Option ist im Modus enforce blockiert"
		}
		updated, errReason := applyGitInlineConfigOpt(args[i+1].value, out, inlineAliases)
		return 2, updated, errReason
	case strings.HasPrefix(val, "-c") && len(val) > 2:
		if w.isDynamic() {
			return 0, inlineAliases, "dynamische git -c Option ist im Modus enforce blockiert"
		}
		updated, errReason := applyGitInlineConfigOpt(val[2:], out, inlineAliases)
		return 1, updated, errReason
	case val == "--namespace":
		if i+1 >= len(args) {
			return 0, inlineAliases, `git-Option "--namespace" ohne Wert`
		}
		if args[i+1].isDynamic() {
			return 0, inlineAliases, `dynamischer Wert für git-Option "--namespace" ist im Modus enforce blockiert`
		}
		out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
		return 2, inlineAliases, ""
	case strings.HasPrefix(val, "--namespace="):
		out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
		return 1, inlineAliases, ""
	case val == "--super-prefix" || val == "--attr-source" || val == "--shallow-file":
		if i+1 >= len(args) {
			return 0, inlineAliases, fmt.Sprintf("git-Option %q ohne Wert", val)
		}
		if args[i+1].isDynamic() {
			return 0, inlineAliases, fmt.Sprintf("dynamischer Wert für git-Option %q ist im Modus enforce blockiert", val)
		}
		return 2, inlineAliases, ""
	case isAllowedGitGlobalFlag(val):
		return 1, inlineAliases, ""
	default:
		return 0, inlineAliases, fmt.Sprintf("unbekannte globale git-Option %q ist im Modus enforce blockiert", val)
	}
}

func blockedGitGlobalOptionReason(val string) string {
	switch {
	case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
		return "git --git-dir ist im Modus enforce blockiert"
	case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
		return "git --work-tree ist im Modus enforce blockiert"
	case val == "--bare":
		return "git --bare ist im Modus enforce blockiert"
	case val == "--config-env" || strings.HasPrefix(val, "--config-env="):
		return "git --config-env ist im Modus enforce blockiert"
	case val == "--exec-path" || strings.HasPrefix(val, "--exec-path="):
		return "git --exec-path ist im Modus enforce blockiert"
	default:
		return ""
	}
}

func isAllowedGitGlobalFlag(val string) bool {
	if strings.HasPrefix(val, "--super-prefix=") || strings.HasPrefix(val, "--attr-source=") ||
		strings.HasPrefix(val, "--shallow-file=") || strings.HasPrefix(val, "--list-cmds=") {
		return true
	}
	switch val {
	case "--version", "-v", "--help", "-h",
		"--html-path", "--man-path", "--info-path",
		"--paginate", "-p", "--no-pager", "-P",
		"--no-replace-objects",
		"--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs",
		"--icase-pathspecs", "--no-optional-locks", "--no-lazy-fetch",
		"--no-advice":
		return true
	default:
		return false
	}
}

func applyGitInlineConfigOpt(spec string, out *gitCommandAnalysis, inlineAliases map[string]string) (map[string]string, string) {
	aliasName, aliasVal, isAlias, immErr, delivErr := inspectGitInlineConfigOpt(spec)
	if immErr != "" {
		return inlineAliases, immErr
	}
	if isAlias {
		if inlineAliases == nil {
			inlineAliases = make(map[string]string)
		}
		inlineAliases[aliasName] = aliasVal
	}
	if delivErr != "" && out.forbiddenOptReason == "" {
		out.forbiddenOptReason = delivErr
	}
	return inlineAliases, ""
}

func dispatchGitSubcommand(
	sub shellWord,
	subArgs []shellWord,
	assigns []envAssign,
	dashed bool,
	out gitCommandAnalysis,
	inlineAliases map[string]string,
	visited map[string]bool,
	aliasDepth int,
) gitCommandAnalysis {
	switch sub.value {
	case "push":
		return analyzeGitPushSubcommand(assigns, subArgs, out)
	case "config":
		if cfgErr := checkGitConfigMutation(subArgs); cfgErr != "" {
			out.reason = cfgErr
		}
		return out
	default:
		return analyzeGitUnknownOrAliasSubcommand(sub, subArgs, assigns, dashed, out, inlineAliases, visited, aliasDepth)
	}
}

func analyzeGitPushSubcommand(assigns []envAssign, subArgs []shellWord, out gitCommandAnalysis) gitCommandAnalysis {
	out.isDelivery = true
	if envErr := hasForbiddenGitEnv(assigns); envErr != "" {
		out.reason = envErr
		return out
	}
	if out.forbiddenOptReason != "" {
		out.reason = out.forbiddenOptReason
		return out
	}
	pushRes := parseGitPushArgs(subArgs)
	if pushRes.errMsg != "" {
		out.reason = pushRes.errMsg
		return out
	}
	out.targetRef = pushRes.targetRef
	out.implicitPushRefspec = pushRes.implicitRefspec
	out.pushRemote = pushRes.remote
	out.pushSafeRecurse = pushRes.safeRecurse
	out.pushNoFollowTags = pushRes.noFollowTags
	out.pushNoVerify = pushRes.noVerify
	return out
}

func analyzeGitUnknownOrAliasSubcommand(
	sub shellWord,
	subArgs []shellWord,
	assigns []envAssign,
	dashed bool,
	out gitCommandAnalysis,
	inlineAliases map[string]string,
	visited map[string]bool,
	aliasDepth int,
) gitCommandAnalysis {
	if isBlockedGitDeliverySubcommand(sub.value) {
		out.reason = fmt.Sprintf("git %s ist im Modus enforce blockiert", sub.value)
		return out
	}
	if isKnownNonDeliveryGitBuiltin(sub.value) {
		if builtinErr := checkNonDeliveryGitBuiltinArgs(sub.value, subArgs); builtinErr != "" {
			out.reason = builtinErr
		}
		return out
	}
	if dashed {
		out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (git-%s) ist im Modus enforce blockiert", sub.value, sub.value)
		return out
	}
	if binPath, ok := FindGitSubcommandBinary(context.Background(), "", sub.value); ok {
		out.reason = fmt.Sprintf("externes Git-Subkommando %q (%s) ist im Modus enforce blockiert", "git "+sub.value, binPath)
		return out
	}
	if isGitBuiltinSubcommand(context.Background(), "", sub.value) {
		out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (nicht freigegebenes Builtin) ist im Modus enforce blockiert", sub.value)
		return out
	}
	subKey := strings.ToLower(sub.value)
	if aliasVal, hasInline := inlineAliases[subKey]; hasInline && !gitSubcommandSearchDependsOnDir(context.Background()) {
		return expandInlineGitAlias(sub, subKey, aliasVal, subArgs, assigns, out, inlineAliases, visited, aliasDepth)
	}
	if !isValidGitAliasConfigKey(sub.value) {
		out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub.value)
		return out
	}
	out.pendingAlias = true
	out.gitSubcommand = sub.value
	out.gitSubArgs = subArgs
	out.inlineAliases = inlineAliases
	out.aliasVisited = visited
	out.aliasDepth = aliasDepth
	return out
}

func expandInlineGitAlias(
	sub shellWord,
	subKey string,
	aliasVal string,
	subArgs []shellWord,
	assigns []envAssign,
	out gitCommandAnalysis,
	inlineAliases map[string]string,
	visited map[string]bool,
	aliasDepth int,
) gitCommandAnalysis {
	if visited[subKey] {
		out.reason = fmt.Sprintf("zyklischer Git-Alias alias.%s ist im Modus enforce blockiert", sub.value)
		return out
	}
	if aliasDepth >= maxGitAliasDepth {
		out.reason = fmt.Sprintf("Git-Alias alias.%s überschreitet die maximale Rekursionstiefe im Modus enforce", sub.value)
		return out
	}
	aliasWords, parseReason := parseGitAliasWords(sub.value, aliasVal)
	if parseReason != "" {
		out.reason = parseReason
		return out
	}
	nextVisited := maps.Clone(visited)
	if nextVisited == nil {
		nextVisited = make(map[string]bool)
	}
	nextVisited[subKey] = true
	expandedArgs := make([]shellWord, 0, len(aliasWords)+len(subArgs))
	expandedArgs = append(expandedArgs, aliasWords...)
	expandedArgs = append(expandedArgs, subArgs...)

	inner := analyzeGitCommandWithAliases(assigns, nil, expandedArgs, false, inlineAliases, nextVisited, aliasDepth+1)
	inner.dirChanges = append(out.dirChanges, inner.dirChanges...)
	if out.forbiddenOptReason != "" {
		if inner.forbiddenOptReason == "" {
			inner.forbiddenOptReason = out.forbiddenOptReason
		}
		if inner.isDelivery && inner.reason == "" {
			inner.reason = out.forbiddenOptReason
		}
	}
	return inner
}

func checkGitConfigMutation(args []shellWord) string {
	var pos []shellWord
	afterEnd := false
	isReadOnly := false
	isWriteFlag := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !w.isDynamic() && strings.HasPrefix(val, "-") && val != "-" {
			step, readOnly, writeFlag, errReason := classifyGitConfigFlag(val)
			if errReason != "" {
				return errReason
			}
			isReadOnly = isReadOnly || readOnly
			isWriteFlag = isWriteFlag || writeFlag
			i += step
			continue
		}
		pos = append(pos, w)
	}

	if isReadOnly && !isWriteFlag {
		return ""
	}
	if len(pos) > 0 && !pos[0].isDynamic() {
		switch pos[0].value {
		case "list", "get":
			return ""
		case "edit":
			return "git config edit ist im Modus enforce blockiert"
		case "set", "unset":
			isWriteFlag = true
			pos = pos[1:]
		}
	}
	if (!isWriteFlag && len(pos) < 2) || len(pos) == 0 {
		return ""
	}
	if pos[0].isDynamic() {
		return "dynamischer Schlüssel bei git config ist im Modus enforce blockiert"
	}
	if isForbiddenGitConfigKey(strings.ToLower(strings.TrimSpace(pos[0].value))) {
		return fmt.Sprintf("git config Änderung an %q ist im Modus enforce blockiert", pos[0].value)
	}
	return ""
}

func classifyGitConfigFlag(val string) (extraSkip int, isReadOnly bool, isWriteFlag bool, errReason string) {
	switch val {
	case "--edit", "-e":
		return 0, false, false, "git config --edit ist im Modus enforce blockiert"
	case "--get", "--get-all", "--get-regexp", "--get-urlmatch",
		"--list", "-l", "--get-color", "--get-colorbool",
		"--help", "-h":
		return 0, true, false, ""
	case "--add", "--replace-all", "--unset", "--unset-all",
		"--rename-section", "--remove-section":
		return 0, false, true, ""
	case "-f", "--file", "--blob", "--type", "--default", "--comment", "--value":
		return 1, false, false, ""
	default:
		return 0, false, false, ""
	}
}

// isKnownNonDeliveryGitBuiltin enthält die explizite Allowlist bekannter, nicht
// ausliefernder Git-Builtins für den Modus enforce. Nicht gelistete Builtins (z. B.
// annotate, credential, fast-export, hook) sowie externe git-*-Werkzeuge (z. B.
// git-lfs, git-crypt, git-filter-repo) werden fail-closed blockiert; diese Liste
// muss bei neuen Git-Versionen entsprechend gepflegt werden.

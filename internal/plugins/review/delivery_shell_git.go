package review

import (
	"context"
	"fmt"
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
	execPath := queryGitExecPath(ctx, "")
	if execPath == "" {
		return false
	}
	for _, execDir := range strings.Split(execPath, string(os.PathListSeparator)) {
		execDir = strings.TrimSpace(execDir)
		if execDir == "" || !filepath.IsAbs(execDir) {
			continue
		}
		if sameCanonicalPath(parentDir, execDir) {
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
	dirChanges          []dirChange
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
	if strings.HasPrefix(keyLower, "alias.") {
		name := strings.TrimPrefix(keyLower, "alias.")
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

func analyzeGitCommand(assigns []envAssign, envDirs []dirChange, args []shellWord, dashed bool) gitCommandAnalysis {
	return analyzeGitCommandWithAliases(assigns, envDirs, args, dashed, nil, nil, 0)
}

func analyzeGitCommandWithAliases(
	assigns []envAssign,
	envDirs []dirChange,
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

	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value

		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && (strings.HasPrefix(val, "-") || i == 0) {
			out.reason = "dynamische Option oder Subkommando bei git ist im Modus enforce blockiert"
			return out
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}

		switch {
		case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
			out.reason = "git --git-dir ist im Modus enforce blockiert"
			return out
		case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
			out.reason = "git --work-tree ist im Modus enforce blockiert"
			return out
		case val == "--bare":
			out.reason = "git --bare ist im Modus enforce blockiert"
			return out
		case val == "-C":
			if i+1 >= len(args) {
				out.reason = "git -C ohne Verzeichnisangabe"
				return out
			}
			if errMsg := validateLiteralDirWord(args[i+1], "git -C"); errMsg != "" {
				out.reason = errMsg
				return out
			}
			out.dirChanges = append(out.dirChanges, dirChange{Path: args[i+1].value, Physical: true})
			i += 2
		case strings.HasPrefix(val, "-C") && len(val) > 2:
			dir := val[2:]
			if errMsg := validateLiteralDirString(dir, "git -C"); errMsg != "" {
				out.reason = errMsg
				return out
			}
			out.dirChanges = append(out.dirChanges, dirChange{Path: dir, Physical: true})
			i++
		case val == "--config-env" || strings.HasPrefix(val, "--config-env="):
			out.reason = "git --config-env ist im Modus enforce blockiert"
			return out
		case val == "--exec-path" || strings.HasPrefix(val, "--exec-path="):
			out.reason = "git --exec-path ist im Modus enforce blockiert"
			return out
		case val == "-c":
			if i+1 >= len(args) {
				out.reason = "git-Option \"-c\" ohne Wert"
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = "dynamische git -c Option ist im Modus enforce blockiert"
				return out
			}
			aliasName, aliasVal, isAlias, immErr, delivErr := inspectGitInlineConfigOpt(args[i+1].value)
			if immErr != "" {
				out.reason = immErr
				return out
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
			i += 2
		case strings.HasPrefix(val, "-c") && len(val) > 2:
			if w.isDynamic() {
				out.reason = "dynamische git -c Option ist im Modus enforce blockiert"
				return out
			}
			aliasName, aliasVal, isAlias, immErr, delivErr := inspectGitInlineConfigOpt(val[2:])
			if immErr != "" {
				out.reason = immErr
				return out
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
			i++
		case val == "--namespace":
			if i+1 >= len(args) {
				out.reason = "git-Option \"--namespace\" ohne Wert"
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = "dynamischer Wert für git-Option \"--namespace\" ist im Modus enforce blockiert"
				return out
			}
			out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
			i += 2
		case strings.HasPrefix(val, "--namespace="):
			out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
			i++
		case val == "--super-prefix" || val == "--attr-source" || val == "--shallow-file":
			if i+1 >= len(args) {
				out.reason = fmt.Sprintf("git-Option %q ohne Wert", val)
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = fmt.Sprintf("dynamischer Wert für git-Option %q ist im Modus enforce blockiert", val)
				return out
			}
			i += 2
		case strings.HasPrefix(val, "--super-prefix=") || strings.HasPrefix(val, "--attr-source=") ||
			strings.HasPrefix(val, "--shallow-file=") || strings.HasPrefix(val, "--list-cmds="):
			i++
		case val == "--version" || val == "-v" || val == "--help" || val == "-h" ||
			val == "--html-path" || val == "--man-path" || val == "--info-path" ||
			val == "--paginate" || val == "-p" || val == "--no-pager" || val == "-P" ||
			val == "--no-replace-objects" ||
			val == "--literal-pathspecs" || val == "--glob-pathspecs" || val == "--noglob-pathspecs" ||
			val == "--icase-pathspecs" || val == "--no-optional-locks" || val == "--no-lazy-fetch" ||
			val == "--no-advice":
			i++
		default:
			out.reason = fmt.Sprintf("unbekannte globale git-Option %q ist im Modus enforce blockiert", val)
			return out
		}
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

	switch sub.value {
	case "push":
		out.isDelivery = true
		if envErr := hasForbiddenGitEnv(assigns); envErr != "" {
			out.reason = envErr
			return out
		}
		if out.forbiddenOptReason != "" {
			out.reason = out.forbiddenOptReason
			return out
		}
		pushRes := parseGitPushArgs(args[i+1:])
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

	case "config":
		if cfgErr := checkGitConfigMutation(args[i+1:]); cfgErr != "" {
			out.reason = cfgErr
		}
		return out

	default:
		if isBlockedGitDeliverySubcommand(sub.value) {
			out.reason = fmt.Sprintf("git %s ist im Modus enforce blockiert", sub.value)
			return out
		}
		if isKnownNonDeliveryGitBuiltin(sub.value) {
			if builtinErr := checkNonDeliveryGitBuiltinArgs(sub.value, args[i+1:]); builtinErr != "" {
				out.reason = builtinErr
			}
			return out
		}
		if dashed {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (git-%s) ist im Modus enforce blockiert", sub.value, sub.value)
			return out
		}
		if binPath, ok := findGitSubcommandBinary(context.Background(), "", sub.value); ok {
			out.reason = fmt.Sprintf("externes Git-Subkommando %q (%s) ist im Modus enforce blockiert", "git "+sub.value, binPath)
			return out
		}
		if isGitBuiltinSubcommand(context.Background(), "", sub.value) {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (nicht freigegebenes Builtin) ist im Modus enforce blockiert", sub.value)
			return out
		}
		subKey := strings.ToLower(sub.value)
		if aliasVal, hasInline := inlineAliases[subKey]; hasInline && !gitSubcommandSearchDependsOnDir(context.Background()) {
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
			expandedArgs := make([]shellWord, 0, len(aliasWords)+len(args[i+1:]))
			expandedArgs = append(expandedArgs, aliasWords...)
			expandedArgs = append(expandedArgs, args[i+1:]...)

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
		if !isValidGitAliasConfigKey(sub.value) {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub.value)
			return out
		}
		out.pendingAlias = true
		out.gitSubcommand = sub.value
		out.gitSubArgs = args[i+1:]
		out.inlineAliases = inlineAliases
		out.aliasVisited = visited
		out.aliasDepth = aliasDepth
		return out
	}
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
			switch {
			case val == "--edit" || val == "-e":
				return "git config --edit ist im Modus enforce blockiert"
			case val == "--get" || val == "--get-all" || val == "--get-regexp" || val == "--get-urlmatch" ||
				val == "--list" || val == "-l" || val == "--get-color" || val == "--get-colorbool" ||
				val == "--help" || val == "-h":
				isReadOnly = true
			case val == "--add" || val == "--replace-all" || val == "--unset" || val == "--unset-all" ||
				val == "--rename-section" || val == "--remove-section":
				isWriteFlag = true
			case val == "-f" || val == "--file" || val == "--blob" || val == "--type" ||
				val == "--default" || val == "--comment" || val == "--value":
				i++
			}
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
	if !isWriteFlag && len(pos) < 2 {
		return ""
	}
	if len(pos) == 0 {
		return ""
	}
	if pos[0].isDynamic() {
		return "dynamischer Schlüssel bei git config ist im Modus enforce blockiert"
	}
	keyLower := strings.ToLower(strings.TrimSpace(pos[0].value))
	if isForbiddenGitConfigKey(keyLower) {
		return fmt.Sprintf("git config Änderung an %q ist im Modus enforce blockiert", pos[0].value)
	}
	return ""
}

// isKnownNonDeliveryGitBuiltin enthält die explizite Allowlist bekannter, nicht
// ausliefernder Git-Builtins für den Modus enforce. Nicht gelistete Builtins (z. B.
// annotate, credential, fast-export, hook) sowie externe git-*-Werkzeuge (z. B.
// git-lfs, git-crypt, git-filter-repo) werden fail-closed blockiert; diese Liste
// muss bei neuen Git-Versionen entsprechend gepflegt werden.

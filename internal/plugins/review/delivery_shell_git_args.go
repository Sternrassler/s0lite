package review

import (
	"fmt"
	"strings"
)

func isKnownNonDeliveryGitBuiltin(sub string) bool {
	switch sub {
	case "add", "am", "apply", "archive", "backfill", "bisect", "blame", "branch",
		"bugreport", "bundle", "cat-file", "check-attr", "check-ignore", "check-mailmap",
		"check-ref-format", "checkout", "cherry", "cherry-pick", "clean", "clone",
		"column", "commit", "commit-graph", "commit-tree", "count-objects", "describe",
		"diagnose", "diff", "diff-files", "diff-index", "diff-tree", "difftool",
		"fetch", "fmt-merge-msg", "for-each-ref", "format-patch", "fsck", "gc",
		"grep", "hash-object", "help", "init", "interpret-trailers", "log",
		"ls-files", "ls-remote", "ls-tree", "maintenance", "merge", "merge-base",
		"merge-file", "merge-index", "merge-tree", "mergetool", "mktree", "multi-pack-index",
		"mv", "name-rev", "notes", "pack-objects", "pack-refs", "patch-id", "prune",
		"pull", "range-diff", "read-tree", "rebase", "reflog", "remote", "repack",
		"replace", "replay", "rerere", "reset", "restore", "rev-list", "rev-parse",
		"revert", "rm", "shortlog", "show", "show-branch", "show-index", "show-ref",
		"sparse-checkout", "stage", "stash", "status", "stripspace", "submodule",
		"switch", "symbolic-ref", "tag", "unpack-file", "update-index", "update-ref",
		"var", "verify-commit", "verify-pack", "verify-tag", "version", "whatchanged",
		"worktree", "write-tree":
		return true
	default:
		return false
	}
}

func isDangerousGitTransportURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "ext::") || strings.HasPrefix(lower, "fd::")
}

func checkNonDeliveryGitBuiltinArgs(sub string, args []shellWord) string {
	switch sub {
	case "difftool", "mergetool":
		return fmt.Sprintf("git %s ist im Modus enforce blockiert", sub)
	case "grep":
		return checkGitGrepArgs(args)
	case "rebase":
		return checkGitRebaseArgs(args)
	case "submodule":
		return checkGitSubmoduleArgs(args)
	case "bisect":
		return checkGitBisectArgs(args)
	case "remote":
		return checkGitRemoteArgs(args)
	case "clone", "fetch", "pull", "ls-remote", "archive":
		return checkGitTransportBuiltinArgs(sub, args)
	default:
		return ""
	}
}

func isGitLongOptAbbrev(arg, fullOpt string) bool {
	if !strings.HasPrefix(arg, "--") {
		return false
	}
	name, _, _ := strings.Cut(arg, "=")
	if len(name) <= 2 {
		return false
	}
	return strings.HasPrefix(fullOpt, name)
}

func checkGitGrepArgs(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei git grep ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case isGitLongOptAbbrev(val, "--open-files-in-pager"):
			return fmt.Sprintf("git grep %s (--open-files-in-pager) ist im Modus enforce blockiert", val)
		case val == "-e" || val == "-f" || val == "-A" || val == "-B" || val == "-C" || val == "-m":
			i++
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'O':
					return fmt.Sprintf("git grep %s (-O/--open-files-in-pager) ist im Modus enforce blockiert", val)
				case 'e', 'f', 'A', 'B', 'C', 'm':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkGitRemoteArgs(args []shellWord) string {
	for _, w := range args {
		if isDangerousGitTransportURL(w.value) {
			return fmt.Sprintf("git remote mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", strings.TrimSpace(w.value))
		}
	}
	return ""
}

func checkGitRebaseArgs(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei git rebase ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-x" || isGitLongOptAbbrev(val, "--exec"):
			if strings.ContainsRune(val, '=') {
				_, cmdStr, _ := strings.Cut(val, "=")
				if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
					return reason
				} else if subIntent != nil {
					return fmt.Sprintf("Delivery-Konstrukt über git rebase --exec (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
				}
				continue
			}
			if i+1 >= len(args) {
				return fmt.Sprintf("git rebase %s ohne Kommando ist im Modus enforce blockiert", val)
			}
			next := args[i+1]
			if next.isDynamic() {
				return fmt.Sprintf("dynamisches Kommando bei git rebase %s ist im Modus enforce blockiert", val)
			}
			if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über git rebase %s (%s) ist im Modus enforce blockiert", val, subIntent.CommandLabel)
			}
			i++
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'x':
					var cmdStr string
					if j+1 < len(flags) {
						cmdStr = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "git rebase -x ohne Kommando ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamisches Kommando bei git rebase -x ist im Modus enforce blockiert"
						}
						cmdStr = args[i+1].value
						i++
					}
					if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
						return reason
					} else if subIntent != nil {
						return fmt.Sprintf("Delivery-Konstrukt über git rebase -x (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
					}
					j = len(flags)
				case 's', 'X', 'S', 'C':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkGitSubmoduleArgs(args []shellWord) string {
	for _, w := range args {
		if isDangerousGitTransportURL(w.value) {
			return fmt.Sprintf("git submodule mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", strings.TrimSpace(w.value))
		}
	}
	i := 0
	for i < len(args) {
		w := args[i]
		if !w.isDynamic() && w.value == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return "dynamische Option bei git submodule ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(w.value, "-") || w.value == "-" {
			break
		}
		i++
	}
	if i >= len(args) {
		return ""
	}
	sub := args[i]
	if sub.isDynamic() {
		return "dynamisches Subkommando bei git submodule ist im Modus enforce blockiert"
	}
	if sub.value != "foreach" {
		return ""
	}
	j := i + 1
	for j < len(args) {
		w := args[j]
		if !w.isDynamic() && w.value == "--" {
			j++
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return "dynamische Option bei git submodule foreach ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(w.value, "-") || w.value == "-" {
			break
		}
		j++
	}
	if j >= len(args) {
		return ""
	}
	parts := make([]string, 0, len(args)-j)
	for _, w := range args[j:] {
		if w.isDynamic() {
			return "dynamisches Kommando bei git submodule foreach ist im Modus enforce blockiert"
		}
		parts = append(parts, w.value)
	}
	if subIntent, reason := analyzeShellScript(strings.Join(parts, " "), true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über git submodule foreach (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
	}
	return ""
}

func checkGitBisectArgs(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	if args[0].isDynamic() {
		return "dynamisches Subkommando bei git bisect ist im Modus enforce blockiert"
	}
	if args[0].value != "run" {
		return ""
	}
	if len(args) < 2 {
		return ""
	}
	return checkNestedCommandWords("git bisect run", nil, args[1:], 0)
}

func checkGitTransportBuiltinArgs(sub string, args []shellWord) string {
	for _, w := range args {
		val := strings.TrimSpace(w.value)
		if isDangerousGitTransportURL(val) {
			return fmt.Sprintf("git %s mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", sub, val)
		}
		if strings.HasPrefix(val, "--remote=") && isDangerousGitTransportURL(strings.TrimPrefix(val, "--remote=")) {
			return fmt.Sprintf("git %s mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", sub, val)
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return fmt.Sprintf("dynamische Option bei git %s ist im Modus enforce blockiert", sub)
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch sub {
		case "archive":
			if isGitLongOptAbbrev(val, "--exec") {
				return fmt.Sprintf("git archive %s (--exec) ist im Modus enforce blockiert", val)
			}
		case "clone", "fetch", "pull", "ls-remote":
			if isGitLongOptAbbrev(val, "--upload-pack") {
				return fmt.Sprintf("git %s %s (--upload-pack) ist im Modus enforce blockiert", sub, val)
			}
			if sub == "ls-remote" && isGitLongOptAbbrev(val, "--exec") {
				return fmt.Sprintf("git ls-remote %s (--exec) ist im Modus enforce blockiert", val)
			}
			if sub == "ls-remote" && !strings.HasPrefix(val, "--") && len(val) > 1 {
				flags := val[1:]
				for j := 0; j < len(flags); j++ {
					switch flags[j] {
					case 'u':
						return fmt.Sprintf("git ls-remote %s (--upload-pack) ist im Modus enforce blockiert", val)
					case 'o':
						if j+1 >= len(flags) && i+1 < len(args) {
							i++
						}
						j = len(flags)
					}
				}
			}
			if sub == "clone" {
				if isGitLongOptAbbrev(val, "--config") {
					var rawKV string
					if strings.ContainsRune(val, '=') {
						_, rawKV, _ = strings.Cut(val, "=")
					} else {
						if i+1 >= len(args) {
							return "git clone --config ohne Wert ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamischer Wert bei git clone --config ist im Modus enforce blockiert"
						}
						rawKV = args[i+1].value
						i++
					}
					key, _, _ := strings.Cut(strings.TrimSpace(rawKV), "=")
					keyLower := strings.ToLower(strings.TrimSpace(key))
					if isForbiddenGitConfigKey(keyLower) {
						return fmt.Sprintf("git clone --config %s ist im Modus enforce blockiert", keyLower)
					}
				} else if !strings.HasPrefix(val, "--") && len(val) > 1 {
					flags := val[1:]
					for j := 0; j < len(flags); j++ {
						switch flags[j] {
						case 'u':
							return fmt.Sprintf("git clone %s (--upload-pack) ist im Modus enforce blockiert", val)
						case 'c':
							var rawKV string
							if j+1 < len(flags) {
								rawKV = flags[j+1:]
							} else {
								if i+1 >= len(args) {
									return "git clone -c ohne Wert ist im Modus enforce blockiert"
								}
								if args[i+1].isDynamic() {
									return "dynamischer Wert bei git clone -c ist im Modus enforce blockiert"
								}
								rawKV = args[i+1].value
								i++
							}
							key, _, _ := strings.Cut(strings.TrimSpace(rawKV), "=")
							keyLower := strings.ToLower(strings.TrimSpace(key))
							if isForbiddenGitConfigKey(keyLower) {
								return fmt.Sprintf("git clone -c %s ist im Modus enforce blockiert", keyLower)
							}
							j = len(flags)
						case 'b', 'o', 'j':
							if j+1 >= len(flags) && i+1 < len(args) {
								i++
							}
							j = len(flags)
						}
					}
				}
			}
		}
	}
	return ""
}

type gitPushArgsResult struct {
	targetRef       string
	implicitRefspec bool
	remote          string
	safeRecurse     bool
	noFollowTags    bool
	noVerify        bool
	errMsg          string
}

func parseGitPushArgs(args []shellWord) gitPushArgsResult {
	var pos []shellWord
	afterEnd := false
	hasRepoFlag := false
	repoFlagVal := ""
	safeRecurse := false
	noFollowTags := false
	noVerify := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.isDynamic() {
			return gitPushArgsResult{errMsg: "dynamisches Argument bei git push ist im Modus enforce blockiert"}
		}
		val := w.value
		if !afterEnd && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && strings.HasPrefix(val, "-") && val != "-" {
			switch {
			case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
				return gitPushArgsResult{errMsg: "--git-dir ist bei git push im Modus enforce blockiert"}
			case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
				return gitPushArgsResult{errMsg: "--work-tree ist bei git push im Modus enforce blockiert"}
			case val == "--all":
				return gitPushArgsResult{errMsg: "git push --all ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--mirror":
				return gitPushArgsResult{errMsg: "git push --mirror ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--tags":
				return gitPushArgsResult{errMsg: "git push --tags ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--follow-tags":
				return gitPushArgsResult{errMsg: "git push --follow-tags ist im Modus enforce wegen zusätzlicher Tag-Refs blockiert"}
			case val == "--no-follow-tags":
				noFollowTags = true
			case val == "--recurse-submodules":
				return gitPushArgsResult{errMsg: "git push --recurse-submodules ohne sicheren Modus (=no/=check) ist im Modus enforce blockiert"}
			case val == "--no-recurse-submodules":
				safeRecurse = true
			case strings.HasPrefix(val, "--recurse-submodules="):
				subMode := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(val, "--recurse-submodules=")))
				if subMode != "no" && subMode != "check" {
					return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert", val)}
				}
				safeRecurse = true
			case val == "--delete" || val == "-d":
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce blockiert", val)}
			case !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'd'):
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s (delete) ist im Modus enforce blockiert", val)}
			case val == "--repo":
				if i+1 >= len(args) {
					return gitPushArgsResult{errMsg: "git push --repo ohne Wert"}
				}
				if args[i+1].isDynamic() {
					return gitPushArgsResult{errMsg: "dynamisches --repo bei git push ist im Modus enforce blockiert"}
				}
				hasRepoFlag = true
				repoFlagVal = strings.TrimSpace(args[i+1].value)
				i++
			case strings.HasPrefix(val, "--repo="):
				hasRepoFlag = true
				repoFlagVal = strings.TrimSpace(strings.TrimPrefix(val, "--repo="))
			case val == "--receive-pack" || strings.HasPrefix(val, "--receive-pack=") ||
				val == "--exec" || strings.HasPrefix(val, "--exec="):
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce blockiert", val)}
			case val == "-o" || val == "--push-option":
				if i+1 >= len(args) {
					return gitPushArgsResult{errMsg: fmt.Sprintf("git push Option %q ohne Wert", val)}
				}
				if args[i+1].isDynamic() {
					return gitPushArgsResult{errMsg: fmt.Sprintf("dynamischer Wert für git push %s ist im Modus enforce blockiert", val)}
				}
				i++
			case val == "--no-verify":
				noVerify = true
			case val == "--verify":
				noVerify = false
			case strings.HasPrefix(val, "-o") && len(val) > 2:
			case strings.HasPrefix(val, "--push-option=") || strings.HasPrefix(val, "--signed=") ||
				strings.HasPrefix(val, "--force-with-lease="):
			case val == "-f" || val == "--force" || val == "--force-with-lease" || val == "--force-if-includes" ||
				val == "-u" || val == "--set-upstream" || val == "-n" || val == "--dry-run" ||
				val == "-v" || val == "--verbose" || val == "-q" || val == "--quiet" ||
				val == "--porcelain" || val == "--progress" || val == "--no-progress" ||
				val == "--atomic" || val == "--no-atomic" ||
				val == "--signed" || val == "--no-signed" || val == "--thin" || val == "--no-thin" ||
				val == "--ipv4" || val == "-4" || val == "--ipv6" || val == "-6":
			case !strings.HasPrefix(val, "--") && len(val) > 2 && isValidPushShortFlagCluster(val[1:]):
			default:
				return gitPushArgsResult{errMsg: fmt.Sprintf("unbekannte Option %q bei git push ist im Modus enforce blockiert", val)}
			}
			continue
		}
		pos = append(pos, w)
	}

	if hasRepoFlag && len(pos) > 0 {
		return gitPushArgsResult{errMsg: "Kombination aus --repo und Positionsargumenten bei git push ist nicht eindeutig"}
	}

	switch len(pos) {
	case 0:
		if hasRepoFlag && isDangerousGitTransportURL(repoFlagVal) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repoFlagVal)}
		}
		if hasRepoFlag && (repoFlagVal == "" || strings.ContainsAny(repoFlagVal, "*?[")) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push --repo ist nicht eindeutig", repoFlagVal)}
		}
		return gitPushArgsResult{
			targetRef:       "HEAD",
			implicitRefspec: true,
			remote:          repoFlagVal,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
		}
	case 1:
		repo := strings.TrimSpace(pos[0].value)
		if isDangerousGitTransportURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repo)}
		}
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)}
		}
		if strings.HasPrefix(repo, ":") || strings.HasPrefix(repo, "+:") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", repo)}
		}
		if strings.Contains(repo, ":") && !looksLikeRemoteURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Zielargument %q bei git push ist ohne explizites Remote nicht eindeutig", repo)}
		}
		return gitPushArgsResult{
			targetRef:       "HEAD",
			implicitRefspec: true,
			remote:          repo,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
		}
	case 2:
		repo := strings.TrimSpace(pos[0].value)
		if isDangerousGitTransportURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repo)}
		}
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)}
		}
		ref, refErr := parseGitPushRefspec(pos[1])
		return gitPushArgsResult{
			targetRef:       ref,
			implicitRefspec: false,
			remote:          repo,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
			errMsg:          refErr,
		}
	default:
		return gitPushArgsResult{errMsg: "mehrere Ziel-Refs bei git push sind im Modus enforce nicht eindeutig"}
	}
}

func isValidPushShortFlagCluster(cluster string) bool {
	for i := 0; i < len(cluster); i++ {
		switch cluster[i] {
		case 'f', 'u', 'n', 'v', 'q', '4', '6':
		default:
			return false
		}
	}
	return true
}

func looksLikeRemoteURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	if at := strings.IndexByte(s, '@'); at > 0 {
		if colon := strings.IndexByte(s[at+1:], ':'); colon > 0 {
			return true
		}
	}
	return false
}

func parseGitPushRefspec(w shellWord) (string, string) {
	if w.hasWildcard || strings.ContainsAny(w.value, "*?[") {
		return "", fmt.Sprintf("Wildcard in Push-Refspec %q ist im Modus enforce blockiert", w.value)
	}
	spec := strings.TrimSpace(w.value)
	spec = strings.TrimPrefix(spec, "+")
	if spec == "" {
		return "", "leere Push-Refspec ist im Modus enforce blockiert"
	}
	if strings.HasPrefix(spec, ":") {
		return "", fmt.Sprintf("Push-Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", w.value)
	}
	if src, dst, hasColon := strings.Cut(spec, ":"); hasColon {
		if strings.TrimSpace(src) == "" {
			return "", fmt.Sprintf("Push-Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", w.value)
		}
		if strings.TrimSpace(dst) == "" || strings.Contains(dst, ":") {
			return "", fmt.Sprintf("ungültige oder mehrdeutige Push-Refspec %q", w.value)
		}
		spec = strings.TrimSpace(src)
	}
	if _, err := validateDeliveryTargetRef(spec); err != nil {
		return "", err.Error()
	}
	return spec, ""
}

func validateDeliveryTargetRef(ref string) (string, error) {
	clean, err := validateGitRef("Ziel-Ref", ref)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(clean, "*?[:") || strings.Contains(clean, "..") || strings.Contains(clean, "@{") {
		return "", fmt.Errorf("Ziel-Ref %q enthält nicht eindeutige Muster oder Bereichsoperatoren", ref)
	}
	return clean, nil
}

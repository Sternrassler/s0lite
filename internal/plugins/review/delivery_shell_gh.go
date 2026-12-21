package review

import (
	"fmt"
	"strconv"
	"strings"
)

func isKnownGhBuiltin(group string) bool {
	switch group {
	case "alias", "api", "attestation", "auth", "browse", "cache", "codespace",
		"completion", "config", "copilot", "extension", "gist", "gpg-key",
		"help", "issue", "label", "org", "pr", "project", "release", "repo",
		"ruleset", "run", "search", "secret", "ssh-key", "status", "variable",
		"version", "workflow":
		return true
	default:
		return false
	}
}

func ghFlagTakesValue(label, flag string) bool {
	switch label {
	case "gh pr create", "gh pr new":
		switch flag {
		case "-t", "--title", "-b", "--body", "-F", "--body-file", "-B", "--base",
			"-a", "--assignee", "-l", "--label", "-m", "--milestone", "-p", "--project",
			"-r", "--reviewer", "-T", "--template", "--recover":
			return true
		}
	case "gh pr merge":
		switch flag {
		case "-b", "--body", "-F", "--body-file", "-t", "--subject",
			"--match-head-commit", "--author-email":
			return true
		}
	case "gh release create", "gh release new":
		switch flag {
		case "-t", "--title", "-n", "--notes", "-F", "--notes-file",
			"--notes-start-tag", "--discussion-category":
			return true
		}
	}
	return false
}

func analyzeGhCommand(assigns []envAssign, _ []dirChange, args []shellWord) (isDelivery bool, label string, targetRef string, releaseTag string, reason string) {
	hasRepoFlag := false
	repoFlagName := ""

	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return false, "", "", "", "dynamische Option bei gh ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-R" || val == "--repo":
			if i+1 >= len(args) {
				return false, "", "", "", fmt.Sprintf("gh-Option %q ohne Wert", val)
			}
			if args[i+1].isDynamic() {
				return false, "", "", "", "dynamisches --repo bei gh ist im Modus enforce blockiert"
			}
			hasRepoFlag = true
			repoFlagName = val
			i += 2
			continue
		case strings.HasPrefix(val, "--repo=") || strings.HasPrefix(val, "-R=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
			hasRepoFlag = true
			repoFlagName = val
			i++
			continue
		}
		i++
	}

	if i >= len(args) {
		return false, "", "", "", ""
	}
	group := args[i]
	if group.isDynamic() {
		return false, "", "", "", "dynamisches gh-Subkommando ist im Modus enforce blockiert"
	}
	if group.value == "alias" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() || act.value == "set" || act.value == "import" {
				return false, "", "", "", fmt.Sprintf("gh alias %s ist im Modus enforce blockiert", act.value)
			}
		}
		return false, "", "", "", ""
	}
	if !isKnownGhBuiltin(group.value) {
		return false, "", "", "", fmt.Sprintf("unbekanntes gh-Subkommando oder gh-Alias %q ist im Modus enforce blockiert", group.value)
	}
	if group.value == "api" {
		if apiErr := checkGhApiInvocation(args[i+1:]); apiErr != "" {
			return false, "gh api", "", "", apiErr
		}
		return false, "", "", "", ""
	}
	if group.value == "workflow" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() {
				return false, "", "", "", "dynamische gh-workflow-Aktion ist im Modus enforce blockiert"
			}
			if act.value == "run" {
				return false, "gh workflow run", "", "", "gh workflow run ist im Modus enforce blockiert"
			}
		}
		return false, "", "", "", ""
	}
	if group.value == "repo" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() {
				return false, "", "", "", "dynamische gh-repo-Aktion ist im Modus enforce blockiert"
			}
			switch act.value {
			case "sync":
				return false, "gh repo sync", "", "", "gh repo sync ist im Modus enforce blockiert"
			case "create", "new":
				if pushErr := checkGhRepoCreatePush(args[i+2:]); pushErr != "" {
					return false, "gh repo " + act.value, "", "", pushErr
				}
			}
		}
		return false, "", "", "", ""
	}
	if group.value != "pr" && group.value != "release" {
		return false, "", "", "", ""
	}
	if i+1 >= len(args) {
		return false, "", "", "", ""
	}
	action := args[i+1]
	if action.isDynamic() {
		return false, "", "", "", fmt.Sprintf("dynamische gh-%s-Aktion ist im Modus enforce blockiert", group.value)
	}
	if group.value == "release" && action.value == "edit" {
		if editErr := checkGhReleaseEditInvocation(args[i+2:]); editErr != "" {
			return false, "gh release edit", "", "", editErr
		}
		return false, "", "", "", ""
	}
	if group.value == "pr" && action.value == "ready" {
		if isUndo, readyErr := checkGhPrReadyUndo(args[i+2:]); readyErr != "" {
			return false, "gh pr ready", "", "", readyErr
		} else if isUndo {
			return false, "", "", "", ""
		}
	}

	isDeliv := (group.value == "pr" && (action.value == "create" || action.value == "new" || action.value == "merge" || action.value == "ready")) ||
		(group.value == "release" && (action.value == "create" || action.value == "new" || action.value == "upload"))
	if !isDeliv {
		return false, "", "", "", ""
	}

	label = "gh " + group.value + " " + action.value
	if envErr := hasForbiddenGhEnv(assigns); envErr != "" {
		return true, label, "", "", envErr
	}
	if hasRepoFlag {
		return true, label, "", "", fmt.Sprintf("%s: explizites Ziel-Repository (%s) ist im Modus enforce wegen nicht eindeutiger Repo-Bindung blockiert", label, repoFlagName)
	}

	ref, relTag, errMsg := parseGhDeliveryRefArgs(label, args[i+2:])
	if errMsg != "" {
		return true, label, "", "", errMsg
	}
	return true, label, ref, relTag, ""
}

func parseGhDeliveryRefArgs(label string, args []shellWord) (string, string, string) {
	var headRef string
	var targetRef string
	var positionalArgs []string
	afterEnd := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "", "", fmt.Sprintf("dynamische Substitution bei %s ist im Modus enforce blockiert", label)
		}
		val := w.value
		if !afterEnd && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd {
			switch {
			case val == "--head" || val == "-H":
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option %s ohne Ref-Wert", label, val)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei %s ist im Modus enforce blockiert", label, val)
				}
				if errMsg := assignUniqueRef(&headRef, next, label, val); errMsg != "" {
					return "", "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--head=") || strings.HasPrefix(val, "-H="):
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --head ist im Modus enforce blockiert", label)
				}
				_, rawRef, _ := strings.Cut(val, "=")
				if errMsg := assignUniqueRef(&headRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--head"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case strings.HasPrefix(val, "-H") && len(val) > 2:
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei -H ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&headRef, shellWord{value: val[2:], hasWildcard: w.hasWildcard}, label, "-H"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case val == "--target":
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option --target ohne Ref-Wert", label)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&targetRef, next, label, "--target"); errMsg != "" {
					return "", "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--target="):
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				rawRef := strings.TrimPrefix(val, "--target=")
				if errMsg := assignUniqueRef(&targetRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--target"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case val == "--repo" || val == "-R" || strings.HasPrefix(val, "--repo=") || strings.HasPrefix(val, "-R=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
				return "", "", fmt.Sprintf("%s: explizites Ziel-Repository (%s) ist im Modus enforce wegen nicht eindeutiger Repo-Bindung blockiert", label, val)

			case ghFlagTakesValue(label, val):
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option %s ohne Wert", label, val)
				}
				next := args[i+1]
				if next.hasCmdSub || next.hasANSI {
					return "", "", fmt.Sprintf("dynamische Substitution bei %s %s ist im Modus enforce blockiert", label, val)
				}
				if val == "--match-head-commit" && next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamischer Wert bei --match-head-commit ist im Modus enforce blockiert", label)
				}
				i++
				continue

			case strings.HasPrefix(val, "-") && val != "-":
				continue
			}
		}

		// Positionsargument: bei variabler Expansion oder Wildcards in Ref/Tag blockieren.
		if w.isDynamic() {
			return "", "", fmt.Sprintf("%s: dynamisches Positionsargument ist im Modus enforce blockiert", label)
		}
		if w.hasWildcard || strings.ContainsAny(val, "*?[") {
			return "", "", fmt.Sprintf("%s: Wildcards in Zielargument %q sind im Modus enforce blockiert", label, val)
		}
		positionalArgs = append(positionalArgs, val)
	}

	if headRef != "" && targetRef != "" && headRef != targetRef {
		return "", "", fmt.Sprintf("%s: widersprüchliche Ziel-Refs (--head=%q, --target=%q)", label, headRef, targetRef)
	}
	switch label {
	case "gh pr merge", "gh pr ready":
		if len(positionalArgs) > 0 {
			return "", "", fmt.Sprintf("%s mit explizitem PR-Ziel %q ist im Modus enforce wegen nicht eindeutig verifizierbarer PR-Head-Ref blockiert", label, positionalArgs[0])
		}
	case "gh release create", "gh release new", "gh release upload":
		releaseTag := ""
		if len(positionalArgs) > 0 {
			cleanTag, tagErr := validateDeliveryTargetRef(positionalArgs[0])
			if tagErr != nil {
				return "", "", fmt.Sprintf("%s: ungültiger Tag %q: %v", label, positionalArgs[0], tagErr)
			}
			releaseTag = cleanTag
		}
		if targetRef != "" {
			return targetRef, releaseTag, ""
		}
		if headRef != "" {
			return headRef, releaseTag, ""
		}
		return "", releaseTag, ""
	}
	if headRef != "" {
		return headRef, "", ""
	}
	if targetRef != "" {
		return targetRef, "", ""
	}
	return "HEAD", "", ""
}

func checkGhApiInvocation(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh api ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei gh api ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-X" || val == "--method":
			if i+1 >= len(args) {
				return fmt.Sprintf("gh api %s ohne HTTP-Methode ist im Modus enforce blockiert", val)
			}
			next := args[i+1]
			if next.isDynamic() {
				return fmt.Sprintf("dynamische HTTP-Methode bei gh api %s ist im Modus enforce blockiert", val)
			}
			if !strings.EqualFold(strings.TrimSpace(next.value), "GET") {
				return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", next.value)
			}
			i++
		case strings.HasPrefix(val, "--method=") || strings.HasPrefix(val, "-X="):
			_, method, _ := strings.Cut(val, "=")
			if !strings.EqualFold(strings.TrimSpace(method), "GET") {
				return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", method)
			}
		case val == "-f" || val == "-F" || val == "--field" || val == "--raw-field" ||
			strings.HasPrefix(val, "--field=") || strings.HasPrefix(val, "--raw-field="):
			return fmt.Sprintf("gh api mit Schreibfeld (%s) ist im Modus enforce blockiert", val)
		case val == "--input" || strings.HasPrefix(val, "--input="):
			return fmt.Sprintf("gh api mit Eingabedaten (%s) ist im Modus enforce blockiert", val)
		case val == "--header" || val == "--jq" || val == "--template" || val == "--hostname" ||
			val == "--cache" || val == "--preview":
			if i+1 < len(args) {
				i++
			}
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				switch ch {
				case 'f', 'F':
					return fmt.Sprintf("gh api mit Schreibfeld (%s) ist im Modus enforce blockiert", val)
				case 'X':
					var method string
					if j+1 < len(flags) {
						method = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "gh api -X ohne HTTP-Methode ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamische HTTP-Methode bei gh api -X ist im Modus enforce blockiert"
						}
						method = args[i+1].value
						i++
					}
					if !strings.EqualFold(strings.TrimSpace(method), "GET") {
						return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", method)
					}
					j = len(flags)
				case 'H', 'q', 't', 'p':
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

func checkGhReleaseEditInvocation(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh release edit ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() {
			return "dynamisches Argument bei gh release edit ist im Modus enforce blockiert"
		}
		switch {
		case strings.HasPrefix(val, "--draft="):
			raw := strings.TrimSpace(strings.TrimPrefix(val, "--draft="))
			if b, err := strconv.ParseBool(raw); err != nil || !b {
				return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
			}
		case val == "--draft":
			if i+1 < len(args) {
				next := args[i+1]
				if next.isDynamic() {
					return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
				}
				if b, err := strconv.ParseBool(strings.TrimSpace(next.value)); err == nil && !b {
					return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
				}
			}
		case val == "-t" || val == "--title" || val == "-n" || val == "--notes" || val == "-F" || val == "--notes-file" ||
			val == "--tag" || val == "--target" || val == "--discussion-category" || val == "-R" || val == "--repo":
			if i+1 < len(args) {
				if args[i+1].hasCmdSub || args[i+1].hasANSI {
					return "dynamische Substitution bei gh release edit ist im Modus enforce blockiert"
				}
				i++
			}
		}
	}
	return ""
}

func checkGhRepoCreatePush(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh repo create ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() {
			return "dynamisches Argument bei gh repo create ist im Modus enforce blockiert"
		}
		switch {
		case val == "--push":
			return "gh repo create --push ist im Modus enforce blockiert"
		case strings.HasPrefix(val, "--push="):
			raw := strings.TrimSpace(strings.TrimPrefix(val, "--push="))
			if b, err := strconv.ParseBool(raw); err != nil || b {
				return fmt.Sprintf("gh repo create %s ist im Modus enforce blockiert", val)
			}
		case val == "-d" || val == "--description" || val == "-g" || val == "--gitignore" ||
			val == "-h" || val == "--homepage" || val == "-l" || val == "--license" ||
			val == "-p" || val == "--template" || val == "-r" || val == "--remote" ||
			val == "-s" || val == "--source" || val == "-t" || val == "--team":
			if i+1 < len(args) {
				if args[i+1].hasCmdSub || args[i+1].hasANSI {
					return "dynamische Substitution bei gh repo create ist im Modus enforce blockiert"
				}
				i++
			}
		}
	}
	return ""
}

func checkGhPrReadyUndo(args []shellWord) (bool, string) {
	hasUndo := false
	for _, w := range args {
		if w.hasCmdSub || w.hasANSI {
			return false, "dynamische Substitution bei gh pr ready ist im Modus enforce blockiert"
		}
		if !w.isDynamic() && w.value == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return false, "dynamische Option bei gh pr ready ist im Modus enforce blockiert"
		}
		if w.value == "--undo" || strings.EqualFold(w.value, "--undo=true") || w.value == "--undo=1" {
			hasUndo = true
		}
	}
	return hasUndo, ""
}

func assignUniqueRef(dst *string, w shellWord, label, flag string) string {
	if w.hasWildcard || strings.ContainsAny(w.value, "*?[") {
		return fmt.Sprintf("%s: Wildcards in %s %q sind im Modus enforce blockiert", label, flag, w.value)
	}
	clean, err := validateDeliveryTargetRef(w.value)
	if err != nil {
		return fmt.Sprintf("%s: ungültige Ref bei %s: %v", label, flag, err)
	}
	if *dst != "" && *dst != clean {
		return fmt.Sprintf("%s: mehrfache widersprüchliche %s-Angaben (%q vs %q)", label, flag, *dst, clean)
	}
	*dst = clean
	return ""
}

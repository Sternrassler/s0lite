package review

import (
	"fmt"
	"path/filepath"
	"strings"
)

func unwrapCommandPrefix(words []shellWord) (assigns []envAssign, rest []shellWord, dirChanges []dirChange, queryOnly bool, sawExec bool, blockErr string) {
	i := 0
	for i < len(words) {
		w := words[i]
		if w.isEnvAssign {
			assigns = append(assigns, envAssignFromWord(w))
			i++
			continue
		}
		if w.isDynamic() {
			break
		}
		base := filepath.Base(w.value)
		switch base {
		case "env":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isEnvAssign {
					assigns = append(assigns, envAssignFromWord(cur))
					i++
					continue
				}
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei env ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--ignore-environment":
					assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
					i++
				case val == "--null" || val == "--debug":
					i++
				case val == "--unset" || val == "--chdir" || val == "--split-string":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
					}
					next := words[i+1]
					if val == "--unset" {
						if next.isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches env --unset ist im Modus enforce blockiert"
						}
						if name := strings.TrimSpace(next.value); name != "" {
							assigns = append(assigns, envAssign{name: name})
						}
					}
					if val == "--chdir" {
						if errMsg := validateLiteralDirWord(next, "env --chdir"); errMsg != "" {
							return assigns, nil, dirChanges, false, sawExec, errMsg
						}
						dirChanges = append(dirChanges, dirChange{Path: next.value, Physical: true})
					}
					if val == "--split-string" {
						if next.isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches env --split-string ist im Modus enforce blockiert"
						}
						if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
							return assigns, nil, dirChanges, false, sawExec, reason
						} else if subIntent != nil {
							return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
						}
					}
					i += 2
				case strings.HasPrefix(val, "--unset="):
					if name := strings.TrimSpace(strings.TrimPrefix(val, "--unset=")); name != "" {
						assigns = append(assigns, envAssign{name: name})
					}
					i++
				case strings.HasPrefix(val, "--chdir="):
					dir := strings.TrimPrefix(val, "--chdir=")
					if errMsg := validateLiteralDirString(dir, "env --chdir"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case strings.HasPrefix(val, "--split-string="):
					script := strings.TrimPrefix(val, "--split-string=")
					if subIntent, reason := analyzeShellScript(script, true); reason != "" {
						return assigns, nil, dirChanges, false, sawExec, reason
					} else if subIntent != nil {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
					}
					i++
				case !strings.HasPrefix(val, "--") && len(val) > 1:
					flags := val[1:]
					for j := 0; j < len(flags); j++ {
						switch flags[j] {
						case 'i':
							assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
						case 'u':
							if j+1 < len(flags) {
								if name := strings.TrimSpace(flags[j+1:]); name != "" {
									assigns = append(assigns, envAssign{name: name})
								}
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if next.isDynamic() {
									return assigns, nil, dirChanges, false, sawExec, "dynamisches env -u ist im Modus enforce blockiert"
								}
								if name := strings.TrimSpace(next.value); name != "" {
									assigns = append(assigns, envAssign{name: name})
								}
								i++
							}
							j = len(flags)
						case 'C':
							if j+1 < len(flags) {
								dir := flags[j+1:]
								if errMsg := validateLiteralDirString(dir, "env -C"); errMsg != "" {
									return assigns, nil, dirChanges, false, sawExec, errMsg
								}
								dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if errMsg := validateLiteralDirWord(next, "env -C"); errMsg != "" {
									return assigns, nil, dirChanges, false, sawExec, errMsg
								}
								dirChanges = append(dirChanges, dirChange{Path: next.value, Physical: true})
								i++
							}
							j = len(flags)
						case 'S':
							var script string
							if j+1 < len(flags) {
								script = flags[j+1:]
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if next.isDynamic() {
									return assigns, nil, dirChanges, false, sawExec, "dynamisches env -S ist im Modus enforce blockiert"
								}
								script = next.value
								i++
							}
							if subIntent, reason := analyzeShellScript(script, true); reason != "" {
								return assigns, nil, dirChanges, false, sawExec, reason
							} else if subIntent != nil {
								return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
							}
							j = len(flags)
						}
					}
					i++
				default:
					i++
				}
			}
			continue

		case "command":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei command ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if (val == "-v" || val == "-V") && !sawExec {
					return assigns, nil, dirChanges, true, sawExec, ""
				}
				i++
			}
			continue

		case "exec":
			sawExec = true
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei exec ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch val {
				case "-c":
					assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
					i++
				case "-l":
					i++
				case "-a":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, "exec-Option \"-a\" ohne Wert"
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei exec -a ist im Modus enforce blockiert"
					}
					i += 2
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte exec-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "nohup", "builtin", "eatmydata":
			i++
			if i < len(words) && !words[i].isDynamic() && words[i].value == "--" {
				i++
			}
			continue

		case "time":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei time ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-p" || val == "--portability" || val == "-v" || val == "--verbose" ||
					val == "-a" || val == "--append" || val == "-q" || val == "--quiet":
					i++
				case val == "-f" || val == "--format" || val == "-o" || val == "--output":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("time-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei time ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--format=") || strings.HasPrefix(val, "--output=") ||
					(len(val) > 2 && (val[1] == 'f' || val[1] == 'o')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte time-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "timeout":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei timeout ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-v" || val == "--verbose" || val == "--preserve-status" || val == "--foreground":
					i++
				case val == "-k" || val == "--kill-after" || val == "-s" || val == "--signal":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("timeout-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei timeout ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--kill-after=") || strings.HasPrefix(val, "--signal=") ||
					(len(val) > 2 && (val[1] == 'k' || val[1] == 's')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte timeout-Option %q ist im Modus enforce blockiert", val)
				}
			}
			if i >= len(words) {
				break
			}
			if words[i].isDynamic() {
				return assigns, nil, dirChanges, false, sawExec, "dynamische Dauer bei timeout ist im Modus enforce blockiert"
			}
			i++
			continue

		case "nice":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei nice ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-n" || val == "--adjustment":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("nice-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei nice ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--adjustment=") || (strings.HasPrefix(val, "-n") && len(val) > 2) || isLegacyNiceAdjustment(val):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte nice-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "ionice":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei ionice ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-h" || val == "--help" || val == "-V" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-t" || val == "--ignore":
					i++
				case val == "-c" || val == "--class" || val == "-n" || val == "--classdata" ||
					val == "-p" || val == "--pid" || val == "-P" || val == "--pgid" || val == "-u" || val == "--uid":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("ionice-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei ionice ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--class=") || strings.HasPrefix(val, "--classdata=") ||
					strings.HasPrefix(val, "--pid=") || strings.HasPrefix(val, "--pgid=") || strings.HasPrefix(val, "--uid=") ||
					(len(val) > 2 && (val[1] == 'c' || val[1] == 'n' || val[1] == 'p' || val[1] == 'P' || val[1] == 'u')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte ionice-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "stdbuf":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei stdbuf ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-i" || val == "--input" || val == "-o" || val == "--output" || val == "-e" || val == "--error":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("stdbuf-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei stdbuf ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--input=") || strings.HasPrefix(val, "--output=") || strings.HasPrefix(val, "--error=") ||
					(len(val) > 2 && (val[1] == 'i' || val[1] == 'o' || val[1] == 'e')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte stdbuf-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "sudo":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isEnvAssign {
					assigns = append(assigns, envAssignFromWord(cur))
					i++
					continue
				}
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "-V" || val == "--version" || val == "-l" || val == "--list" ||
					val == "-v" || val == "--validate" || val == "-k" || val == "--reset-timestamp" || val == "-K" || val == "--remove-timestamp":
					i++
				case val == "-s" || val == "--shell" || val == "-i" || val == "--login":
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo %s (Shell-Aufruf) ist im Modus enforce blockiert", val)
				case val == "-R" || val == "--chroot" || strings.HasPrefix(val, "--chroot=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
					return assigns, nil, dirChanges, false, sawExec, "sudo --chroot ist im Modus enforce blockiert"
				case val == "-D" || val == "--chdir":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo-Option %q ohne Wert", val)
					}
					if errMsg := validateLiteralDirWord(words[i+1], "sudo -D"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: words[i+1].value, Physical: true})
					i += 2
				case strings.HasPrefix(val, "--chdir="):
					dir := strings.TrimPrefix(val, "--chdir=")
					if errMsg := validateLiteralDirString(dir, "sudo --chdir"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case strings.HasPrefix(val, "-D") && len(val) > 2:
					dir := val[2:]
					if errMsg := validateLiteralDirString(dir, "sudo -D"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case val == "-A" || val == "--askpass" || val == "-b" || val == "--background" ||
					val == "-E" || val == "--preserve-env" || val == "-H" || val == "--set-home" ||
					val == "-n" || val == "--non-interactive" || val == "-P" || val == "--preserve-groups" ||
					val == "-S" || val == "--stdin" || strings.HasPrefix(val, "--preserve-env="):
					i++
				case val == "-h":
					if i+1 < len(words) && !strings.HasPrefix(words[i+1].value, "-") {
						if words[i+1].isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo -h ist im Modus enforce blockiert"
						}
						i += 2
					} else {
						i++
					}
				case val == "-u" || val == "--user" || val == "-g" || val == "--group" ||
					val == "--host" || val == "-p" || val == "--prompt" ||
					val == "-r" || val == "--role" || val == "-t" || val == "--type" ||
					val == "-C" || val == "--close-from" || val == "-T" || val == "--command-timeout" ||
					val == "-U" || val == "--other-user":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--user=") || strings.HasPrefix(val, "--group=") ||
					strings.HasPrefix(val, "--host=") || strings.HasPrefix(val, "--prompt=") ||
					strings.HasPrefix(val, "--role=") || strings.HasPrefix(val, "--type=") ||
					strings.HasPrefix(val, "--close-from=") || strings.HasPrefix(val, "--command-timeout=") ||
					strings.HasPrefix(val, "--other-user=") ||
					(len(val) > 2 && (val[1] == 'u' || val[1] == 'g' || val[1] == 'p' || val[1] == 'r' || val[1] == 't' || val[1] == 'C' || val[1] == 'T' || val[1] == 'U')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte sudo-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "doas":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei doas ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-s":
					return assigns, nil, dirChanges, false, sawExec, "doas -s (Shell-Aufruf) ist im Modus enforce blockiert"
				case val == "-L" || val == "-n":
					i++
				case val == "-C" || val == "-u" || val == "-a":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("doas-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei doas ist im Modus enforce blockiert"
					}
					i += 2
				case len(val) > 2 && (val[1] == 'C' || val[1] == 'u' || val[1] == 'a'):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte doas-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "chronic":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei chronic ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-e" || val == "-v" || val == "-ev" || val == "-ve" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte chronic-Option %q ist im Modus enforce blockiert", val)
			}
			continue

		case "unbuffer":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei unbuffer ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-p" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte unbuffer-Option %q ist im Modus enforce blockiert", val)
			}
			continue

		case "setsid":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei setsid ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-c" || val == "--ctty" || val == "-f" || val == "--fork" || val == "-w" || val == "--wait" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte setsid-Option %q ist im Modus enforce blockiert", val)
			}
			continue
		}
		break
	}
	return assigns, words[i:], dirChanges, false, sawExec, ""
}

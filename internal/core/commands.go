package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ErrCommandNotFound wird zurückgegeben, wenn kein passender Befehl registriert ist.
var ErrCommandNotFound = errors.New("Befehl nicht gefunden")

// Command beschreibt einen registrierbaren CLI- oder Slash-Befehl.
type Command struct {
	Name        string
	Description string
	Aliases     []string
	Options     map[string]string
	Run         func(ctx context.Context, args string) (int, error)
	Extras      map[string]any
}

type commandEntry struct {
	cmd    *Command
	plugin string
}

// CommandRegistry verwaltet registrierte Befehle und Aliase.
type CommandRegistry struct {
	mu              sync.RWMutex
	commands        map[string]*commandEntry
	aliases         map[string]string
	disabledPlugins map[string]bool
}

// NewCommandRegistry erstellt eine isolierte Command-Registry.
func NewCommandRegistry() *CommandRegistry {
	return &CommandRegistry{
		commands: make(map[string]*commandEntry),
		aliases:  make(map[string]string),
	}
}

// Commands ist die globale Standard-Command-Registry.
var Commands = NewCommandRegistry()

func (r *CommandRegistry) setDisabledPlugins(disabled map[string]bool) {
	cp := make(map[string]bool, len(disabled))
	for k, v := range disabled {
		if v {
			cp[k] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabledPlugins = cp
}

func (r *CommandRegistry) purgePlugin(name string) {
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, entry := range r.commands {
		if entry.plugin != name {
			continue
		}
		for _, alias := range entry.cmd.Aliases {
			a := strings.ToLower(strings.TrimSpace(alias))
			if r.aliases[a] == key {
				delete(r.aliases, a)
			}
		}
		delete(r.commands, key)
	}
}

func (r *CommandRegistry) resolveActivePlugin() string {
	return currentActivePluginForCommandRegistry(r)
}

func (r *CommandRegistry) isEntryEnabledLocked(entry *commandEntry) bool {
	if entry == nil || entry.cmd == nil {
		return false
	}
	if entry.plugin != "" && r.disabledPlugins[entry.plugin] {
		return false
	}
	return true
}

func (r *CommandRegistry) registerForPlugin(cmd Command, pluginName string) {
	key := strings.ToLower(strings.TrimSpace(cmd.Name))
	if key == "" {
		return
	}

	cp := cmd
	cp.Name = strings.TrimSpace(cmd.Name)
	if len(cmd.Aliases) > 0 {
		cp.Aliases = append([]string(nil), cmd.Aliases...)
	}
	if len(cmd.Options) > 0 {
		cp.Options = make(map[string]string, len(cmd.Options))
		for k, v := range cmd.Options {
			cp.Options[k] = v
		}
	}
	if len(cmd.Extras) > 0 {
		cp.Extras = make(map[string]any, len(cmd.Extras))
		for k, v := range cmd.Extras {
			cp.Extras[k] = v
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if old, exists := r.commands[key]; exists {
		for _, alias := range old.cmd.Aliases {
			a := strings.ToLower(strings.TrimSpace(alias))
			if r.aliases[a] == key {
				delete(r.aliases, a)
			}
		}
	}

	r.commands[key] = &commandEntry{cmd: &cp, plugin: pluginName}
	for _, alias := range cp.Aliases {
		a := strings.ToLower(strings.TrimSpace(alias))
		if a != "" && a != key {
			r.aliases[a] = key
		}
	}
}

// Register fügt einen Befehl inklusive seiner Aliase in die Registry ein.
func (r *CommandRegistry) Register(cmd Command) {
	r.registerForPlugin(cmd, r.resolveActivePlugin())
}

// ListCommands gibt alle registrierten Befehle alphabetisch sortiert zurück.
func (r *CommandRegistry) ListCommands() []*Command {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]*Command, 0, len(r.commands))
	for _, entry := range r.commands {
		if !r.isEntryEnabledLocked(entry) {
			continue
		}
		cp := *entry.cmd
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *Command) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

type commandArgsContextKey struct{}
type commandSlashContextKey struct{}

// CommandArgsFromContext liefert die ursprünglichen CLI-Argumente ohne Neuparsing,
// sofern der Befehl über RunArgv ausgeführt wurde.
func CommandArgsFromContext(ctx context.Context) ([]string, bool) {
	if ctx == nil {
		return nil, false
	}
	args, ok := ctx.Value(commandArgsContextKey{}).([]string)
	if !ok {
		return nil, false
	}
	return append([]string(nil), args...), true
}

func commandSlashFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	slash, _ := ctx.Value(commandSlashContextKey{}).(bool)
	return slash
}

func parseCommandToken(token string) string {
	head := strings.TrimSpace(token)
	if head == "" {
		return ""
	}
	if strings.HasPrefix(head, "/") {
		head = strings.TrimPrefix(head, "/")
	} else if strings.HasPrefix(head, "--") {
		head = strings.TrimPrefix(head, "--")
	} else if strings.HasPrefix(head, "-") && len(head) > 1 {
		head = strings.TrimPrefix(head, "-")
	}
	return strings.ToLower(strings.TrimSpace(head))
}

func parseCommandInput(input string) (name string, args string) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", ""
	}
	head := s
	rest := ""
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			head = s[:i]
			rest = strings.TrimSpace(s[i+1:])
			break
		}
	}
	return parseCommandToken(head), rest
}

func formatCLIArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	parts := make([]string, len(args))
	for i, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\r\"'\\") {
			parts[i] = strconv.Quote(arg)
		} else {
			parts[i] = arg
		}
	}
	return strings.Join(parts, " ")
}

func levenshteinDistance(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := 0; j <= len(rb); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, min(ins, sub))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func (r *CommandRegistry) suggestCommands(name string) []string {
	query := strings.ToLower(strings.TrimSpace(name))
	if query == "" {
		return nil
	}
	maxDist := 2
	if len([]rune(query)) <= 3 {
		maxDist = 1
	}

	type suggestion struct {
		name string
		dist int
	}

	r.mu.RLock()
	bestByName := make(map[string]int)
	consider := func(cmdName, candidate string) {
		cand := strings.ToLower(strings.TrimSpace(candidate))
		if cand == "" {
			return
		}
		d := levenshteinDistance(query, cand)
		if d > maxDist && !strings.HasPrefix(cand, query) {
			return
		}
		if prev, exists := bestByName[cmdName]; !exists || d < prev {
			bestByName[cmdName] = d
		}
	}
	for _, entry := range r.commands {
		if !r.isEntryEnabledLocked(entry) {
			continue
		}
		consider(entry.cmd.Name, entry.cmd.Name)
		for _, alias := range entry.cmd.Aliases {
			consider(entry.cmd.Name, alias)
		}
	}
	r.mu.RUnlock()

	if len(bestByName) == 0 {
		return nil
	}
	ranked := make([]suggestion, 0, len(bestByName))
	for cmdName, d := range bestByName {
		ranked = append(ranked, suggestion{name: cmdName, dist: d})
	}
	slices.SortFunc(ranked, func(a, b suggestion) int {
		if c := cmp.Compare(a.dist, b.dist); c != 0 {
			return c
		}
		return cmp.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
	})
	limit := min(len(ranked), 3)
	out := make([]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = ranked[i].name
	}
	return out
}

func helpHintText(slash bool) string {
	if slash {
		return `(Nutze "/help" für alle Befehle)`
	}
	return `(Nutze "help" oder "--help" für alle Befehle)`
}

func (r *CommandRegistry) commandNotFoundError(name string, slash bool) error {
	suggestions := r.suggestCommands(name)
	if len(suggestions) > 0 {
		quoted := make([]string, len(suggestions))
		for i, s := range suggestions {
			quoted[i] = strconv.Quote(s)
		}
		return fmt.Errorf("%w: %s — Meinten Sie %s? %s", ErrCommandNotFound, name, strings.Join(quoted, ", "), helpHintText(slash))
	}
	return fmt.Errorf("%w: %s %s", ErrCommandNotFound, name, helpHintText(slash))
}

func (r *CommandRegistry) findByName(name string) (*Command, bool) {
	if name == "" {
		return nil, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if entry, ok := r.commands[name]; ok {
		if !r.isEntryEnabledLocked(entry) {
			return nil, false
		}
		cp := *entry.cmd
		return &cp, true
	}
	if primary, ok := r.aliases[name]; ok {
		if entry, exists := r.commands[primary]; exists && r.isEntryEnabledLocked(entry) {
			cp := *entry.cmd
			return &cp, true
		}
	}
	return nil, false
}

// Find sucht einen Befehl anhand von Name, Alias, "/name", "--name" oder "-name".
func (r *CommandRegistry) Find(input string) (*Command, bool) {
	name, _ := parseCommandInput(input)
	return r.findByName(name)
}

// Run parst "name args", "/name args", "--name" oder "-name" und führt den zugehörigen Befehl aus.
func (r *CommandRegistry) Run(ctx context.Context, input string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	slash := strings.HasPrefix(strings.TrimSpace(input), "/")
	name, args := parseCommandInput(input)
	if name == "" {
		return 1, fmt.Errorf("%w: kein Befehl angegeben %s", ErrCommandNotFound, helpHintText(slash))
	}

	cmd, ok := r.findByName(name)
	if !ok {
		return 1, r.commandNotFoundError(name, slash)
	}
	if cmd.Run == nil {
		return 1, fmt.Errorf("Befehl %q hat keinen Handler", cmd.Name)
	}
	runCtx := context.WithValue(ctx, commandSlashContextKey{}, slash)
	return cmd.Run(runCtx, args)
}

// RunArgv führt einen CLI-Befehl direkt aus argv aus, ohne Argumentgrenzen
// durch strings.Join und anschließendes Neuparsing zu verlieren.
func (r *CommandRegistry) RunArgv(ctx context.Context, argv []string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(argv) == 0 {
		return 1, fmt.Errorf("%w: kein Befehl angegeben %s", ErrCommandNotFound, helpHintText(false))
	}
	name := parseCommandToken(argv[0])
	if name == "" {
		return 1, fmt.Errorf("%w: kein Befehl angegeben %s", ErrCommandNotFound, helpHintText(false))
	}

	cmd, ok := r.findByName(name)
	if !ok {
		return 1, r.commandNotFoundError(name, false)
	}
	if cmd.Run == nil {
		return 1, fmt.Errorf("Befehl %q hat keinen Handler", cmd.Name)
	}

	rawArgs := append([]string(nil), argv[1:]...)
	runCtx := context.WithValue(ctx, commandArgsContextKey{}, rawArgs)
	runCtx = context.WithValue(runCtx, commandSlashContextKey{}, false)
	return cmd.Run(runCtx, formatCLIArgs(rawArgs))
}

// RegisterCommand registriert einen Befehl in der globalen Command-Registry.
func RegisterCommand(cmd Command) {
	Commands.Register(cmd)
}

// ListCommands listet alle Befehle der globalen Command-Registry.
func ListCommands() []*Command {
	return Commands.ListCommands()
}

// Find sucht einen Befehl in der globalen Command-Registry.
func Find(input string) (*Command, bool) {
	return Commands.Find(input)
}

// Run führt einen Befehl in der globalen Command-Registry aus.
func Run(ctx context.Context, input string) (int, error) {
	return Commands.Run(ctx, input)
}

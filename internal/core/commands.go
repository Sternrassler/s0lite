package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	activePlugin    string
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

func (r *CommandRegistry) setActivePlugin(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activePlugin = name
}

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
	r.mu.RLock()
	name := r.activePlugin
	r.mu.RUnlock()
	if name != "" {
		return name
	}
	if reg, pName := currentActivePluginScope(); pName != "" {
		if reg != nil {
			reg.bindCommandRegistry(r)
		}
		return pName
	}
	return ""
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

// Register fügt einen Befehl inklusive seiner Aliase in die Registry ein.
func (r *CommandRegistry) Register(cmd Command) {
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

	pluginName := r.resolveActivePlugin()

	r.mu.Lock()
	defer r.mu.Unlock()

	if old, exists := r.commands[key]; exists {
		for _, alias := range old.cmd.Aliases {
			delete(r.aliases, strings.ToLower(strings.TrimSpace(alias)))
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
	if strings.HasPrefix(head, "/") {
		head = strings.TrimPrefix(head, "/")
	} else if strings.HasPrefix(head, "--") {
		head = strings.TrimPrefix(head, "--")
	}
	return strings.ToLower(strings.TrimSpace(head)), rest
}

// Find sucht einen Befehl anhand von Name, Alias, "/name" oder "--name".
func (r *CommandRegistry) Find(input string) (*Command, bool) {
	name, _ := parseCommandInput(input)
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

// Run parst "name args", "/name args" oder "--name" und führt den zugehörigen Befehl aus.
func (r *CommandRegistry) Run(ctx context.Context, input string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name, args := parseCommandInput(input)
	if name == "" {
		return 1, fmt.Errorf("%w: (leer)", ErrCommandNotFound)
	}

	cmd, ok := r.Find(name)
	if !ok {
		return 1, fmt.Errorf("%w: %s", ErrCommandNotFound, name)
	}
	if cmd.Run == nil {
		return 1, fmt.Errorf("Befehl %q hat keinen Handler", cmd.Name)
	}
	return cmd.Run(ctx, args)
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

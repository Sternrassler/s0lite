package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCommandsRegistryFindListAndRun(t *testing.T) {
	reg := NewCommandRegistry()

	var capturedArgs string
	reg.Register(Command{
		Name:        "zebra",
		Description: "Zweiter Befehl",
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})
	reg.Register(Command{
		Name:        "status",
		Description: "Zeigt Status",
		Aliases:     []string{"st", "s"},
		Options:     map[string]string{"--short": "Kompakte Ausgabe"},
		Extras:      map[string]any{"scope": "core"},
		Run: func(_ context.Context, args string) (int, error) {
			capturedArgs = args
			return 7, nil
		},
	})

	list := reg.ListCommands()
	if len(list) != 2 {
		t.Fatalf("ListCommands Länge = %d, erwartet 2", len(list))
	}
	if !slices.Equal([]string{list[0].Name, list[1].Name}, []string{"status", "zebra"}) {
		t.Fatalf("ListCommands nicht alphabetisch sortiert: %v, %v", list[0].Name, list[1].Name)
	}

	for _, query := range []string{"status", "/status", "--status", "st", "/s", "--st"} {
		cmd, ok := reg.Find(query)
		if !ok || cmd.Name != "status" {
			t.Fatalf("Find(%q) = (%v, %v), erwartet status", query, cmd, ok)
		}
	}

	cases := []struct {
		input    string
		wantArgs string
	}{
		{input: "status foo bar", wantArgs: "foo bar"},
		{input: "/status eins zwei", wantArgs: "eins zwei"},
		{input: "--status", wantArgs: ""},
		{input: "/st kurz", wantArgs: "kurz"},
	}

	for _, tc := range cases {
		capturedArgs = ""
		code, err := reg.Run(context.Background(), tc.input)
		if err != nil {
			t.Fatalf("Run(%q) unerwarteter Fehler: %v", tc.input, err)
		}
		if code != 7 {
			t.Fatalf("Run(%q) Exit-Code = %d, erwartet 7", tc.input, code)
		}
		if capturedArgs != tc.wantArgs {
			t.Fatalf("Run(%q) Args = %q, erwartet %q", tc.input, capturedArgs, tc.wantArgs)
		}
	}

	code, err := reg.Run(context.Background(), "/unbekannt")
	if !errors.Is(err, ErrCommandNotFound) || code == 0 {
		t.Fatalf("Run unbekannter Befehl = (%d, %v), erwartet ErrCommandNotFound", code, err)
	}
}

func TestCommandsShortFlagsRunArgvAndNotFoundSuggestions(t *testing.T) {
	reg := NewCommandRegistry()

	var capturedStr string
	var capturedSlice []string
	reg.Register(Command{
		Name:        "version",
		Description: "Zeigt die Version",
		Aliases:     []string{"v"},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})
	reg.Register(Command{
		Name:        "echo",
		Description: "Gibt Argumente aus",
		Aliases:     []string{"e"},
		Run: func(ctx context.Context, args string) (int, error) {
			capturedStr = args
			if raw, ok := CommandArgsFromContext(ctx); ok {
				capturedSlice = raw
			}
			return 0, nil
		},
	})

	// Kurzformen -v und -e
	if cmd, ok := reg.Find("-v"); !ok || cmd.Name != "version" {
		t.Fatalf("Find(-v) = (%v, %v), erwartet version", cmd, ok)
	}
	if code, err := reg.RunArgv(context.Background(), []string{"-v"}); err != nil || code != 0 {
		t.Fatalf("RunArgv(-v) = (%d, %v), erwartet (0, nil)", code, err)
	}

	// RunArgv bewahrt Leerzeichen und Anführungszeichen
	code, err := reg.RunArgv(context.Background(), []string{"--echo", "a b", `say "hi"`, "plain"})
	if err != nil || code != 0 {
		t.Fatalf("RunArgv(--echo ...) = (%d, %v), erwartet (0, nil)", code, err)
	}
	wantSlice := []string{"a b", `say "hi"`, "plain"}
	if !slices.Equal(capturedSlice, wantSlice) {
		t.Fatalf("CommandArgsFromContext = %#v, erwartet %#v", capturedSlice, wantSlice)
	}
	wantStr := `"a b" "say \"hi\"" plain`
	if capturedStr != wantStr {
		t.Fatalf("formatierte Args = %q, erwartet %q", capturedStr, wantStr)
	}

	// Unbekannter Befehl mit Tippfehler liefert Vorschlag und Hilfe-Hinweis
	code, err = reg.RunArgv(context.Background(), []string{"--versoin"})
	if code == 0 || !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("RunArgv(--versoin) = (%d, %v), erwartet (!=0, ErrCommandNotFound)", code, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, `"version"`) {
		t.Fatalf("Fehlermeldung %q sollte Vorschlag \"version\" enthalten", msg)
	}
	if !strings.Contains(msg, "--help") || !strings.Contains(msg, "help") {
		t.Fatalf("Fehlermeldung %q sollte Hinweis auf help/--help enthalten", msg)
	}

	// Slash-Eingabe verweist kontextabhängig auf "/help" statt "--help"
	code, err = reg.Run(context.Background(), "/versoin")
	if code == 0 || !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Run(/versoin) = (%d, %v), erwartet (!=0, ErrCommandNotFound)", code, err)
	}
	slashMsg := err.Error()
	if !strings.Contains(slashMsg, `"/help"`) || strings.Contains(slashMsg, "--help") {
		t.Fatalf("Slash-Fehlermeldung %q sollte \"/help\" ohne \"--help\" nennen", slashMsg)
	}
}

func TestCommandsReregisterPreservesReassignedAlias(t *testing.T) {
	reg := NewCommandRegistry()

	reg.Register(Command{
		Name:    "alpha",
		Aliases: []string{"x", "y"},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})
	reg.Register(Command{
		Name:    "beta",
		Aliases: []string{"x"},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})

	// Erneutes Registrieren von alpha darf den inzwischen an beta vergebenen Alias "x" nicht löschen.
	reg.Register(Command{
		Name:    "alpha",
		Aliases: []string{"z"},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})

	if cmd, ok := reg.Find("x"); !ok || cmd.Name != "beta" {
		t.Fatalf("Find(\"x\") = (%v, %v), erwartet beta", cmd, ok)
	}
	if _, ok := reg.Find("y"); ok {
		t.Fatal("veralteter eigener Alias \"y\" hätte entfernt werden müssen")
	}
	if cmd, ok := reg.Find("z"); !ok || cmd.Name != "alpha" {
		t.Fatalf("Find(\"z\") = (%v, %v), erwartet alpha", cmd, ok)
	}
}

func TestCommandsEmptyInputErrorMessage(t *testing.T) {
	reg := NewCommandRegistry()

	for _, tc := range []struct {
		name     string
		run      func() (int, error)
		wantHint string
	}{
		{
			name:     "leerer String",
			run:      func() (int, error) { return reg.Run(context.Background(), "   ") },
			wantHint: `"--help"`,
		},
		{
			name:     "leerer Slash",
			run:      func() (int, error) { return reg.Run(context.Background(), "/") },
			wantHint: `"/help"`,
		},
		{
			name:     "leeres argv",
			run:      func() (int, error) { return reg.RunArgv(context.Background(), nil) },
			wantHint: `"--help"`,
		},
	} {
		code, err := tc.run()
		if code == 0 || !errors.Is(err, ErrCommandNotFound) {
			t.Fatalf("%s: = (%d, %v), erwartet (!=0, ErrCommandNotFound)", tc.name, code, err)
		}
		msg := err.Error()
		if strings.Contains(msg, "(empty)") {
			t.Fatalf("%s: Fehlermeldung %q darf kein \"(empty)\" enthalten", tc.name, msg)
		}
		if !strings.Contains(msg, "kein Befehl angegeben") || !strings.Contains(msg, tc.wantHint) {
			t.Fatalf("%s: Fehlermeldung %q entspricht nicht den Erwartungen", tc.name, msg)
		}
	}
}

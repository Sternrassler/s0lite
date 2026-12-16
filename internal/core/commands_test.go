package core

import (
	"context"
	"errors"
	"slices"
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

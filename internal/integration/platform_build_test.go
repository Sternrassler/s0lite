package integration

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func envWithOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, hasEq := strings.Cut(entry, "=")
		if hasEq {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func TestPlatformCrossCompile(t *testing.T) {
	root := findRepoRoot(t)

	targets := []struct {
		goos   string
		goarch string
	}{
		{goos: "darwin", goarch: "arm64"},
		{goos: "darwin", goarch: "amd64"},
		{goos: "linux", goarch: "amd64"},
		{goos: "linux", goarch: "arm64"},
	}

	baseEnv := os.Environ()
	for _, target := range targets {
		name := target.goos + "/" + target.goarch
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			cmd := exec.CommandContext(ctx, "go", "build", "./...")
			cmd.Dir = root
			cmd.Env = envWithOverrides(baseEnv, map[string]string{
				"CGO_ENABLED": "0",
				"GOOS":        target.goos,
				"GOARCH":      target.goarch,
			})

			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("CGO_ENABLED=0 GOOS=%s GOARCH=%s go build ./... fehlgeschlagen: %v\n%s",
					target.goos, target.goarch, err, strings.TrimSpace(string(out)))
			}
		})
	}
}

package shellguard

import (
	"reflect"
	"strings"
	"testing"
)

func FuzzAnalyzeTerminalCommand(f *testing.F) {
	seeds := []string{
		"",
		"   ",
		"git status",
		"git push origin main",
		"git -C ./sub push --force-with-lease origin HEAD:refs/heads/main",
		`gh pr create --title 'fix' --body "ok"`,
		"gh pr merge 42 --squash --delete-branch",
		"gh release create v1.0.0 ./dist/app",
		"gh api -X POST repos/owner/repo/pulls",
		`echo "git push origin main"`,
		`bash -c 'cd /tmp && git push origin main'`,
		`sh -lc "env FOO=bar command git push"`,
		"env -i PATH=/usr/bin git push",
		"nohup git push origin main &",
		"timeout 30 git push origin main",
		"git $(echo push) origin main",
		"git `echo push` origin main",
		"cat <<EOF\ngit push origin main\nEOF",
		"cat <<'EOF'\n$(git push)\nEOF",
		"$'\\x67\\x69\\x74' push origin main",
		"FOO=$((1+2)) git status",
		"(cd sub && git push origin main)",
		"{ git status; git diff; }",
		"if git diff --quiet; then git push origin main; fi",
		"git push origin main && gh pr create --fill",
		"alias g=git; g push",
		"export GIT_SSH_COMMAND='ssh -i key'; git push",
		"unterminated 'single quote",
		`unterminated "double quote`,
		"nested $(echo $(echo $(git push)))",
		"deep ((((((git status))))))",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		intent1, block1 := AnalyzeTerminalCommand(cmd)
		intent2, block2 := AnalyzeTerminalCommand(cmd)
		if block1 != block2 {
			t.Fatalf("non-deterministic blockReason for %q: %q vs %q", cmd, block1, block2)
		}
		if !reflect.DeepEqual(intent1, intent2) {
			t.Fatalf("non-deterministic DeliveryIntent for %q: %+v vs %+v", cmd, intent1, intent2)
		}
		if block1 != "" && intent1 != nil {
			t.Fatalf("blockReason=%q returned non-nil intent=%+v for %q", block1, intent1, cmd)
		}
		if !strings.ContainsAny(cmd, "'\x00") && len(cmd) < 512 {
			quotedIntent, quotedBlock := AnalyzeTerminalCommand("echo '" + cmd + "'")
			if quotedBlock != "" || quotedIntent != nil {
				t.Fatalf("single-quoted echo literal triggered delivery/block for %q: intent=%+v block=%q", cmd, quotedIntent, quotedBlock)
			}
		}
	})
}

package review

import (
	"os"
	"testing"

	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return testutil.RunGit(t, dir, gitscope.GitEnv(), args...)
}

func writeTestFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	testutil.WriteFile(t, path, data, perm)
}

func setupTempGitRepo(t *testing.T) string {
	t.Helper()
	return testutil.SetupTempGitRepo(t, gitscope.GitEnv())
}

func manipulateRepoGitConfig(t *testing.T, repoDir string) {
	t.Helper()
	testutil.ManipulateRepoGitConfig(t, repoDir)
}

func setPoisonedGitEnv(t *testing.T) {
	t.Helper()
	testutil.SetPoisonedGitEnv(t)
}

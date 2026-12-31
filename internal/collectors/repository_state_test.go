package collectors

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/d0ugal/git-exporter/internal/config"
	"github.com/d0ugal/git-exporter/internal/metrics"
	"github.com/d0ugal/promexporter/app"
	promexporter_config "github.com/d0ugal/promexporter/config"
	promexporter_metrics "github.com/d0ugal/promexporter/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func stateCollector() *GitCollector {
	base := promexporter_metrics.NewRegistry("git-state-test")
	testApp := app.New("git-state-test").
		WithConfig(&promexporter_config.BaseConfig{}).
		WithMetrics(base).
		Build()

	return NewGitCollector(&config.Config{}, metrics.NewGitRegistry(base), testApp)
}

// A freshly initialised repository has a branch but no commit yet.
func TestEmptyRepository(t *testing.T) {
	gc := stateCollector() // building the app replaces the default logger

	var logs bytes.Buffer

	previous := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dir := t.TempDir()
	runGit(t, dir, "init", "--initial-branch=main")

	gc.collectRepositoryMetrics(context.Background(), config.RepositoryConfig{Name: "empty", Path: dir})

	if logs.Len() > 0 {
		t.Errorf("logged: %s", logs.String())
	}

	if got := testutil.ToFloat64(gc.metrics.GitCurrentBranch.WithLabelValues("empty", "main")); got != 1 {
		t.Errorf("branch main = %v, want 1", got)
	}
}

// In a linked worktree .git is a file pointing at the real git directory.
func TestLinkedWorktree(t *testing.T) {
	main := newRepo(t)
	dir := filepath.Join(t.TempDir(), "wt")
	commit := []string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}

	runGit(t, main, "worktree", "add", "-b", "feature", dir)
	writeFile(t, filepath.Join(dir, "tracked.txt"), "feature\n")
	runGit(t, dir, append(commit, "commit", "-am", "feature")...)
	writeFile(t, filepath.Join(main, "tracked.txt"), "main\n")
	runGit(t, main, append(commit, "commit", "-am", "main")...)

	// Leave a conflicted merge in the worktree.
	cmd := exec.Command("git", "-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"merge", runGitOutput(t, main, "rev-parse", "HEAD"))

	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

	if err := cmd.Run(); err == nil {
		t.Fatal("merge should have conflicted")
	}

	gc := stateCollector()
	gc.collectRepositoryMetrics(context.Background(), config.RepositoryConfig{Name: "wt", Path: dir})

	if got := testutil.ToFloat64(gc.metrics.GitMergeInProgress.WithLabelValues("wt")); got != 1 {
		t.Errorf("merge in progress = %v, want 1", got)
	}

	if got := testutil.ToFloat64(gc.metrics.GitCurrentBranch.WithLabelValues("wt", "feature")); got != 1 {
		t.Errorf("branch feature = %v, want 1", got)
	}

	if got := testutil.CollectAndCount(gc.metrics.GitLastCommitTimestamp); got != 1 {
		t.Errorf("last commit series = %d, want 1", got)
	}
}

func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()

	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatal(err)
	}

	return string(bytes.TrimSpace(out))
}

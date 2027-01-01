package collectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/d0ugal/git-exporter/internal/config"
	"github.com/d0ugal/git-exporter/internal/metrics"
	"github.com/d0ugal/promexporter/app"
	"github.com/d0ugal/promexporter/tracing"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
)

type GitCollector struct {
	config       *config.Config
	metrics      *metrics.GitRegistry
	app          *app.App
	done         chan struct{}
	repositories []config.RepositoryConfig // Cached list of expanded repositories
	discoveredAt time.Time                 // When the list was last expanded
	lastBranch   map[string]string         // Last known branch per repository name
}

func NewGitCollector(cfg *config.Config, metricsRegistry *metrics.GitRegistry, app *app.App) *GitCollector {
	return &GitCollector{
		config:     cfg,
		metrics:    metricsRegistry,
		app:        app,
		done:       make(chan struct{}),
		lastBranch: make(map[string]string),
	}
}

func (gc *GitCollector) Start(ctx context.Context) {
	go gc.run(ctx)
}

func (gc *GitCollector) run(ctx context.Context) {
	interval := time.Duration(gc.config.GetDefaultInterval()) * time.Second

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Collect immediately on start
	gc.collectMetrics(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("Shutting down Git collector")
			return
		case <-gc.done:
			slog.Info("Stopping Git collector")
			return
		case <-ticker.C:
			gc.collectMetrics(ctx)
		}
	}
}

func (gc *GitCollector) collectMetrics(ctx context.Context) {
	tracer := gc.app.GetTracer()

	var span *tracing.CollectorSpan

	spanCtx := ctx //nolint:contextcheck // spanCtx is reassigned to span.Context() below, which derives from the parent ctx

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "git-collector", "collect-metrics")

		spanCtx = span.Context()
		defer span.End()
	}

	if err := gc.discoverRepositories(); err != nil {
		slog.Error("Failed to expand repositories", "error", err)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "expand_repositories"))
		}
	}

	for _, repo := range gc.repositories {
		gc.collectRepositoryMetrics(spanCtx, repo)
	}

	if span != nil {
		span.AddEvent("all_repositories_collected",
			attribute.Int("repository_count", len(gc.repositories)),
		)
	}
}

// discoverInterval is how often to look for new and removed repositories.
// Finding them walks every directory below the discovery paths, so it is not
// done for each collection.
const discoverInterval = 10 * time.Minute

// discoverRepositories refreshes the list of repositories when it is due, and
// removes the series of any that are gone. On an error the old list is kept.
func (gc *GitCollector) discoverRepositories() error {
	if len(gc.repositories) > 0 && time.Since(gc.discoveredAt) < discoverInterval {
		return nil
	}

	repositories, err := gc.config.ExpandRepositories()
	if err != nil {
		return err
	}

	names := make(map[string]bool, len(repositories))
	for _, repo := range repositories {
		names[repo.Name] = true
	}

	for _, repo := range gc.repositories {
		if !names[repo.Name] {
			slog.Info("Repository is gone", "repository", repo.Name, "path", repo.Path)
			gc.deleteRepositorySeries(repo.Name)
		}
	}

	if len(repositories) != len(gc.repositories) {
		slog.Info("Discovered repositories", "count", len(repositories))
	}

	gc.repositories = repositories
	gc.discoveredAt = time.Now()

	return nil
}

// deleteRepositorySeries removes every series of a repository.
func (gc *GitCollector) deleteRepositorySeries(name string) {
	for _, vec := range []*prometheus.GaugeVec{
		gc.metrics.GitLastCommitTimestamp, gc.metrics.GitCurrentBranch, gc.metrics.GitAheadCount,
		gc.metrics.GitBehindCount, gc.metrics.GitIsDirty, gc.metrics.GitRebaseInProgress,
		gc.metrics.GitMergeInProgress, gc.metrics.GitCherryPickInProgress,
	} {
		vec.DeletePartialMatch(prometheus.Labels{"repository": name})
	}

	delete(gc.lastBranch, name)
}

func (gc *GitCollector) collectRepositoryMetrics(ctx context.Context, repo config.RepositoryConfig) {
	tracer := gc.app.GetTracer()

	var span *tracing.CollectorSpan

	if tracer != nil && tracer.IsEnabled() {
		span = tracer.NewCollectorSpan(ctx, "git-collector", "collect-repository")

		span.SetAttributes(
			attribute.String("repository.name", repo.Name),
			attribute.String("repository.path", repo.Path),
		)
		defer span.End()
	}

	// Check if repository path exists
	if _, err := os.Stat(repo.Path); os.IsNotExist(err) {
		slog.Warn("Repository path does not exist",
			"repository", repo.Name,
			"path", repo.Path,
			"error", err,
		)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "stat_path"))
		}

		gc.deleteRepositorySeries(repo.Name)

		return
	}

	// Open the repository
	// EnableDotGitCommonDir lets a linked worktree find the refs and objects
	// held by its main repository.
	r, err := git.PlainOpenWithOptions(repo.Path, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		slog.Error("Failed to open git repository",
			"repository", repo.Name,
			"path", repo.Path,
			"error", err,
		)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "open_repository"))
		}

		return
	}

	// Get last commit timestamp
	lastCommitTime, err := gc.getLastCommitTimestamp(r)

	switch {
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		slog.Debug("Repository has no commits yet", "repository", repo.Name)
	case err != nil:
		slog.Error("Failed to get last commit timestamp",
			"repository", repo.Name,
			"error", err,
		)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "get_last_commit"))
		}
	default:
		gc.metrics.GitLastCommitTimestamp.With(prometheus.Labels{
			"repository": repo.Name,
		}).Set(float64(lastCommitTime.Unix()))
	}

	// Get current branch
	branch, err := gc.getCurrentBranch(r)
	if err != nil {
		slog.Error("Failed to get current branch",
			"repository", repo.Name,
			"error", err,
		)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "get_current_branch"))
		}
	} else {
		// Delete previous branch metric if branch has changed
		gc.resetBranchMetrics(repo.Name)
		// Set current branch metric
		gc.metrics.GitCurrentBranch.With(prometheus.Labels{
			"repository": repo.Name,
			"branch":     branch,
		}).Set(1)

		gc.lastBranch[repo.Name] = branch
		if span != nil {
			span.SetAttributes(attribute.String("repository.branch", branch))
		}
	}

	// Get ahead/behind counts relative to upstream
	ahead, behind, err := gc.getAheadBehind(ctx, repo.Path)
	if err != nil {
		slog.Debug("Failed to get ahead/behind counts (no upstream?)",
			"repository", repo.Name,
			"error", err,
		)

		ahead, behind = 0, 0
	}

	gc.metrics.GitAheadCount.With(prometheus.Labels{
		"repository": repo.Name,
	}).Set(float64(ahead))
	gc.metrics.GitBehindCount.With(prometheus.Labels{
		"repository": repo.Name,
	}).Set(float64(behind))

	// Check if repository is dirty
	isDirty, err := gc.isDirty(ctx, repo.Path)
	if err != nil {
		slog.Error("Failed to check if repository is dirty",
			"repository", repo.Name,
			"error", err,
		)

		if span != nil {
			span.RecordError(err, attribute.String("operation", "check_dirty"))
		}
	} else {
		var dirtyValue float64
		if isDirty {
			dirtyValue = 1
		}

		gc.metrics.GitIsDirty.With(prometheus.Labels{
			"repository": repo.Name,
		}).Set(dirtyValue)

		if span != nil {
			span.SetAttributes(attribute.Bool("repository.dirty", isDirty))
		}
	}

	// Check for rebase in progress
	rebaseInProgress := gc.isRebaseInProgress(repo.Path)

	var rebaseValue float64
	if rebaseInProgress {
		rebaseValue = 1
	}

	gc.metrics.GitRebaseInProgress.With(prometheus.Labels{
		"repository": repo.Name,
	}).Set(rebaseValue)

	// Check for merge in progress
	mergeInProgress := gc.isMergeInProgress(repo.Path)

	var mergeValue float64
	if mergeInProgress {
		mergeValue = 1
	}

	gc.metrics.GitMergeInProgress.With(prometheus.Labels{
		"repository": repo.Name,
	}).Set(mergeValue)

	// Check for cherry-pick in progress
	cherryPickInProgress := gc.isCherryPickInProgress(repo.Path)

	var cherryPickValue float64
	if cherryPickInProgress {
		cherryPickValue = 1
	}

	gc.metrics.GitCherryPickInProgress.With(prometheus.Labels{
		"repository": repo.Name,
	}).Set(cherryPickValue)

	if span != nil {
		span.SetAttributes(
			attribute.Bool("repository.rebase_in_progress", rebaseInProgress),
			attribute.Bool("repository.merge_in_progress", mergeInProgress),
			attribute.Bool("repository.cherry_pick_in_progress", cherryPickInProgress),
		)
		span.AddEvent("repository_metrics_collected",
			attribute.String("repository", repo.Name),
		)
	}
}

func (gc *GitCollector) getLastCommitTimestamp(r *git.Repository) (*time.Time, error) {
	ref, err := r.Head()
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD: %w", err)
	}

	commit, err := r.CommitObject(ref.Hash())
	if err != nil {
		return nil, fmt.Errorf("failed to get commit: %w", err)
	}

	return &commit.Author.When, nil
}

func (gc *GitCollector) getCurrentBranch(r *git.Repository) (string, error) {
	ref, err := r.Head()
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		// No commits yet: HEAD still names the branch.
		head, headErr := r.Reference(plumbing.HEAD, false)
		if headErr != nil {
			return "", fmt.Errorf("failed to read HEAD: %w", headErr)
		}

		return head.Target().Short(), nil
	}

	if err != nil {
		return "", fmt.Errorf("failed to get HEAD: %w", err)
	}

	// Get branch name from reference
	branchName := ref.Name().Short()
	if branchName == "" {
		// If Short() doesn't work, try to extract from the full name
		fullName := ref.Name().String()
		if strings.HasPrefix(fullName, "refs/heads/") {
			branchName = strings.TrimPrefix(fullName, "refs/heads/")
		} else {
			branchName = fullName
		}
	}

	return branchName, nil
}

// gitCommand builds a git command for looking at a repository. The repository's
// own configuration may name programs for git to run, so the ones that a status
// would start are switched off.
func gitCommand(ctx context.Context, repoPath string, args ...string) *exec.Cmd {
	options := []string{
		// Keeps status from writing to the index, so that it does not contend
		// with other git processes using the repository.
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-C", repoPath,
	}

	return exec.CommandContext(ctx, "git", append(options, args...)...) //#nosec G204
}

// isDirty reports whether the repository has uncommitted or untracked changes.
// It shells out to git rather than using go-git's Worktree.Status, which also
// walks ignored directories and can use hundreds of MiB on large worktrees.
func (gc *GitCollector) isDirty(ctx context.Context, repoPath string) (bool, error) {
	cmd := gitCommand(ctx, repoPath, "status", "--porcelain", "--untracked-files=normal")

	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return false, fmt.Errorf("git status: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}

		return false, fmt.Errorf("git status: %w", err)
	}

	// Any output means there is at least one change
	return len(out) > 0, nil
}

// resolveGitDir returns the repository's git directory. In linked worktrees and
// submodules .git is a file naming it.
func resolveGitDir(repoPath string) string {
	gitDir := filepath.Join(repoPath, ".git")

	content, err := os.ReadFile(gitDir) //#nosec G304
	if err != nil {
		return gitDir
	}

	target, found := strings.CutPrefix(strings.TrimSpace(string(content)), "gitdir: ")
	if !found {
		return gitDir
	}

	if filepath.IsAbs(target) {
		return target
	}

	return filepath.Join(repoPath, target)
}

func (gc *GitCollector) isRebaseInProgress(repoPath string) bool {
	gitDir := resolveGitDir(repoPath)
	rebaseDir := filepath.Join(gitDir, "rebase-apply")
	rebaseMergeDir := filepath.Join(gitDir, "rebase-merge")

	// Check for rebase-apply or rebase-merge directories
	if _, err := os.Stat(rebaseDir); err == nil {
		return true
	}

	if _, err := os.Stat(rebaseMergeDir); err == nil {
		return true
	}

	return false
}

func (gc *GitCollector) isMergeInProgress(repoPath string) bool {
	gitDir := resolveGitDir(repoPath)
	mergeHead := filepath.Join(gitDir, "MERGE_HEAD")

	// Check for MERGE_HEAD file
	if _, err := os.Stat(mergeHead); err == nil {
		return true
	}

	return false
}

func (gc *GitCollector) isCherryPickInProgress(repoPath string) bool {
	gitDir := resolveGitDir(repoPath)
	cherryPickHead := filepath.Join(gitDir, "CHERRY_PICK_HEAD")

	// Check for CHERRY_PICK_HEAD file
	if _, err := os.Stat(cherryPickHead); err == nil {
		return true
	}

	return false
}

// resetBranchMetrics deletes the previous branch metric for a repository
// so that when the branch changes, stale label combinations don't persist.
func (gc *GitCollector) resetBranchMetrics(repoName string) {
	if prev, ok := gc.lastBranch[repoName]; ok {
		gc.metrics.GitCurrentBranch.Delete(prometheus.Labels{
			"repository": repoName,
			"branch":     prev,
		})
	}
}

// getAheadBehind returns how many commits the current branch is ahead and behind its upstream.
// Returns (0, 0, nil) when no upstream is configured.
func (gc *GitCollector) getAheadBehind(ctx context.Context, repoPath string) (int, int, error) {
	cmd := gitCommand(ctx, repoPath, "rev-list", "--left-right", "--count", "HEAD...@{u}")

	out, err := cmd.Output()
	if err != nil {
		return 0, 0, fmt.Errorf("git rev-list: %w", err)
	}

	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) != 2 { //nolint:mnd
		return 0, 0, fmt.Errorf("unexpected rev-list output: %q", string(out))
	}

	ahead, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("parse ahead count: %w", err)
	}

	behind, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse behind count: %w", err)
	}

	return ahead, behind, nil
}

func (gc *GitCollector) Stop() {
	close(gc.done)
}

package collectors

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Repositories are added and removed while the exporter runs.
func TestDiscoveryFollowsChanges(t *testing.T) {
	root := t.TempDir()
	addRepo := func(name string) {
		if err := os.Rename(newRepo(t), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}

	addRepo("kept")
	addRepo("removed")

	gc := stateCollector()
	gc.config.Git.Discover = []string{root}

	gc.collectMetrics(context.Background())

	if got := testutil.CollectAndCount(gc.metrics.GitIsDirty); got != 2 {
		t.Fatalf("repositories at start = %d, want 2", got)
	}

	if err := os.RemoveAll(filepath.Join(root, "removed")); err != nil {
		t.Fatal(err)
	}

	addRepo("added")
	gc.collectMetrics(context.Background())

	// The list is not due a refresh yet, but a missing repository is noticed.
	for name, vec := range map[string]int{
		"dirty":       testutil.CollectAndCount(gc.metrics.GitIsDirty),
		"branch":      testutil.CollectAndCount(gc.metrics.GitCurrentBranch),
		"last commit": testutil.CollectAndCount(gc.metrics.GitLastCommitTimestamp),
	} {
		if vec != 1 {
			t.Errorf("%s series after removal = %d, want 1", name, vec)
		}
	}

	gc.discoveredAt = time.Now().Add(-time.Hour)
	gc.collectMetrics(context.Background())

	if got := testutil.CollectAndCount(gc.metrics.GitIsDirty); got != 2 {
		t.Errorf("repositories after refresh = %d, want kept and added", got)
	}
}

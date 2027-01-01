package collectors

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A repository's own configuration can name commands for git to run. Looking at
// a repository must not run them.
func TestRepositoryConfigCommandsAreNotRun(t *testing.T) {
	dir := newRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "monitor.sh")

	writeFile(t, script, "#!/bin/sh\ntouch '"+marker+"'\n")

	if err := os.Chmod(script, 0o700); err != nil { //nolint:gosec // the test needs it executable
		t.Fatal(err)
	}

	runGit(t, dir, "config", "core.fsmonitor", script)

	gc := &GitCollector{}
	if _, err := gc.isDirty(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := gc.getAheadBehind(context.Background(), dir); err != nil {
		t.Log("no upstream:", err)
	}

	if _, err := os.Stat(marker); err == nil {
		t.Error("the command in core.fsmonitor was run")
	}
}

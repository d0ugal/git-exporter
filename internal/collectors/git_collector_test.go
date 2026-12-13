package collectors

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newRepo returns a repository with one commit that ignores the data directory.
func newRepo(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	runGit(t, dir, "init")
	writeFile(t, filepath.Join(dir, ".gitignore"), "data/\n")
	writeFile(t, filepath.Join(dir, "tracked.txt"), "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-m", "initial")

	return dir
}

func TestIsDirty(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, dir string)
		want   bool
	}{
		{
			name:   "clean",
			change: func(*testing.T, string) {},
			want:   false,
		},
		{
			name: "modified file",
			change: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "tracked.txt"), "two\n")
			},
			want: true,
		},
		{
			name: "untracked file",
			change: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "new.txt"), "new\n")
			},
			want: true,
		},
		{
			name: "ignored file",
			change: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "data", "blob"), "ignored\n")
			},
			want: false,
		},
		{
			// Ignored directories must not be read at all. go-git walked them,
			// which failed here and used a lot of memory on large ones.
			name: "unreadable directory inside ignored directory",
			change: func(t *testing.T, dir string) {
				locked := filepath.Join(dir, "data", "locked")
				if err := os.MkdirAll(locked, 0o750); err != nil {
					t.Fatal(err)
				}

				if err := os.Chmod(locked, 0); err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //#nosec G302
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newRepo(t)
			tt.change(t, dir)

			got, err := (&GitCollector{}).isDirty(context.Background(), dir)
			if err != nil {
				t.Fatalf("isDirty: %v", err)
			}

			if got != tt.want {
				t.Errorf("isDirty = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsDirtyNotARepository(t *testing.T) {
	if _, err := (&GitCollector{}).isDirty(context.Background(), t.TempDir()); err == nil {
		t.Fatal("expected an error for a directory that is not a repository")
	}
}

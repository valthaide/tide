package compose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshCheckoutFetchesAppDirAddedAfterClone(t *testing.T) {
	origin := newOriginRepo(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = origin
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	e := newTestExecutor()
	e.WorkDir = t.TempDir()
	appDir := filepath.Join(e.WorkDir, "app1")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.prepareRepo(context.Background(), appDir, filepath.Join(appDir, "repo"), origin, "main", "", "public", nil); err != nil {
		t.Fatalf("initial prepareRepo: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(origin, "db-metrics"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "db-metrics", ".env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "add db-metrics")

	if _, err := appFolderDir(filepath.Join(appDir, "repo"), "db-metrics"); err == nil {
		t.Fatal("stale checkout must not contain db-metrics yet")
	}
	if logOut, err := e.RefreshCheckout(context.Background(), "app1", origin, "main", "", "public", nil); err != nil {
		t.Fatalf("RefreshCheckout: %v\n%s", err, logOut)
	}
	if _, err := appFolderDir(filepath.Join(appDir, "repo"), "db-metrics"); err != nil {
		t.Fatalf("app_dir must exist after refresh: %v", err)
	}
}

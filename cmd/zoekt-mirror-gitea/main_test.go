package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"code.gitea.io/sdk/gitea"
)

// runGit runs git in dir and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=zoekt", "GIT_AUTHOR_EMAIL=zoekt@example.com",
		"GIT_COMMITTER_NAME=zoekt", "GIT_COMMITTER_EMAIL=zoekt@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestCloneReposSkipsRepositoriesThatFailToClone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	src := t.TempDir()
	runGit(t, src, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", "README.md")
	runGit(t, src, "commit", "-q", "-m", "init")

	destDir := t.TempDir()
	repos := []*gitea.Repository{
		{
			FullName: "org/missing",
			HTMLURL:  "https://gitea.example.com/org/missing",
			CloneURL: filepath.Join(t.TempDir(), "does-not-exist.git"),
		},
		{
			FullName: "org/present",
			HTMLURL:  "https://gitea.example.com/org/present",
			CloneURL: src,
		},
	}

	if err := cloneRepos(destDir, repos); err != nil {
		t.Fatalf("cloneRepos: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "org", "present.git")); err != nil {
		t.Errorf("repository after the failed clone was not cloned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "org", "missing.git")); !os.IsNotExist(err) {
		t.Errorf("failed clone left %s behind: %v", filepath.Join("org", "missing.git"), err)
	}
}

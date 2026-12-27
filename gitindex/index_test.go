// Copyright 2021 Google Inc. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gitindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/ignore"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/internal/testutil"
	"github.com/sourcegraph/zoekt/query"
	"github.com/sourcegraph/zoekt/search"
)

func TestGetCommitBranchPrefix(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "work")
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "local")
	local := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD"))
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "remote")
	remote := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD"))
	testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/main", remote)
	testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/topic/nested", remote)
	testutil.RunGit(t, dir, "update-ref", "refs/heads/main", local)
	testutil.RunGit(t, dir, "update-ref", "refs/heads/refs/remotes/missing/main", local)
	testutil.RunGit(t, dir, "update-ref", "refs/heads/remotes/missing/main", local)
	testutil.RunGit(t, dir, "tag", "main", local)
	testutil.RunGit(t, dir, "update-ref", "refs/heads/tagged", local)
	testutil.RunGit(t, dir, "tag", "tagged", remote)
	testutil.RunGit(t, dir, "tag", "-a", "annotated", "-m", "annotated", remote)
	testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/only", remote)
	testutil.RunGit(t, dir, "update-ref", "ORIG_HEAD", local)
	testutil.RunGit(t, dir, "update-ref", "refs/meta/config", remote)
	tagHash := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "refs/tags/annotated"))
	treeHash := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD^{tree}"))
	testutil.RunGit(t, dir, "tag", "-a", "refs/remotes/missing/main", "-m", "tree alias", treeHash)
	for _, name := range []string{remote[:12], tagHash[:12]} {
		testutil.RunGit(t, dir, "update-ref", "refs/heads/"+name, local)
		testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/"+name, local)
	}
	for _, name := range []string{treeHash[:12], treeHash} {
		testutil.RunGit(t, dir, "update-ref", "refs/heads/"+name, local)
		testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/"+name, remote)
	}

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, prefix, ref, want string
	}{
		{"remote", "refs/remotes/origin", "main", remote},
		{"remote trailing slash", "refs/remotes/origin/", "main", remote},
		{"remote shorthand prefix", "remotes/origin", "main", remote},
		{"remote abbreviated prefix", "origin", "main", remote},
		{"local shorthand prefix", "heads", "tagged", local},
		{"tag shorthand prefix", "tags", "annotated", remote},
		{"local versus tag", "refs/heads/", "tagged", local},
		{"nested branch", "refs/remotes/origin", "topic/nested", remote},
		{"missing namespace falls back", "refs/remotes/missing", "main", local},
		{"missing shorthand namespace falls back", "remotes/missing", "main", local},
		{"missing branch", "refs/remotes/origin", "missing", ""},
		{"empty prefix", "", "main", local},
		{"qualified local", "refs/remotes/origin", "refs/heads/main", local},
		{"qualified remote", "refs/heads", "refs/remotes/origin/main", remote},
		{"qualified tag", "refs/heads", "refs/tags/main", local},
		{"annotated tag", "refs/tags", "annotated", remote},
		{"commit hash", "refs/remotes/origin", local, local},
		{"previous version hash", "", local, local},
		{"HEAD", "refs/heads", "HEAD", remote},
		{"HEAD parent", "refs/heads", "HEAD~1", local},
		{"hash parent", "refs/heads", remote + "^", local},
		{"abbreviated hash", "refs/remotes/origin", local[:12], local},
		{"odd abbreviated hash", "refs/heads", remote[:11], remote},
		{"hexadecimal branch versus tag object", "refs/heads", tagHash[:12], local},
		{"branch versus hash", "refs/remotes/origin", remote[:12], local},
		{"branch versus tag object", "refs/remotes/origin", tagHash[:12], local},
		{"hexadecimal branch", "refs/remotes/origin", treeHash[:12], remote},
		{"full hexadecimal branch", "refs/remotes/origin", treeHash, remote},
		{"shorthand local ref", "refs/remotes/origin", "heads/work", remote},
		{"shorthand remote ref", "refs/heads", "remotes/origin/main", remote},
		{"remote branch with heads prefix", "refs/heads", "origin/main", remote},
		{"shorthand tag ref", "refs/heads", "tags/annotated", remote},
		{"custom qualified ref", "refs/heads", "meta/config", remote},
		{"namespace-only parent", "refs/remotes/origin", "only~1", local},
		{"namespace-only peel", "refs/remotes/origin", "only^0", remote},
		{"namespaced expression", "refs/remotes/origin", "main^0", remote},
		{"HEAD alias", "refs/remotes/origin", "@", remote},
		{"top-level ref", "refs/remotes/origin", "ORIG_HEAD", local},
		{"blob expression", "refs/remotes/origin", "main:file.txt", ""},
		{"normalized fallback", "refs/remotes/origin", "missing/../only", remote},
		{"empty revision fallback", "refs/heads/main", "", local},
		{"tag as branch", "refs/heads", "annotated", remote},
		{"tag missing from namespace", "refs/remotes/origin", "annotated", remote},
		{"option-like name", "refs/heads", "--all", ""},
		{"option-like name without prefix", "", "--output=x", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commit, err := getCommit(repo, tt.prefix, tt.ref, nil)
			if tt.want == "" {
				if !errors.Is(err, plumbing.ErrReferenceNotFound) {
					t.Errorf("getCommit(%q, %q) error = %v, want reference not found", tt.prefix, tt.ref, err)
				}
				return
			}
			if err != nil {
				t.Errorf("getCommit(%q, %q): %v", tt.prefix, tt.ref, err)
			} else if got := commit.Hash.String(); got != tt.want {
				t.Errorf("getCommit(%q, %q) = %s, want %s", tt.prefix, tt.ref, got, tt.want)
			}
		})
	}
}

func TestIndexBranchPrefixDelta(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "work")
	options := Options{
		RepoDir:      dir,
		BranchPrefix: "refs/remotes/origin",
		Branches:     []string{"main"},
		BuildOptions: index.Options{
			IndexDir:              t.TempDir(),
			RepositoryDescription: zoekt.Repository{Name: "repository"},
			DisableCTags:          true,
		},
	}

	for _, content := range []string{"initial remote payload", "updated remote payload"} {
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		testutil.RunGit(t, dir, "add", ".")
		testutil.RunGit(t, dir, "commit", "-m", content)
		remote := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD"))
		testutil.RunGit(t, dir, "update-ref", "refs/remotes/origin/main", remote)

		if options.BuildOptions.IsDelta {
			if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("wrong branch payload"), 0o644); err != nil {
				t.Fatal(err)
			}
			testutil.RunGit(t, dir, "commit", "-am", "local competitor")
			testutil.RunGit(t, dir, "branch", "main")
		}

		normalBuildCalled := false
		_, err := indexGitRepo(context.Background(), options, gitIndexConfig{
			prepareNormalBuild: func(options Options, repo *git.Repository) (map[fileKey]BlobLocation, map[string]map[string]plumbing.Hash, error) {
				normalBuildCalled = true
				return prepareNormalBuild(options, repo)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if options.BuildOptions.IsDelta && normalBuildCalled {
			t.Fatal("delta build fell back to a normal build")
		}

		ss, err := search.NewDirectorySearcher(options.BuildOptions.IndexDir)
		if err != nil {
			t.Fatal(err)
		}
		result, err := ss.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
		ss.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Files) != 1 || string(result.Files[0].Content) != content {
			t.Errorf("indexed files = %v, want file.txt with content %q", result.Files, content)
		}
		for _, shard := range options.BuildOptions.FindAllShards() {
			repos, _, err := index.ReadMetadataPath(shard)
			if err != nil {
				t.Fatal(err)
			}
			want := []zoekt.RepositoryBranch{{Name: "main", Version: remote}}
			if len(repos) != 1 || !cmp.Equal(repos[0].Branches, want) {
				t.Errorf("indexed repositories = %v, want main at %s", repos, remote)
			}
		}
		options.BuildOptions.IsDelta = true
	}
}

func TestIndexEmptyRepo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	cmd := exec.Command("git", "init", "-b", "master", "repo")
	cmd.Dir = dir
	cmd.Env = testutil.GitEnv()

	if err := cmd.Run(); err != nil {
		t.Fatalf("cmd.Run: %v", err)
	}

	desc := zoekt.Repository{
		Name: "repo",
	}
	opts := Options{
		RepoDir: filepath.Join(dir, "repo", ".git"),
		BuildOptions: index.Options{
			RepositoryDescription: desc,
			IndexDir:              dir,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatalf("IndexGitRepo: %v", err)
	}
}

func TestIndexNonexistentRepo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	desc := zoekt.Repository{
		Name: "nonexistent",
	}
	opts := Options{
		RepoDir:  "does/not/exist",
		Branches: []string{"main"},
		BuildOptions: index.Options{
			RepositoryDescription: desc,
			IndexDir:              dir,
		},
	}

	if _, err := IndexGitRepo(opts); err == nil {
		t.Fatal("expected error, got none")
	} else if !errors.Is(err, git.ErrRepositoryNotExists) {
		t.Fatalf("expected git.ErrRepositoryNotExists, got %v", err)
	}
}

func TestIndexTinyRepo(t *testing.T) {
	t.Parallel()

	// Create a repo with one file in it.
	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main", "repo")

	repoDir := filepath.Join(dir, "repo")
	if err := os.WriteFile(filepath.Join(repoDir, "file1.go"), []byte("package main\n\nfunc main() {}\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	testutil.RunGit(t, repoDir, "add", ".")
	testutil.RunGit(t, repoDir, "commit", "-m", "initial commit")

	// Test that indexing accepts both the repo directory, and the .git subdirectory.
	for _, testDir := range []string{"repo", "repo/.git"} {
		opts := Options{
			RepoDir:  filepath.Join(dir, testDir),
			Branches: []string{"main"},
			BuildOptions: index.Options{
				RepositoryDescription: zoekt.Repository{Name: "repo"},
				IndexDir:              dir,
			},
		}

		if _, err := IndexGitRepo(opts); err != nil {
			t.Fatalf("unexpected error %v", err)
		}

		searcher, err := search.NewDirectorySearcher(dir)
		if err != nil {
			t.Fatal("NewDirectorySearcher", err)
		}

		results, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
		searcher.Close()

		if err != nil {
			t.Fatal("search failed", err)
		}

		if len(results.Files) != 1 {
			t.Fatalf("got search result %v, want 1 file", results.Files)
		}
	}
}

// A blob input error must not publish the documents read so far over the
// existing index, whether they are still buffered or already staged as shards.
func TestIndexGitRepo_InputFailurePreservesIndex(t *testing.T) {
	for _, shardMax := range []int{1, 1024} {
		t.Run(fmt.Sprintf("shardMax=%d", shardMax), func(t *testing.T) {
			repoDir := filepath.Join(t.TempDir(), "repo")
			testutil.RunGit(t, filepath.Dir(repoDir), "init", "-b", "main", "repo")
			commit := func(version string) {
				for _, name := range []string{"a.txt", "b.txt"} {
					if err := os.WriteFile(filepath.Join(repoDir, name), []byte(version+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				testutil.RunGit(t, repoDir, "add", ".")
				testutil.RunGit(t, repoDir, "commit", "-m", version)
			}
			indexDir := t.TempDir()
			searchFiles := func() map[string]string {
				s, err := search.NewDirectorySearcher(indexDir)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				result, err := s.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
				if err != nil {
					t.Fatal(err)
				}
				files := map[string]string{}
				for _, f := range result.Files {
					files[f.FileName] = string(f.Content)
				}
				return files
			}

			commit("old")
			opts := Options{
				RepoDir:  repoDir,
				Branches: []string{"main"},
				BuildOptions: index.Options{
					RepositoryDescription: zoekt.Repository{Name: "repo"},
					IndexDir:              indexDir,
					DisableCTags:          true,
					ShardMax:              shardMax,
					Parallelism:           2,
					LargeFiles:            []string{"*"}, // Avoid the cat-file filter support probe.
				},
			}
			if _, err := IndexGitRepo(opts); err != nil {
				t.Fatal(err)
			}
			want := searchFiles()

			// Replace git with a cat-file that returns the first new blob and then fails.
			commit("new")
			firstID := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", "HEAD:a.txt"))
			binDir := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\nprintf '%s blob 4\\nnew\\n\\n'\nexit 17\n", firstID)
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("ZOEKT_DISABLE_CATFILE_BATCH", "false")

			if _, err := IndexGitRepo(opts); err == nil {
				t.Fatal("IndexGitRepo succeeded, want input error")
			}
			if diff := cmp.Diff(want, searchFiles()); diff != "" {
				t.Errorf("search after input failure (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIndexGitRepo_Worktree(t *testing.T) {
	t.Parallel()

	_, worktreeDir := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	indexDir := t.TempDir()

	opts := Options{
		RepoDir:  worktreeDir,
		Branches: []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              indexDir,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatalf("IndexGitRepo(worktree): %v", err)
	}

	searcher, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal("NewDirectorySearcher", err)
	}
	defer searcher.Close()

	results, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal("search failed", err)
	}

	if len(results.Files) != 1 {
		t.Fatalf("got search result %v, want 1 file", results.Files)
	}
}

func TestIndexGitRepo_SharedClone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main", "orig")
	for _, name := range []string{"a/a.go", "b/b.go"} {
		p := filepath.Join(dir, "orig", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testutil.RunGit(t, filepath.Join(dir, "orig"), "add", ".")
	testutil.RunGit(t, filepath.Join(dir, "orig"), "commit", "-m", "initial commit")

	// The clone's new commit is local, but tree b/ is only in orig.
	testutil.RunGit(t, dir, "clone", "--shared", "orig", "clone")
	repoDir := filepath.Join(dir, "clone")
	if err := os.WriteFile(filepath.Join(repoDir, "a", "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repoDir, "commit", "-am", "change a")

	indexDir := t.TempDir()
	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              indexDir,
		},
	}
	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatalf("IndexGitRepo: %v", err)
	}

	searcher, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal("NewDirectorySearcher", err)
	}
	defer searcher.Close()

	results, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal("search failed", err)
	}
	if len(results.Files) != 2 {
		t.Fatalf("got search result %v, want 2 files", results.Files)
	}
}

func TestIndexGitRepoPreservesRepositoryName(t *testing.T) {
	t.Parallel()

	repoDir, _ := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	indexDir := t.TempDir()
	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "local/repo"},
			IndexDir:              indexDir,
			DisableCTags:          true,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatal(err)
	}
	shards, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 1 {
		t.Fatalf("got %d shards, want 1", len(shards))
	}
	repositories, _, err := index.ReadMetadataPath(shards[0])
	if err != nil {
		t.Fatal(err)
	}
	if got, want := repositories[0].Name, opts.BuildOptions.RepositoryDescription.Name; got != want {
		t.Fatalf("repository name is %q, want %q", got, want)
	}
}

func TestIndexGitRepoPrefersConfiguredRepositoryName(t *testing.T) {
	t.Parallel()

	configuredName := "github.com/sgtest/go-diff"
	fallbackName := url.QueryEscape(configuredName)
	repoDir, _ := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	testutil.RunGit(t, repoDir, "config", "zoekt.name", configuredName)

	indexDir := t.TempDir()
	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: fallbackName},
			IndexDir:              indexDir,
			DisableCTags:          true,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatal(err)
	}
	shards, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 1 {
		t.Fatalf("got %d shards, want 1", len(shards))
	}
	repositories, _, err := index.ReadMetadataPath(shards[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := repositories[0].Name; got != configuredName {
		t.Fatalf("repository name is %q, want %q", got, configuredName)
	}
	if got, wantPrefix := filepath.Base(shards[0]), url.QueryEscape(configuredName)+"_v"; !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("shard name is %q, want prefix %q", got, wantPrefix)
	}
}

func TestIndexGitRepoPreservesRepositoryNameOnTemplateError(t *testing.T) {
	t.Parallel()

	repoDir, _ := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	testutil.RunGit(t, repoDir, "config", "remote.origin.url", "git@example.com:sourcegraph/zoekt.git")

	indexDir := t.TempDir()
	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "local/repo"},
			IndexDir:              indexDir,
			DisableCTags:          true,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatal(err)
	}
	shards, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 1 {
		t.Fatalf("got %d shards, want 1", len(shards))
	}
	repositories, _, err := index.ReadMetadataPath(shards[0])
	if err != nil {
		t.Fatal(err)
	}
	if got, want := repositories[0].Name, opts.BuildOptions.RepositoryDescription.Name; got != want {
		t.Fatalf("repository name is %q, want %q", got, want)
	}
}

func TestOpenRepoVariants(t *testing.T) {
	t.Parallel()

	repoDir, worktreeDir := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	bareDir := cloneBareRepo(t, repoDir)

	paths := []struct {
		name string
		path string
	}{
		{name: "repo root", path: repoDir},
		{name: "dot git dir", path: filepath.Join(repoDir, ".git")},
		{name: "worktree root", path: worktreeDir},
		{name: "bare repo root", path: bareDir},
	}

	openers := []struct {
		name string
		open func(t *testing.T, repoDir string) *git.Repository
	}{
		{
			name: "plain",
			open: func(t *testing.T, repoDir string) *git.Repository {
				t.Helper()

				repo, err := plainOpenRepo(repoDir)
				if err != nil {
					t.Fatalf("plainOpenRepo(%q): %v", repoDir, err)
				}

				return repo
			},
		},
		{
			name: "optimized",
			open: func(t *testing.T, repoDir string) *git.Repository {
				t.Helper()

				repo, closer, err := openRepo(repoDir)
				if err != nil {
					t.Fatalf("openRepo(%q): %v", repoDir, err)
				}
				t.Cleanup(func() {
					_ = closer.Close()
				})

				return repo
			},
		},
	}

	for _, opener := range openers {
		for _, tc := range paths {
			t.Run(opener.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				repo := opener.open(t, tc.path)

				head, err := repo.Head()
				if err != nil {
					t.Fatalf("repo.Head(): %v", err)
				}

				if _, err := repo.CommitObject(head.Hash()); err != nil {
					t.Fatalf("repo.CommitObject(%s): %v", head.Hash(), err)
				}
			})
		}
	}
}

func TestIndexGitRepo_BareRepo_LegacyRepoOpen(t *testing.T) {
	repoDir, _ := initGitWorktree(t, "file1.go", "package main\n\nfunc main() {}\n")
	bareDir := cloneBareRepo(t, repoDir)
	indexDir := t.TempDir()

	t.Setenv("ZOEKT_DISABLE_GOGIT_OPTIMIZATION", "true")

	opts := Options{
		RepoDir:  bareDir,
		Branches: []string{"main"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              indexDir,
		},
	}

	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatalf("IndexGitRepo(bare, legacy open): %v", err)
	}

	searcher, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal("NewDirectorySearcher", err)
	}
	defer searcher.Close()

	results, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal("search failed", err)
	}

	if len(results.Files) != 1 || results.Files[0].FileName != "file1.go" {
		t.Fatalf("got search result %v, want file1.go", results.Files)
	}
}

func TestCatfileFilterSpec(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts Options
		want string
	}{
		{
			name: "size max",
			opts: Options{BuildOptions: index.Options{SizeMax: 1 << 20}},
			want: "blob:limit=1048577",
		},
		{
			name: "large file exception disables filter",
			opts: Options{BuildOptions: index.Options{SizeMax: 1 << 20, LargeFiles: []string{"*.bin"}}},
			want: "",
		},
		{
			name: "zero size max disables filter",
			opts: Options{BuildOptions: index.Options{SizeMax: 0}},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := catfileFilterSpec(tc.opts); got != tc.want {
				t.Fatalf("catfileFilterSpec() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIndexGitRepo_CatfileFilterUnsupportedFallsBack(t *testing.T) {
	repoDir, _ := initGitWorktree(t, "hello.txt", "hello world\n")
	indexDir := t.TempDir()

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	fakeGit := filepath.Join(binDir, "git")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != cat-file ]; then exec %q \"$@\"; fi\necho 'cat-file --filter unsupported' >&2\nexit 129\n", realGit)
	if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%q): %v", fakeGit, err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("ZOEKT_DISABLE_CATFILE_BATCH", "false")

	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"main"},
		BuildOptions: index.Options{
			DisableCTags:          true,
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              indexDir,
			SizeMax:               1 << 20,
		},
	}
	if _, err := IndexGitRepo(opts); err != nil {
		t.Fatalf("IndexGitRepo: %v", err)
	}

	searcher, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal("NewDirectorySearcher", err)
	}
	defer searcher.Close()

	results, err := searcher.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{})
	if err != nil {
		t.Fatal("search failed", err)
	}
	if len(results.Files) != 1 || results.Files[0].FileName != "hello.txt" {
		t.Fatalf("got search result %v, want hello.txt", results.Files)
	}
}

func initGitWorktree(t *testing.T, fileName, content string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main", "repo")

	repoDir := filepath.Join(dir, "repo")
	if err := os.WriteFile(filepath.Join(repoDir, fileName), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	testutil.RunGit(t, repoDir, "config", "remote.origin.url", "git@github.com:sourcegraph/zoekt.git")
	testutil.RunGit(t, repoDir, "add", ".")
	testutil.RunGit(t, repoDir, "commit", "-m", "initial commit")

	worktreeDir := filepath.Join(dir, "wt")
	testutil.RunGit(t, repoDir, "worktree", "add", "-b", "worktree-branch", worktreeDir)

	return repoDir, worktreeDir
}

func cloneBareRepo(t *testing.T, repoDir string) string {
	t.Helper()

	bareDir := filepath.Join(t.TempDir(), "repo.git")
	testutil.RunGit(t, filepath.Dir(repoDir), "clone", "--bare", repoDir, bareDir)

	return bareDir
}

func TestIndexDeltaBasic(t *testing.T) {
	t.Parallel()

	type branchToDocumentMap map[string][]index.Document

	type step struct {
		name             string
		addedDocuments   branchToDocumentMap
		deletedDocuments branchToDocumentMap
		optFn            func(t *testing.T, options *Options)

		expectedFallbackToNormalBuild bool
		expectedDocuments             []index.Document
	}

	helloWorld := index.Document{Name: "hello_world.txt", Content: []byte("hello")}

	fruitV1 := index.Document{Name: "best_fruit.txt", Content: []byte("strawberry")}
	fruitV1InFolder := index.Document{Name: "the_best/best_fruit.txt", Content: fruitV1.Content}
	fruitV1WithNewName := index.Document{Name: "new_fruit.txt", Content: fruitV1.Content}

	fruitV2 := index.Document{Name: "best_fruit.txt", Content: []byte("grapes")}
	fruitV2InFolder := index.Document{Name: "the_best/best_fruit.txt", Content: fruitV2.Content}

	fruitV3 := index.Document{Name: "best_fruit.txt", Content: []byte("oranges")}
	fruitV4 := index.Document{Name: "best_fruit.txt", Content: []byte("apples")}

	foo := index.Document{Name: "foo.txt", Content: []byte("bar")}

	emptySourcegraphIgnore := index.Document{Name: ignore.IgnoreFile}
	sourcegraphIgnoreWithContent := index.Document{Name: ignore.IgnoreFile, Content: []byte("good_content.txt")}

	for _, test := range []struct {
		name     string
		branches []string
		steps    []step
	}{
		{
			name:     "modification",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{helloWorld, fruitV1},
					},

					expectedDocuments: []index.Document{helloWorld, fruitV1},
				},
				{
					name: "add newer version of fruits",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{helloWorld, fruitV2},
				},
			},
		},
		{
			name:     "modification only inside nested folder",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{foo, fruitV1InFolder},
					},

					expectedDocuments: []index.Document{foo, fruitV1InFolder},
				},
				{
					name: "add newer version of fruits inside folder",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2InFolder},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{foo, fruitV2InFolder},
				},
			},
		},
		{
			name:     "addition",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{helloWorld, fruitV1},
					},

					expectedDocuments: []index.Document{helloWorld, fruitV1},
				},
				{
					name: "add new file - foo",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{foo},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{helloWorld, fruitV1, foo},
				},
			},
		},
		{
			name:     "deletion",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{helloWorld, fruitV1, foo},
					},

					expectedDocuments: []index.Document{helloWorld, fruitV1, foo},
				},
				{
					name:           "delete foo file",
					addedDocuments: nil,
					deletedDocuments: branchToDocumentMap{
						"main": []index.Document{foo},
					},

					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{helloWorld, fruitV1},
				},
			},
		},
		{
			name:     "addition and deletion on only one branch",
			branches: []string{"main", "release", "dev"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main":    []index.Document{fruitV1},
						"release": []index.Document{fruitV2},
						"dev":     []index.Document{fruitV3},
					},

					expectedDocuments: []index.Document{fruitV1, fruitV2, fruitV3},
				},
				{
					name: "replace fruits v3 with v4 on 'dev', delete fruits on 'main'",
					addedDocuments: branchToDocumentMap{
						"dev": []index.Document{fruitV4},
					},
					deletedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
					},

					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV2, fruitV4},
				},
			},
		},
		{
			name:     "rename",
			branches: []string{"main", "release"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main":    []index.Document{fruitV1},
						"release": []index.Document{fruitV2},
					},
					expectedDocuments: []index.Document{fruitV1, fruitV2},
				},
				{
					name: "rename fruits file on 'main' + ensure that unmodified fruits file on 'release' is still searchable",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1WithNewName},
					},
					deletedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
					},

					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV1WithNewName, fruitV2},
				},
			},
		},
		{
			name:     "modification: update one branch with version of document from another branch (a.k.a. Keegan's test)",
			branches: []string{"main", "dev"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
						"dev":  []index.Document{fruitV2},
					},
					expectedDocuments: []index.Document{fruitV1, fruitV2},
				},
				{
					name: "switch main to dev's older version of fruits + bump dev's fruits to new version",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2},
						"dev":  []index.Document{fruitV3},
					},

					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV2, fruitV3},
				},
			},
		},
		{
			name:     "no-op delta builds (reindexing the same commits)",
			branches: []string{"main", "dev"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1, foo},
						"dev":  []index.Document{helloWorld},
					},
					expectedDocuments: []index.Document{fruitV1, foo, helloWorld},
				},
				{
					name: "first no-op (normal build -> delta build)",
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV1, foo, helloWorld},
				},
				{
					name: "second no-op (delta build -> delta build)",
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV1, foo, helloWorld},
				},
			},
		},
		{
			name:     "should fallback to normal build if no prior shards exist",
			branches: []string{"main"},
			steps: []step{
				{
					name: "attempt delta build on a repository that hasn't been indexed yet",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{helloWorld},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{helloWorld},
				},
			},
		},
		{
			name:     "should fallback to normal build if the set of requested repository branches changes",
			branches: []string{"main", "release", "dev"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main":    []index.Document{fruitV1},
						"release": []index.Document{fruitV2},
						"dev":     []index.Document{fruitV3},
					},

					expectedDocuments: []index.Document{fruitV1, fruitV2, fruitV3},
				},
				{
					name: "try delta build after dropping 'main' branch from index ",
					addedDocuments: branchToDocumentMap{
						"release": []index.Document{fruitV4},
					},
					optFn: func(t *testing.T, o *Options) {
						o.Branches = []string{"HEAD", "release", "dev"} // a bit of a hack to override it this way, but it gets the job done
						o.BuildOptions.IsDelta = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{fruitV3, fruitV4},
				},
			},
		},
		{
			name:     "should expand branches correctly when using wildcards in branch names",
			branches: []string{"release/1", "release/2"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"release/1": []index.Document{fruitV1},
						"release/2": []index.Document{fruitV2},
					},

					expectedDocuments: []index.Document{fruitV1, fruitV2},
				},
				{
					name: "try delta build with wildcard in branches",
					optFn: func(t *testing.T, o *Options) {
						// use a wildcard here
						o.Branches = []string{"HEAD", "release/*"}
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{fruitV1, fruitV2},
				},
			},
		},
		{
			name:     "should fallback to normal build if one or more index options updates requires a full build",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
					},

					expectedDocuments: []index.Document{fruitV1},
				},
				{
					name: "try delta build after updating Disable CTags index option",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
						o.BuildOptions.DisableCTags = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{fruitV2},
				},
				{
					name: "try delta build after reverting Disable CTags index option",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV3},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
						o.BuildOptions.DisableCTags = false
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{fruitV3},
				},
			},
		},
		{
			name:     "should successfully perform multiple delta builds after disabling symbols",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
					},

					expectedDocuments: []index.Document{fruitV1},
				},
				{
					name: "try delta build after updating Disable CTags index option",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
						o.BuildOptions.DisableCTags = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{fruitV2},
				},
				{
					name: "try another delta build while CTags is still disabled",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV3},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
						o.BuildOptions.DisableCTags = true
					},

					expectedDocuments: []index.Document{fruitV3},
				},
			},
		},
		{
			name:     "should fallback to normal build if repository has unsupported Sourcegraph ignore file",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{emptySourcegraphIgnore},
					},

					expectedDocuments: []index.Document{emptySourcegraphIgnore},
				},
				{
					name: "attempt delta build after modifying ignore file",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{sourcegraphIgnoreWithContent},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{sourcegraphIgnoreWithContent},
				},
			},
		},
		{
			name:     "should fallback to a full, normal build if the repository has more than the specified threshold of shards",
			branches: []string{"main"},
			steps: []step{
				{
					name: "setup: first shard",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{foo},
					},

					expectedDocuments: []index.Document{foo},
				},
				{
					name: "setup: second shard (delta)",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV1},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{foo, fruitV1},
				},
				{
					name: "setup: third shard (delta)",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{helloWorld},
					},
					optFn: func(t *testing.T, o *Options) {
						o.BuildOptions.IsDelta = true
					},

					expectedDocuments: []index.Document{foo, fruitV1, helloWorld},
				},
				{
					name: "attempt another delta build after we already blew past the shard threshold",
					addedDocuments: branchToDocumentMap{
						"main": []index.Document{fruitV2InFolder},
					},
					optFn: func(t *testing.T, o *Options) {
						o.DeltaShardNumberFallbackThreshold = 2
						o.BuildOptions.IsDelta = true
					},

					expectedFallbackToNormalBuild: true,
					expectedDocuments:             []index.Document{foo, fruitV1, helloWorld, fruitV2InFolder},
				},
			},
		},
	} {

		// With withDeltaBase, each delta build runs without the existing
		// shards: they are moved out of the index directory and described in
		// DeltaBase, then moved back next to what the build wrote, as when
		// the shards live in object storage. The results must be the same.
		for _, withDeltaBase := range []bool{false, true} {
			name := test.name
			if withDeltaBase {
				name += " with delta base"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				indexDir := t.TempDir()
				repositoryDir := t.TempDir()

				// setup: initialize the repository and all of its branches
				testutil.RunGit(t, repositoryDir, "init", "-b", "master")

				for _, b := range test.branches {
					testutil.RunGit(t, repositoryDir, "checkout", "-b", b)
					testutil.RunGit(t, repositoryDir, "commit", "--allow-empty", "-m", "empty commit")
				}

				for _, step := range test.steps {
					t.Run(step.name, func(t *testing.T) {
						for _, b := range test.branches {
							// setup: for each branch, process any document deletions / additions and commit those changes

							hadChange := false

							testutil.RunGit(t, repositoryDir, "checkout", b)

							for _, d := range step.deletedDocuments[b] {
								hadChange = true

								file := filepath.Join(repositoryDir, d.Name)

								err := os.Remove(file)
								if err != nil {
									t.Fatalf("deleting file %q: %s", d.Name, err)
								}
							}

							for _, d := range step.addedDocuments[b] {
								hadChange = true

								file := filepath.Join(repositoryDir, d.Name)

								err := os.MkdirAll(filepath.Dir(file), 0o755)
								if err != nil {
									t.Fatalf("ensuring that folders exist for file %q: %s", file, err)
								}

								err = os.WriteFile(file, d.Content, 0o644)
								if err != nil {
									t.Fatalf("writing file %q: %s", d.Name, err)
								}
							}

							if !hadChange {
								continue
							}

							testutil.RunGit(t, repositoryDir, "add", "-A")
							testutil.RunGit(t, repositoryDir, "commit", "-m", step.name)
						}

						// setup: prepare indexOptions with given overrides
						buildOptions := index.Options{
							IndexDir: indexDir,
							RepositoryDescription: zoekt.Repository{
								Name: "repository",
							},
							IsDelta: false,
						}
						buildOptions.SetDefaults()

						branches := append([]string{"HEAD"}, test.branches...)

						options := Options{
							RepoDir:      filepath.Join(repositoryDir, ".git"),
							BuildOptions: buildOptions,
							Branches:     branches,
						}

						if step.optFn != nil {
							step.optFn(t, &options)
						}

						// setup: prepare spy versions of prepare delta / normal build so that we can observe
						// whether they were called appropriately
						deltaBuildCalled := false
						prepareDeltaSpy := func(options Options, repository *git.Repository) (repos map[fileKey]BlobLocation, branchVersions map[string]map[string]plumbing.Hash, changedOrDeletedPaths []string, err error) {
							deltaBuildCalled = true
							return prepareDeltaBuild(options, repository)
						}

						normalBuildCalled := false
						prepareNormalSpy := func(options Options, repository *git.Repository) (repos map[fileKey]BlobLocation, branchVersions map[string]map[string]plumbing.Hash, err error) {
							normalBuildCalled = true
							return prepareNormalBuild(options, repository)
						}

						var moved []string
						storeDir := t.TempDir()
						if withDeltaBase && options.BuildOptions.IsDelta {
							for _, shard := range options.BuildOptions.FindAllShards() {
								repos, _, err := index.ReadMetadataPath(shard)
								if err != nil {
									t.Fatalf("ReadMetadataPath(%s): %s", shard, err)
								}
								options.BuildOptions.DeltaBase = append(options.BuildOptions.DeltaBase, index.DeltaBaseShard{Path: shard, Repository: *repos[0]})
								for _, p := range []string{shard, shard + ".meta"} {
									if err := os.Rename(p, filepath.Join(storeDir, filepath.Base(p))); err == nil {
										moved = append(moved, p)
									}
								}
							}
						}

						// run test
						_, err := indexGitRepo(context.Background(), options, gitIndexConfig{
							prepareDeltaBuild:  prepareDeltaSpy,
							prepareNormalBuild: prepareNormalSpy,
						})
						if err != nil {
							t.Fatalf("IndexGitRepo: %s", err)
						}

						// A full build replaces the old shards. A delta build keeps
						// them, with the ".meta" files it wrote replacing the old ones.
						if !normalBuildCalled {
							for _, p := range moved {
								if _, err := os.Stat(p); err == nil {
									continue
								}
								if err := os.Rename(filepath.Join(storeDir, filepath.Base(p)), p); err != nil {
									t.Fatal(err)
								}
							}
						}

						if options.BuildOptions.IsDelta != deltaBuildCalled {
							// We should always try a delta build if we request it in the options.
							t.Fatalf("expected deltaBuildCalled to be %t, got %t", options.BuildOptions.IsDelta, deltaBuildCalled)
						}

						if options.BuildOptions.IsDelta && (step.expectedFallbackToNormalBuild != normalBuildCalled) {
							// We only check the normal spy on delta builds because it's only considered a "fallback" if we
							// asked for a delta build in the first place.
							t.Fatalf("expected normalBuildCalled to be %t, got %t", step.expectedFallbackToNormalBuild, normalBuildCalled)
						}

						// examine outcome: load shards into a searcher instance and run a dummy search query
						// that returns every document contained in the shards
						//
						// then, compare returned set of documents with the expected set for the step and see if they agree

						ss, err := search.NewDirectorySearcher(indexDir)
						if err != nil {
							t.Fatalf("NewDirectorySearcher(%s): %s", indexDir, err)
						}
						defer ss.Close()

						searchOpts := &zoekt.SearchOptions{Whole: true}
						result, err := ss.Search(context.Background(), &query.Const{Value: true}, searchOpts)
						if err != nil {
							t.Fatalf("Search: %s", err)
						}

						var receivedDocuments []index.Document
						for _, f := range result.Files {
							receivedDocuments = append(receivedDocuments, index.Document{
								Name:    f.FileName,
								Content: f.Content,
							})
						}

						for _, docs := range [][]index.Document{step.expectedDocuments, receivedDocuments} {
							sort.Slice(docs, func(i, j int) bool {
								a, b := docs[i], docs[j]

								// first compare names, then fallback to contents if the names are equal

								if a.Name < b.Name {
									return true
								}

								if a.Name > b.Name {
									return false
								}

								return bytes.Compare(a.Content, b.Content) < 0
							})
						}

						compareOptions := []cmp.Option{
							cmpopts.IgnoreFields(index.Document{}, "Branches", "rankFlags"),
							cmpopts.EquateEmpty(),
						}

						if diff := cmp.Diff(step.expectedDocuments, receivedDocuments, compareOptions...); diff != "" {
							t.Errorf("diff in received documents (-want +got):%s\n:", diff)
						}
					})
				}
			})
		}
	}
}

// A delta build of a repository that was merged into a compound shard must
// fall back to a normal build instead of failing on every attempt.
func TestIndexGitRepo_DeltaInCompoundShardFallsBack(t *testing.T) {
	indexDir := t.TempDir()
	repoDir := t.TempDir()
	testutil.RunGit(t, repoDir, "init", "-b", "main")
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		testutil.RunGit(t, repoDir, "add", "-A")
		testutil.RunGit(t, repoDir, "commit", "-m", content)
	}
	opts := func(delta bool) Options {
		return Options{
			RepoDir:  filepath.Join(repoDir, ".git"),
			Branches: []string{"main"},
			BuildOptions: index.Options{
				IndexDir:              indexDir,
				RepositoryDescription: zoekt.Repository{Name: "repo", ID: 1},
				DisableCTags:          true,
				ShardMerging:          true,
				IsDelta:               delta,
			},
		}
	}

	write("oldneedle")
	if _, err := IndexGitRepo(opts(false)); err != nil {
		t.Fatal(err)
	}

	// Merge the repository with another one into a compound shard, as
	// indexserver does for repositories without recent commits.
	other := index.Options{
		IndexDir:              indexDir,
		RepositoryDescription: zoekt.Repository{Name: "other", ID: 2},
		DisableCTags:          true,
	}
	b, err := index.NewBuilder(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AddFile("o.txt", []byte("other")); err != nil {
		t.Fatal(err)
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	simple, err := filepath.Glob(filepath.Join(indexDir, "*.zoekt"))
	if err != nil || len(simple) != 2 {
		t.Fatalf("want 2 simple shards, got %v, %v", simple, err)
	}
	var files []index.IndexFile
	for _, fn := range simple {
		f, err := os.Open(fn)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		inf, err := index.NewIndexFile(f)
		if err != nil {
			t.Fatal(err)
		}
		defer inf.Close()
		files = append(files, inf)
	}
	tmp, dst, err := index.Merge(indexDir, files...)
	if err != nil {
		t.Fatal(err)
	}
	for _, fn := range simple {
		if err := os.Remove(fn); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}

	write("newneedle")
	if _, err := IndexGitRepo(opts(true)); err != nil {
		t.Fatalf("delta build of repository in compound shard: %v", err)
	}

	ss, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	for needle, want := range map[string]int{"newneedle": 1, "oldneedle": 0, "other": 1} {
		res, err := ss.Search(context.Background(), &query.Substring{Pattern: needle, Content: true}, &zoekt.SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Files) != want {
			t.Errorf("%q: got %d files, want %d", needle, len(res.Files), want)
		}
	}
}

func TestSetTemplates_e2e(t *testing.T) {
	t.Parallel()

	repositoryDir := t.TempDir()

	// setup: initialize the repository and all of its branches
	testutil.RunGit(t, repositoryDir, "init", "-b", "master")
	testutil.RunGit(t, repositoryDir, "config", "remote.origin.url", "git@github.com:sourcegraph/zoekt.git")
	desc := zoekt.Repository{}
	if err := setTemplatesFromConfig(&desc, repositoryDir); err != nil {
		t.Fatalf("setTemplatesFromConfig: %v", err)
	}

	if got, want := desc.FileURLTemplate, `{{URLJoinPath "https://github.com/sourcegraph/zoekt" "blob" .Version .Path}}`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSetTemplates_Worktree(t *testing.T) {
	t.Parallel()

	_, worktreeDir := initGitWorktree(t, "hello.go", "package main\n")
	desc := zoekt.Repository{}

	if err := setTemplatesFromConfig(&desc, worktreeDir); err != nil {
		t.Fatalf("setTemplatesFromConfig(worktree): %v", err)
	}

	if got, want := desc.FileURLTemplate, `{{URLJoinPath "https://github.com/sourcegraph/zoekt" "blob" .Version .Path}}`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSetTemplates(t *testing.T) {
	t.Parallel()

	base := "https://example.com/repo/name"
	version := "VERSION"
	path := "dir/name.txt"
	lineNumber := 10
	cases := []struct {
		typ    string
		commit string
		file   string
		line   string
	}{{
		typ:    "gitiles",
		commit: "https://example.com/repo/name/%2B/VERSION",
		file:   "https://example.com/repo/name/%2B/VERSION/dir/name.txt",
		line:   "#10",
	}, {
		typ:    "github",
		commit: "https://example.com/repo/name/commit/VERSION",
		file:   "https://example.com/repo/name/blob/VERSION/dir/name.txt",
		line:   "#L10",
	}, {
		typ:    "cgit",
		commit: "https://example.com/repo/name/commit/?id=VERSION",
		file:   "https://example.com/repo/name/tree/dir/name.txt/?id=VERSION",
		line:   "#n10",
	}, {
		typ:    "gitweb",
		commit: "https://example.com/repo/name;a=commit;h=VERSION",
		file:   "https://example.com/repo/name;a=blob;f=dir/name.txt;hb=VERSION",
		line:   "#l10",
	}, {
		typ:    "source.bazel.build",
		commit: "https://example.com/repo/name/%2B/VERSION",
		file:   "https://example.com/repo/name/%2B/VERSION:dir/name.txt",
		line:   ";l=10",
	}, {
		typ:    "bitbucket-server",
		commit: "https://example.com/repo/name/commits/VERSION",
		file:   "https://example.com/repo/name/dir/name.txt?at=VERSION",
		line:   "#10",
	}, {
		typ:    "bitbucket-cloud",
		commit: "https://example.com/repo/name/commits/VERSION",
		file:   "https://example.com/repo/name/src/VERSION/dir/name.txt",
		line:   "#10",
	}, {
		typ:    "azuredevops",
		commit: "https://example.com/repo/name/commit/VERSION",
		file:   "https://example.com/repo/name?path=/dir/name.txt&version=GCVERSION&_a=contents",
		line:   "&line=10&lineEnd=10&lineStartColumn=1&lineEndColumn=200",
	}, {
		typ:    "gitlab",
		commit: "https://example.com/repo/name/-/commit/VERSION",
		file:   "https://example.com/repo/name/-/blob/VERSION/dir/name.txt",
		line:   "#L10",
	}, {
		typ:    "gitea",
		commit: "https://example.com/repo/name/commit/VERSION",
		file:   "https://example.com/repo/name/src/commit/VERSION/dir/name.txt?display=source",
		line:   "#L10",
	}}

	for _, tc := range cases {
		t.Run(tc.typ, func(t *testing.T) {
			t.Parallel()

			assertOutput := func(templateText string, want string) {
				t.Helper()

				tt, err := index.ParseTemplate(templateText)
				if err != nil {
					t.Fatal(err)
				}

				var sb strings.Builder
				err = tt.Execute(&sb, map[string]any{
					"Version":    version,
					"Path":       path,
					"LineNumber": lineNumber,
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := sb.String(); got != want {
					t.Fatalf("want: %q\ngot:  %q", want, got)
				}
			}

			var repo zoekt.Repository
			u, _ := url.Parse(base)
			err := setTemplates(&repo, u, tc.typ)
			if err != nil {
				t.Fatal(err)
			}
			assertOutput(repo.CommitURLTemplate, tc.commit)
			assertOutput(repo.FileURLTemplate, tc.file)
			assertOutput(repo.LineFragmentTemplate, tc.line)
		})
	}
}

func BenchmarkPrepareNormalBuild(b *testing.B) {
	repoDir := requireBenchGitRepo(b)
	repo, err := plainOpenRepo(repoDir)
	if err != nil {
		b.Fatalf("Failed to open test repository: %v", err)
	}

	opts := Options{
		RepoDir:      repoDir,
		Submodules:   false,
		BranchPrefix: "refs/heads/",
		Branches:     []string{"HEAD"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{
				Name: "test-repo",
				URL:  "https://github.com/example/test-repo",
			},
		},
	}

	b.ReportAllocs()

	repos, branchVersions, err := prepareNormalBuild(opts, repo)
	if err != nil {
		b.Fatalf("prepareNormalBuild failed: %v", err)
	}

	runtime.GC()

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	b.ReportMetric(float64(m.HeapInuse), "heap-used-bytes")
	b.ReportMetric(float64(m.HeapInuse), "heap-allocated-bytes")

	if len(repos) == 0 || len(branchVersions) == 0 {
		b.Fatalf("Unexpected empty results")
	}
}

func TestSetTemplates_RepoID(t *testing.T) {
	t.Parallel()

	// Each case's config is applied in order with git config.
	cases := []struct {
		name    string
		config  []string
		want    uint32
		wantErr bool
	}{
		{name: "valid", config: []string{"zoekt.name", "example.com/repo", "zoekt.repoid", "12345"}, want: 12345},
		{name: "max uint32", config: []string{"zoekt.name", "example.com/repo", "zoekt.repoid", "4294967295"}, want: 4294967295},
		{name: "out of range", config: []string{"zoekt.name", "example.com/repo", "zoekt.repoid", "4294967296"}, wantErr: true},
		{name: "malformed", config: []string{"zoekt.name", "example.com/repo", "zoekt.repoid", "abc"}, wantErr: true},
		{name: "malformed without name or origin", config: []string{"zoekt.repoid", "abc"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			testutil.RunGit(t, dir, "init", "-b", "master")
			for i := 0; i < len(tc.config); i += 2 {
				testutil.RunGit(t, dir, "config", tc.config[i], tc.config[i+1])
			}

			desc := zoekt.Repository{}
			err := setTemplatesFromConfig(&desc, dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("setTemplatesFromConfig error = %v, wantErr %v", err, tc.wantErr)
			}
			if desc.ID != tc.want {
				t.Fatalf("got ID %d, want %d", desc.ID, tc.want)
			}
		})
	}
}

func TestSetTemplates_TenantID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		tenantID string
		want     int
		wantErr  bool
	}{
		{tenantID: "5", want: 5},
		{tenantID: "0", want: 0},
		{tenantID: "-1", wantErr: true},
		{tenantID: "abc", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.tenantID, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			testutil.RunGit(t, dir, "init", "-b", "master")
			testutil.RunGit(t, dir, "config", "zoekt.name", "example.com/repo")
			testutil.RunGit(t, dir, "config", "zoekt.tenantID", tc.tenantID)

			desc := zoekt.Repository{}
			err := setTemplatesFromConfig(&desc, dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("setTemplatesFromConfig error = %v, wantErr %v", err, tc.wantErr)
			}
			if desc.TenantID != tc.want {
				t.Fatalf("got TenantID %d, want %d", desc.TenantID, tc.want)
			}
		})
	}
}

// A bad URL template only affects result links, so the rest of the config must
// still be applied.
func TestSetTemplates_URLErrorKeepsConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "master")
	for _, kv := range [][2]string{
		{"zoekt.web-url", "https://example.com"},
		{"zoekt.web-url-type", "nope"},
		{"zoekt.repoid", "42"},
		{"zoekt.tenantID", "5"},
		{"zoekt.public", "1"},
		{"zoekt.github-stars", "100"},
	} {
		testutil.RunGit(t, dir, "config", kv[0], kv[1])
	}

	desc := zoekt.Repository{}
	if err := setTemplatesFromConfig(&desc, dir); err != nil {
		t.Fatalf("setTemplatesFromConfig: %v", err)
	}
	if desc.ID != 42 || desc.TenantID != 5 || desc.RawConfig["public"] != "1" || desc.Rank == 0 {
		t.Fatalf("config not applied: ID=%d TenantID=%d RawConfig=%v Rank=%d", desc.ID, desc.TenantID, desc.RawConfig, desc.Rank)
	}
}

func TestIndexGitRepo_InvalidRepoID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main", "repo")

	repoDir := filepath.Join(dir, "repo")
	if err := os.WriteFile(filepath.Join(repoDir, "file1.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	testutil.RunGit(t, repoDir, "add", ".")
	testutil.RunGit(t, repoDir, "commit", "-m", "initial commit")
	testutil.RunGit(t, repoDir, "config", "zoekt.repoid", "4294967296")

	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"main"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              dir,
		},
	}

	_, err := IndexGitRepo(opts)
	if err == nil || !strings.Contains(err.Error(), "zoekt.repoid") {
		t.Fatalf("IndexGitRepo error = %v, want an invalid zoekt.repoid error", err)
	}

	shards, err := filepath.Glob(filepath.Join(dir, "*.zoekt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 0 {
		t.Fatalf("expected no shards to be written, got %v", shards)
	}
}

// TestIndexDeltaWithoutOldBlobs checks that a delta build needs only the
// trees of the last indexed commit, so a clone that fetched that commit
// without its blobs still gets a delta build.
func TestIndexDeltaWithoutOldBlobs(t *testing.T) {
	t.Parallel()

	source := t.TempDir()
	testutil.RunGit(t, source, "init", "-b", "main")
	testutil.RunGit(t, source, "config", "uploadpack.allowFilter", "true")
	testutil.RunGit(t, source, "config", "uploadpack.allowAnySHA1InWant", "true")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("kept.txt", "kept")
	write("changed.txt", "old")
	write("deleted.txt", "deleted")
	testutil.RunGit(t, source, "add", "-A")
	testutil.RunGit(t, source, "commit", "-m", "first")
	first := strings.TrimSpace(testutil.RunGit(t, source, "rev-parse", "HEAD"))

	indexDir := t.TempDir()
	opts := func(repoDir string, delta bool) Options {
		buildOptions := index.Options{
			IndexDir:              indexDir,
			RepositoryDescription: zoekt.Repository{Name: "repository"},
			IsDelta:               delta,
		}
		buildOptions.SetDefaults()
		return Options{RepoDir: repoDir, BuildOptions: buildOptions, Branches: []string{"HEAD"}}
	}
	if _, err := IndexGitRepo(opts(filepath.Join(source, ".git"), false)); err != nil {
		t.Fatalf("IndexGitRepo: %v", err)
	}

	write("changed.txt", "new")
	if err := os.Remove(filepath.Join(source, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, source, "add", "-A")
	testutil.RunGit(t, source, "commit", "-m", "second")
	second := strings.TrimSpace(testutil.RunGit(t, source, "rev-parse", "HEAD"))

	// The new commit with its blobs, and the last indexed commit without.
	clone := t.TempDir()
	testutil.RunGit(t, clone, "init", "--bare", "-b", "main")
	testutil.RunGit(t, clone, "fetch", "--depth=1", "file://"+source, second)
	testutil.RunGit(t, clone, "fetch", "--depth=1", "--filter=blob:none", "file://"+source, first)
	testutil.RunGit(t, clone, "update-ref", "refs/heads/main", second)
	check := exec.Command("git", "-C", clone, "cat-file", "-e", strings.TrimSpace(testutil.RunGit(t, source, "rev-parse", first+":deleted.txt")))
	check.Env = append(testutil.GitEnv(), "GIT_NO_LAZY_FETCH=1")
	if out, err := check.CombinedOutput(); err == nil {
		t.Fatalf("the clone has the last indexed commit's blobs, so the test proves nothing: %s", out)
	}

	normalBuildCalled := false
	_, err := indexGitRepo(context.Background(), opts(clone, true), gitIndexConfig{
		prepareNormalBuild: func(options Options, repository *git.Repository) (map[fileKey]BlobLocation, map[string]map[string]plumbing.Hash, error) {
			normalBuildCalled = true
			return prepareNormalBuild(options, repository)
		},
	})
	if err != nil {
		t.Fatalf("IndexGitRepo: %v", err)
	}
	if normalBuildCalled {
		t.Fatal("fell back to a normal build")
	}

	ss, err := search.NewDirectorySearcher(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	result, err := ss.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range result.Files {
		got = append(got, f.FileName+"="+string(f.Content))
	}
	sort.Strings(got)
	if want := []string{"changed.txt=new", "kept.txt=kept"}; !slices.Equal(got, want) {
		t.Fatalf("got documents %q, want %q", got, want)
	}
}

// cancelAfter is a context that reports cancellation once Err was called n
// times, so a test can cancel a build partway through its documents.
type cancelAfter struct {
	context.Context
	n atomic.Int32
}

func (c *cancelAfter) Err() error {
	if c.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestIndexGitRepoContextCanceled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main", "repo")
	repoDir := filepath.Join(dir, "repo")
	for i := range 200 {
		content := fmt.Sprintf("package p\n\nconst file%03d = %d\n", i, i)
		if err := os.WriteFile(filepath.Join(repoDir, fmt.Sprintf("file%03d.go", i)), []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	testutil.RunGit(t, repoDir, "add", ".")
	testutil.RunGit(t, repoDir, "commit", "-m", "many files")

	// A small ShardMax flushes shards before the cancellation, so the
	// build has temporary shards to discard.
	indexDir := t.TempDir()
	ctx := &cancelAfter{Context: context.Background()}
	ctx.n.Store(50)
	opts := Options{
		RepoDir:  repoDir,
		Branches: []string{"main"},
		BuildOptions: index.Options{
			RepositoryDescription: zoekt.Repository{Name: "repo"},
			IndexDir:              indexDir,
			ShardMax:              200,
		},
	}

	_, err := IndexGitRepoContext(ctx, opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got error %v, want context.Canceled", err)
	}

	entries, err := os.ReadDir(indexDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("canceled build left files in the index directory: %v", names)
	}
}

// A folder on one branch can be a file, symlink or submodule on another. A
// delta build that changes a file in the folder must not need a normal build.
func TestIndexDeltaFolderIsNotAFolderOnOtherBranch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		add  func(t *testing.T, repoDir string)
		want []string
	}{{
		name: "file",
		add: func(t *testing.T, repoDir string) {
			if err := os.WriteFile(filepath.Join(repoDir, "docs"), []byte("moved"), 0o644); err != nil {
				t.Fatal(err)
			}
			testutil.RunGit(t, repoDir, "add", "docs")
		},
		want: []string{"docs/a.txt=new [main]", "docs=moved [release]", "kept.txt=kept [main release]"},
	}, {
		name: "symlink",
		add: func(t *testing.T, repoDir string) {
			if err := os.Symlink("kept.txt", filepath.Join(repoDir, "docs")); err != nil {
				t.Fatal(err)
			}
			testutil.RunGit(t, repoDir, "add", "docs")
		},
		want: []string{"docs/a.txt=new [main]", "docs=kept.txt [release]", "kept.txt=kept [main release]"},
	}, {
		name: "submodule",
		add: func(t *testing.T, repoDir string) {
			commit := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", "HEAD"))
			testutil.RunGit(t, repoDir, "update-index", "--add", "--cacheinfo", "160000,"+commit+",docs")
		},
		want: []string{"docs/a.txt=new [main]", "kept.txt=kept [main release]"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repoDir := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(repoDir, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			testutil.RunGit(t, repoDir, "init", "-b", "main")
			write("kept.txt", "kept")
			testutil.RunGit(t, repoDir, "add", "-A")
			testutil.RunGit(t, repoDir, "commit", "-m", "base")
			testutil.RunGit(t, repoDir, "switch", "-c", "release")
			tc.add(t, repoDir)
			testutil.RunGit(t, repoDir, "commit", "-m", "docs is not a folder")
			testutil.RunGit(t, repoDir, "switch", "-f", "main")
			// Git leaves the folder of a submodule behind.
			if err := os.RemoveAll(filepath.Join(repoDir, "docs")); err != nil {
				t.Fatal(err)
			}
			write("docs/a.txt", "old")
			testutil.RunGit(t, repoDir, "add", "-A")
			testutil.RunGit(t, repoDir, "commit", "-m", "docs is a folder")

			indexDir := t.TempDir()
			opts := func(delta bool) Options {
				buildOptions := index.Options{
					IndexDir:              indexDir,
					RepositoryDescription: zoekt.Repository{Name: "repository"},
					IsDelta:               delta,
				}
				buildOptions.SetDefaults()
				return Options{RepoDir: filepath.Join(repoDir, ".git"), BuildOptions: buildOptions, Branches: []string{"main", "release"}}
			}
			if _, err := IndexGitRepo(opts(false)); err != nil {
				t.Fatalf("IndexGitRepo: %v", err)
			}

			write("docs/a.txt", "new")
			testutil.RunGit(t, repoDir, "commit", "-a", "-m", "change")

			normalBuildCalled := false
			if _, err := indexGitRepo(context.Background(), opts(true), gitIndexConfig{
				prepareNormalBuild: func(options Options, repository *git.Repository) (map[fileKey]BlobLocation, map[string]map[string]plumbing.Hash, error) {
					normalBuildCalled = true
					return prepareNormalBuild(options, repository)
				},
			}); err != nil {
				t.Fatalf("IndexGitRepo: %v", err)
			}
			if normalBuildCalled {
				t.Error("fell back to a normal build")
			}

			ss, err := search.NewDirectorySearcher(indexDir)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()
			result, err := ss.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range result.Files {
				got = append(got, fmt.Sprintf("%s=%s %v", f.FileName, f.Content, f.Branches))
			}
			sort.Strings(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got documents %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFindFileEntry(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	testutil.RunGit(t, repoDir, "init", "-b", "main")
	for _, name := range []string{"file", "dir/sub/file", "missing/sub/file"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repoDir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testutil.RunGit(t, repoDir, "add", "-A")
	testutil.RunGit(t, repoDir, "commit", "-m", "files")

	// Drop the tree of one folder, as in a clone that filters out trees.
	id := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", "HEAD:missing/sub"))
	if err := os.Remove(filepath.Join(repoDir, ".git", "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}

	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := getCommit(repo, "", "HEAD", nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		want    bool
		wantErr bool
	}{
		{name: "file", want: true},
		{name: "dir/sub/file", want: true},
		{name: "dir/sub"},
		{name: "other"},
		{name: "other/file"},
		{name: "dir/other/file"},
		{name: "file/a"},
		{name: "file/a/b/c"},
		{name: "dir/sub/file/a/b"},
		{name: "missing/sub/file", wantErr: true},
		{name: "missing/sub/file/a", wantErr: true},
	} {
		entry, err := findFileEntry(tree, tc.name)
		if gotErr := err != nil; gotErr != tc.wantErr {
			t.Errorf("%s: got error %v, want error %t", tc.name, err, tc.wantErr)
		}
		if got := entry != nil; got != tc.want {
			t.Errorf("%s: got entry %v, want entry %t", tc.name, entry, tc.want)
		}
	}
}

// A delta build must not index paths that the repository's ignore file
// excludes. A normal build skips them, so a later change to such a file must
// not make it searchable.
func TestIndexDeltaHonorsIgnoreFile(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	indexDir := t.TempDir()
	testutil.RunGit(t, repoDir, "init", "-b", "main")

	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) {
		t.Helper()
		testutil.RunGit(t, repoDir, "add", "-A")
		testutil.RunGit(t, repoDir, "commit", "-m", msg)
	}

	write(ignore.IgnoreFile, "vendor/\n")
	write("main.go", "package main // first\n")
	write("vendor/lib/lib.go", "package lib // vendoredcode one\n")
	commit("initial")

	build := func(isDelta bool) {
		t.Helper()
		opts := Options{
			RepoDir:  filepath.Join(repoDir, ".git"),
			Branches: []string{"HEAD"},
			BuildOptions: index.Options{
				IndexDir:              indexDir,
				RepositoryDescription: zoekt.Repository{Name: "repo"},
				IsDelta:               isDelta,
				DisableCTags:          true,
			},
		}
		var deltaFailed bool
		_, err := indexGitRepo(context.Background(), opts, gitIndexConfig{
			prepareDeltaBuild: func(o Options, r *git.Repository) (map[fileKey]BlobLocation, map[string]map[string]plumbing.Hash, []string, error) {
				repos, versions, changed, err := prepareDeltaBuild(o, r)
				deltaFailed = err != nil
				return repos, versions, changed, err
			},
		})
		if err != nil {
			t.Fatalf("indexGitRepo(delta=%t): %v", isDelta, err)
		}
		if deltaFailed {
			t.Fatal("delta build unexpectedly fell back to a normal build")
		}
	}

	searchNames := func(pattern string) []string {
		t.Helper()
		ss, err := search.NewDirectorySearcher(indexDir)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		res, err := ss.Search(context.Background(), &query.Substring{Pattern: pattern}, &zoekt.SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range res.Files {
			names = append(names, f.FileName)
		}
		return names
	}

	build(false)
	if got := searchNames("vendoredcode"); len(got) != 0 {
		t.Fatalf("normal build: ignored files are searchable: %v", got)
	}

	write("main.go", "package main // second\n")
	write("vendor/lib/lib.go", "package lib // vendoredcode two\n")
	write("vendor/lib/new.go", "package lib // vendoredcode new\n")
	commit("update vendored code")

	build(true)
	if got := searchNames("second"); len(got) != 1 {
		t.Fatalf("delta build: want main.go to be updated, got %v", got)
	}
	if got := searchNames("vendoredcode"); len(got) != 0 {
		t.Errorf("delta build: files excluded by %s are searchable: %v", ignore.IgnoreFile, got)
	}
}

// A branch whose name consists of hex digits, such as a ticket number, must be
// indexed at the branch tip, as git resolves it, even if the name is also the
// prefix of another commit's ID.
func TestIndexGitRepo_HexBranchName(t *testing.T) {
	repoDir := t.TempDir()
	testutil.RunGit(t, repoDir, "init", "-b", "main")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		testutil.RunGit(t, repoDir, "add", "-A")
		testutil.RunGit(t, repoDir, "commit", "-m", content)
	}
	write("old content")
	old := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", "HEAD"))
	write("new content")
	tip := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", "HEAD"))

	branch := old[:4]
	testutil.RunGit(t, repoDir, "branch", branch, tip)
	if got := strings.TrimSpace(testutil.RunGit(t, repoDir, "rev-parse", branch)); got != tip {
		t.Fatalf("git rev-parse %s = %s, want branch tip %s", branch, got, tip)
	}

	// ZOEKT_DISABLE_CATFILE_BATCH=true resolves the branch with go-git.
	for _, disableGitBinary := range []string{"false", "true"} {
		t.Run("ZOEKT_DISABLE_CATFILE_BATCH="+disableGitBinary, func(t *testing.T) {
			t.Setenv("ZOEKT_DISABLE_CATFILE_BATCH", disableGitBinary)
			indexDir := t.TempDir()
			opts := Options{
				RepoDir:      filepath.Join(repoDir, ".git"),
				BranchPrefix: "refs/heads/",
				Branches:     []string{branch},
				BuildOptions: index.Options{
					IndexDir:              indexDir,
					RepositoryDescription: zoekt.Repository{Name: "repo"},
					DisableCTags:          true,
				},
			}
			if _, err := IndexGitRepo(opts); err != nil {
				t.Fatal(err)
			}

			ss, err := search.NewDirectorySearcher(indexDir)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()
			res, err := ss.Search(context.Background(), &query.Const{Value: true}, &zoekt.SearchOptions{Whole: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Files) != 1 || string(res.Files[0].Content) != "new content" {
				var got []string
				for _, f := range res.Files {
					got = append(got, string(f.Content))
				}
				t.Errorf("branch %q: indexed content %q, want the branch tip's %q", branch, got, "new content")
			}

			repo, _, ok, err := opts.BuildOptions.FindRepositoryMetadata()
			if err != nil || !ok {
				t.Fatalf("FindRepositoryMetadata: ok=%t, err=%v", ok, err)
			}
			if got := repo.Branches; len(got) != 1 || got[0].Version != tip {
				t.Errorf("branch %q: indexed version %v, want %s (not %s)", branch, got, tip, old)
			}
		})
	}
}

// Branches resolve in the indexed repository even when the environment
// points git at another one, such as when zoekt runs from a git hook.
func TestGetCommitIgnoresInheritedGitDir(t *testing.T) {
	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-b", "main")
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "indexed")
	want := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD"))

	other := t.TempDir()
	testutil.RunGit(t, other, "init", "-b", "main")
	testutil.RunGit(t, other, "commit", "--allow-empty", "-m", "other")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := getCommit(repo, "refs/heads/", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := commit.Hash.String(); got != want {
		t.Errorf("getCommit resolved main to %s, want %s from the indexed repository", got, want)
	}
}

// TestIndexGitRepo_GitEnv checks that Options.GitEnv reaches the git processes
// that read blobs: in a partial clone missing a file's blob, git fetches it
// from the promisor remote by default, and skips it with GIT_NO_LAZY_FETCH=1.
func TestIndexGitRepo_GitEnv(t *testing.T) {
	repoDir, _ := createTestRepo(t)
	testutil.RunGit(t, repoDir, "config", "uploadpack.allowFilter", "true")

	for _, tc := range []struct {
		name        string
		env         []string
		wantIndexed bool
	}{
		{name: "lazy fetch", wantIndexed: true},
		{name: "no lazy fetch", env: []string{"GIT_NO_LAZY_FETCH=1"}, wantIndexed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// large.bin is 64 KiB, so the clone lacks its blob.
			clone := filepath.Join(t.TempDir(), "clone.git")
			testutil.RunGit(t, filepath.Dir(clone), "clone", "--bare", "--filter=blob:limit=1k", "file://"+repoDir, clone)

			indexDir := t.TempDir()
			opts := Options{
				RepoDir:  clone,
				Branches: []string{"main"},
				GitEnv:   tc.env,
				BuildOptions: index.Options{
					RepositoryDescription: zoekt.Repository{Name: "repo"},
					IndexDir:              indexDir,
				},
			}
			if _, err := IndexGitRepo(opts); err != nil {
				t.Fatalf("IndexGitRepo: %v", err)
			}

			searcher, err := search.NewDirectorySearcher(indexDir)
			if err != nil {
				t.Fatalf("NewDirectorySearcher: %v", err)
			}
			defer searcher.Close()
			res, err := searcher.Search(context.Background(), &query.Substring{Pattern: "0123456789abcdef", Content: true}, &zoekt.SearchOptions{})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if got := len(res.Files) == 1; got != tc.wantIndexed {
				t.Fatalf("large.bin content indexed = %v, want %v", got, tc.wantIndexed)
			}
		})
	}
}

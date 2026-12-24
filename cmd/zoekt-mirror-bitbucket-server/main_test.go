package main

import (
	"encoding/json"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	bitbucketv1 "github.com/gfleury/go-bitbucket-v1"

	"github.com/sourcegraph/zoekt/gitindex"
)

func TestCloneURLWithCredentials(t *testing.T) {
	cases := []struct {
		name string
		href string
		want string
	}{
		{
			name: "username in link",
			href: "https://alice@bitbucket.example.com/scm/proj/repo.git",
			want: "https://alice:secret@bitbucket.example.com/scm/proj/repo.git",
		},
		{
			name: "no username in link (HTTP access token auth)",
			href: "https://bitbucket.example.com/scm/proj/repo.git",
			want: "https://alice:secret@bitbucket.example.com/scm/proj/repo.git",
		},
		{
			name: "no username in link, non-default port",
			href: "http://bitbucket.example.com:7990/scm/proj/repo.git",
			want: "http://alice:secret@bitbucket.example.com:7990/scm/proj/repo.git",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cloneURLWithCredentials(tc.href, "alice", "secret"); got != tc.want {
				t.Errorf("cloneURLWithCredentials(%q) = %q, want %q", tc.href, got, tc.want)
			}
		})
	}
}

func TestDeleteStaleRepos(t *testing.T) {
	// The server lists a single repo, AAA/one.
	var repo bitbucketv1.Repository
	if err := json.Unmarshal([]byte(`{
		"slug": "one",
		"project": {"key": "AAA"},
		"links": {"self": [{"href": "https://bitbucket.example.com/projects/AAA/repos/one/browse"}]}
	}`), &repo); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		project string
		want    []string
	}{{
		name:    "all projects",
		project: "",
		want:    []string{"bitbucket.example.com/AAA/one.git"},
	}, {
		name:    "single project keeps clones of other projects",
		project: "AAA",
		want:    []string{"bitbucket.example.com/AAA/one.git", "bitbucket.example.com/BBB/three.git"},
	}, {
		name:    "project key is case-insensitive",
		project: "aaa",
		want:    []string{"bitbucket.example.com/AAA/one.git", "bitbucket.example.com/BBB/three.git"},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			for _, name := range []string{"AAA/one", "AAA/gone", "BBB/three"} {
				dir := filepath.Join(dest, "bitbucket.example.com", name+".git")
				if out, err := exec.Command("git", "init", "--bare", dir).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v\n%s", err, out)
				}
			}

			filter, err := gitindex.NewFilter("", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := deleteStaleRepos(dest, filter, []bitbucketv1.Repository{repo}, tc.project); err != nil {
				t.Fatal(err)
			}

			got, err := gitindex.ListRepos(dest, &url.URL{Host: "bitbucket.example.com"})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

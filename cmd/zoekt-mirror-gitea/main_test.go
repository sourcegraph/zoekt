package main

import (
	"testing"

	"code.gitea.io/sdk/gitea"
)

func TestRepoConfigPublic(t *testing.T) {
	cases := []struct {
		name     string
		private  bool
		internal bool
		owner    *gitea.User
		want     string
	}{
		{name: "public", want: "1"},
		{name: "private", private: true, want: "0"},
		{name: "internal", internal: true, want: "0"},
		{name: "public owner", owner: &gitea.User{Visibility: gitea.VisibleTypePublic}, want: "1"},
		{name: "limited owner", owner: &gitea.User{Visibility: gitea.VisibleTypeLimited}, want: "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &gitea.Repository{
				FullName: "org/repo",
				HTMLURL:  "https://gitea.example.com/org/repo",
				Private:  tc.private,
				Internal: tc.internal,
				Owner:    tc.owner,
			}
			if got := repoConfig("gitea.example.com", r)["zoekt.public"]; got != tc.want {
				t.Errorf("zoekt.public = %q, want %q", got, tc.want)
			}
		})
	}
}

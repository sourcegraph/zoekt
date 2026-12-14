package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListRepos(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "me@example.com" || pass != "tok" {
			t.Errorf("basic auth = %q %q %v", user, pass, ok)
		}
		if got := r.URL.Query().Get("q"); got != `project.key="PRJ"` {
			t.Errorf("q = %q", got)
		}
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `{"values": [{"slug": "c", "full_name": "ws/c"}]}`)
			return
		}
		fmt.Fprintf(w, `{"values": [{"slug": "a", "full_name": "ws/a", "links": {"clone": [
			{"name": "https", "href": "https://me@bitbucket.org/ws/a.git"},
			{"name": "ssh", "href": "git@bitbucket.org:ws/a.git"}]}},
			{"slug": "b", "full_name": "ws/b"}],
			"next": "%s/repositories/ws?page=2&q=project.key%%3D%%22PRJ%%22"}`, srv.URL)
	}))
	defer srv.Close()

	repos, err := listRepos(srv.Client(), srv.URL, "ws", "PRJ", "me@example.com", "tok")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range repos {
		names = append(names, r.FullName)
	}
	if fmt.Sprint(names) != "[ws/a ws/b ws/c]" {
		t.Errorf("repos = %v, want [ws/a ws/b ws/c]", names)
	}
	if got := httpsCloneURL(repos[0]); got != "https://bitbucket.org/ws/a.git" {
		t.Errorf("clone url = %q, want it without the user name", got)
	}
}

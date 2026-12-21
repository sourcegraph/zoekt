// Command zoekt-mirror-bitbucket-cloud fetches all repos of a Bitbucket Cloud
// workspace and clones them. To list private repos, put "<email> <API token>"
// in a file and point --credentials to it. Cloning private repos uses your git
// credential setup, so the token never ends up in a repo's git config.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sourcegraph/zoekt/gitindex"
)

type repo struct {
	Slug     string `json:"slug"`
	FullName string `json:"full_name"`
	Links    struct {
		HTML struct {
			Href string `json:"href"`
		} `json:"html"`
		Clone []struct {
			Name string `json:"name"`
			Href string `json:"href"`
		} `json:"clone"`
	} `json:"links"`
}

func main() {
	dest := flag.String("dest", "", "destination directory")
	apiURL := flag.String("api", "https://api.bitbucket.org/2.0", "Bitbucket Cloud API url")
	workspace := flag.String("workspace", "", "workspace to mirror")
	project := flag.String("project", "", "only mirror repos in this project (project key)")
	credentialsFile := flag.String("credentials", "", "file holding \"<email> <API token>\", needed to list private repos")
	deleteRepos := flag.Bool("delete", false, "delete missing repos")
	namePattern := flag.String("name", "", "only clone repos whose name matches the given regexp.")
	excludePattern := flag.String("exclude", "", "don't mirror repos whose names match this regexp.")
	flag.Parse()

	if *dest == "" {
		log.Fatal("must set --dest")
	}
	if *workspace == "" {
		log.Fatal("must set --workspace")
	}

	var user, token string
	if *credentialsFile != "" {
		content, err := os.ReadFile(*credentialsFile)
		if err != nil {
			log.Fatal(err)
		}
		fields := strings.Fields(string(content))
		if len(fields) != 2 {
			log.Fatalf("%s: want \"<email> <API token>\"", *credentialsFile)
		}
		user, token = fields[0], fields[1]
	}

	client := &http.Client{Timeout: time.Minute}
	repos, err := listRepos(client, *apiURL, *workspace, *project, user, token)
	if err != nil {
		log.Fatal(err)
	}

	filter, err := gitindex.NewFilter(*namePattern, *excludePattern)
	if err != nil {
		log.Fatal(err)
	}
	trimmed := repos[:0]
	for _, r := range repos {
		if filter.Include(r.Slug) {
			trimmed = append(trimmed, r)
		}
	}
	repos = trimmed

	if err := cloneRepos(*dest, repos); err != nil {
		log.Fatalf("cloneRepos: %v", err)
	}

	if *deleteRepos {
		u := &url.URL{Host: "bitbucket.org", Path: *workspace}
		names := map[string]struct{}{}
		for _, r := range repos {
			names[filepath.Join("bitbucket.org", r.FullName+".git")] = struct{}{}
		}
		if err := gitindex.DeleteRepos(*dest, u, names, filter); err != nil {
			log.Fatalf("deleteRepos: %v", err)
		}
	}
}

// listRepos returns every repo in the workspace (or one of its projects),
// following the API's "next" links.
func listRepos(client *http.Client, apiURL, workspace, project, user, token string) ([]repo, error) {
	q := url.Values{"pagelen": {"100"}}
	if project != "" {
		q.Set("q", fmt.Sprintf("project.key=%q", project))
	}
	next := apiURL + "/repositories/" + url.PathEscape(workspace) + "?" + q.Encode()

	var all []repo
	for next != "" {
		req, err := http.NewRequest("GET", next, nil)
		if err != nil {
			return nil, err
		}
		if user != "" {
			req.SetBasicAuth(user, token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var page struct {
			Values []repo `json:"values"`
			Next   string `json:"next"`
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("GET %s: %s", req.URL.Redacted(), resp.Status)
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, page.Values...)
		next = page.Next
	}
	return all, nil
}

func cloneRepos(destDir string, repos []repo) error {
	for _, r := range repos {
		cloneURL := httpsCloneURL(r)
		if cloneURL == "" {
			continue
		}
		config := map[string]string{
			"zoekt.web-url-type": "bitbucket-cloud",
			"zoekt.web-url":      r.Links.HTML.Href,
			"zoekt.name":         filepath.Join("bitbucket.org", r.FullName),
		}
		dest, err := gitindex.CloneRepo(filepath.Join(destDir, "bitbucket.org"), r.FullName, cloneURL, config)
		if err != nil {
			return err
		}
		if dest != "" {
			fmt.Println(dest)
		}
	}
	return nil
}

// httpsCloneURL returns the repo's https clone url without the user name
// Bitbucket puts in it for authenticated requests.
func httpsCloneURL(r repo) string {
	for _, c := range r.Links.Clone {
		if c.Name != "https" {
			continue
		}
		u, err := url.Parse(c.Href)
		if err != nil {
			return ""
		}
		u.User = nil
		return u.String()
	}
	return ""
}

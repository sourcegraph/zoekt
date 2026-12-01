// Copyright 2016 Google Inc. All rights reserved.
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

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestExecuteMirrorGitLabMembership(t *testing.T) {
	binDir := t.TempDir()
	// The stub echoes its argv; executeMirror forwards stdout lines to pendingRepos.
	if err := os.WriteFile(filepath.Join(binDir, "zoekt-mirror-gitlab"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{
			name:   "false",
			config: `[{"GitLabURL":"https://gitlab.example.com"}]`,
			want:   false,
		},
		{
			name:   "true",
			config: `[{"GitLabURL":"https://gitlab.example.com","Membership":true}]`,
			want:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(configPath, []byte(tc.config), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := readConfigURL(configPath)
			if err != nil {
				t.Fatal(err)
			}

			pendingRepos := make(chan string)
			go func() {
				executeMirror(cfg, "repos", pendingRepos)
				close(pendingRepos)
			}()

			var got []string
			for arg := range pendingRepos {
				got = append(got, arg)
			}
			if membership := slices.Contains(got, "-membership"); membership != tc.want {
				t.Errorf("membership flag = %v, want %v", membership, tc.want)
			}
		})
	}
}

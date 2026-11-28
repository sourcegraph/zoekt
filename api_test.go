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

package zoekt // import "github.com/sourcegraph/zoekt"

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/grafana/regexp"
)

/*
BenchmarkMinimalRepoListEncodings/slice-8								570		2145665 ns/op		 753790 bytes		 3981 B/op				0 allocs/op
BenchmarkMinimalRepoListEncodings/map-8									360		3337522 ns/op		 740778 bytes	 377777 B/op		13002 allocs/op
*/
func BenchmarkMinimalRepoListEncodings(b *testing.B) {
	size := uint32(13000) // 2021-06-24 rough estimate of number of repos on a replica.

	type Slice struct {
		ID            uint32
		HasSymbols    bool
		Branches      []RepositoryBranch
		IndexTimeUnix int64
	}

	branches := []RepositoryBranch{{Name: "HEAD", Version: strings.Repeat("a", 40)}}
	mapData := make(map[uint32]*MinimalRepoListEntry, size)
	sliceData := make([]Slice, 0, size)
	indexTime := time.Now().Unix()

	for id := uint32(1); id <= size; id++ {
		mapData[id] = &MinimalRepoListEntry{
			HasSymbols:    true,
			Branches:      branches,
			IndexTimeUnix: indexTime,
		}
		sliceData = append(sliceData, Slice{
			ID:            id,
			HasSymbols:    true,
			Branches:      branches,
			IndexTimeUnix: indexTime,
		})
	}

	b.Run("slice", benchmarkEncoding(sliceData))

	b.Run("map", benchmarkEncoding(mapData))
}

func benchmarkEncoding(data any) func(*testing.B) {
	return func(b *testing.B) {
		b.Helper()

		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		err := enc.Encode(data)
		if err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		b.ReportMetric(float64(buf.Len()), "bytes")
		for i := 0; i < b.N; i++ {
			_ = enc.Encode(data)
			buf.Reset()
		}
	}
}

func TestSizeBytesSearchResult(t *testing.T) {
	sr := SearchResult{
		Stats:    Stats{},    // 137 bytes
		Progress: Progress{}, // 16 bytes
		Files: []FileMatch{{ // 24 bytes + 460 bytes
			Score:       0,   // 8 bytes
			Debug:       "",  // 16 bytes
			FileName:    "",  // 16 bytes
			Repository:  "",  // 16 bytes
			Branches:    nil, // 24 bytes
			LineMatches: nil, // 24 bytes
			ChunkMatches: []ChunkMatch{{ // 24 bytes + 208 bytes (see TestSizeByteChunkMatches)
				Content:      []byte("foo"),
				ContentStart: Location{},
				FileName:     false,
				Ranges:       []Range{{}},
				SymbolInfo:   []*Symbol{{}},
				Score:        0,
				DebugScore:   "",
			}},
			RepositoryID:       0,   // 4 bytes
			RepositoryPriority: 0,   // 8 bytes
			Content:            nil, // 24 bytes
			Checksum:           nil, // 24 bytes
			Language:           "",  // 16 bytes
			SubRepositoryName:  "",  // 16 bytes
			SubRepositoryPath:  "",  // 16 bytes
			Version:            "",  // 16 bytes
		}},
		RepoURLs:      nil, // 48 bytes
		LineFragments: nil, // 48 bytes
	}

	var wantBytes uint64 = 733
	if sr.SizeBytes() != wantBytes {
		t.Fatalf("want %d, got %d", wantBytes, sr.SizeBytes())
	}
}

func TestSizeBytesChunkMatches(t *testing.T) {
	cm := ChunkMatch{
		Content:      []byte("foo"), // 24 + 3 bytes
		ContentStart: Location{},    // 12 bytes
		FileName:     false,         // 1 byte
		Ranges:       []Range{{}},   // 24 bytes (slice header) + 24 bytes (content)
		SymbolInfo:   []*Symbol{{}}, // 24 bytes (slice header) + 4 * 16 bytes (string header) + 8 bytes (pointer)
		Score:        0,             // 8 byte
		DebugScore:   "",            // 16 bytes (string header)
	}

	var wantBytes uint64 = 208
	if cm.sizeBytes() != wantBytes {
		t.Fatalf("want %d, got %d", wantBytes, cm.sizeBytes())
	}
}

func TestMatchSize(t *testing.T) {
	cases := []struct {
		v    any
		size int
	}{{
		v:    FileMatch{},
		size: 256,
	}, {
		v:    ChunkMatch{},
		size: 120,
	}}
	for _, c := range cases {
		got := reflect.TypeOf(c.v).Size()
		if int(got) != c.size {
			t.Errorf(`sizeof struct %T has changed from %d to %d.
These are match structs that occur a lot in memory, so we optimize size.
When changing, please ensure there isn't unnecessary padding via the
tool fieldalignment then update this test.`, c.v, c.size, got)
		}
	}
}

func TestSearchOptions_String(t *testing.T) {
	// To make sure we don't forget to update the string implementation we use
	// reflection to generate a SearchOptions with every field being non
	// default. We then check that the field name is present in the output.
	opts := SearchOptions{}
	var fieldNames []string
	rv := reflect.ValueOf(&opts).Elem()
	for i := range rv.NumField() {
		f := rv.Field(i)
		name := rv.Type().Field(i).Name
		fieldNames = append(fieldNames, name)
		switch f.Kind() {
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int, reflect.Int8:
			f.SetInt(1)
		case reflect.Int64:
			f.SetInt(1)
		case reflect.Float64:
			f.SetFloat(1)
		default:
			t.Fatalf("add support for %s field (%s)", f.Kind(), name)
		}
	}

	s := opts.String()
	for _, name := range fieldNames {
		found, err := regexp.MatchString("\\b"+regexp.QuoteMeta(name)+"\\b", s)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Errorf("could not find field %q in string output of SearchOptions:\n%s", name, s)
		}
	}

	webDefaults := SearchOptions{
		MaxWallTime: 10 * time.Second,
	}
	webDefaults.SetDefaults()

	// Now we hand craft a few corner and common cases
	cases := []struct {
		Opts SearchOptions
		Want string
	}{{
		// Empty
		Opts: SearchOptions{},
		Want: "zoekt.SearchOptions{ }",
	}, {
		// healthz options
		Opts: SearchOptions{ShardMaxMatchCount: 1, TotalMaxMatchCount: 1, MaxDocDisplayCount: 1},
		Want: "zoekt.SearchOptions{ ShardMaxMatchCount=1 TotalMaxMatchCount=1 MaxDocDisplayCount=1 }",
	}, {
		// zoekt-webserver defaults
		Opts: webDefaults,
		Want: "zoekt.SearchOptions{ ShardMaxMatchCount=100000 TotalMaxMatchCount=1000000 MaxWallTime=10s }",
	}}

	for _, tc := range cases {
		got := tc.Opts.String()
		if got != tc.Want {
			t.Errorf("unexpected String for %#v:\ngot:  %s\nwant: %s", tc.Opts, got, tc.Want)
		}
	}
}

func TestRepositoryMergeMutable(t *testing.T) {
	a := Repository{
		ID:   0,
		Name: "name",
		Branches: []RepositoryBranch{
			{
				Name:    "branchName",
				Version: "branchVersion",
			},
		},
		RawConfig:            nil,
		URL:                  "url",
		CommitURLTemplate:    "commitUrlTemplate",
		FileURLTemplate:      "fileUrlTemplate",
		LineFragmentTemplate: "lineFragmentTemplate",
	}

	t.Run("different ID", func(t *testing.T) {
		b := a
		b.ID = 1
		mutated, err := a.MergeMutable(&b)
		if err == nil {
			t.Fatalf("want err, got mutated=%t", mutated)
		}
	})
	t.Run("different Name", func(t *testing.T) {
		b := a
		b.Name = "otherName"
		mutated, err := a.MergeMutable(&b)
		if err == nil {
			t.Fatalf("want err, got mutated=%t", mutated)
		}
	})
	t.Run("different Branches", func(t *testing.T) {
		b := a
		b.Branches = []RepositoryBranch{
			{
				Name:    "otherBranchName",
				Version: "branchVersion",
			},
		}
		mutated, err := a.MergeMutable(&b)
		if err == nil {
			t.Fatalf("want err, got mutated=%t", mutated)
		}
	})
	t.Run("different RawConfig", func(t *testing.T) {
		b := a
		b.RawConfig = map[string]string{"foo": "bar"}
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if !reflect.DeepEqual(a.RawConfig, b.RawConfig) {
			t.Fatalf("got different RawConfig, %v vs %v", a.RawConfig, b.RawConfig)
		}
	})
	t.Run("different URL", func(t *testing.T) {
		b := a
		b.URL = "otherURL"
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if a.URL != b.URL {
			t.Fatalf("got different URL, %s vs %s", a.URL, b.URL)
		}
	})
	t.Run("different CommitURLTemplate", func(t *testing.T) {
		b := a
		b.CommitURLTemplate = "otherCommitUrlTemplate"
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if a.CommitURLTemplate != b.CommitURLTemplate {
			t.Fatalf("got different CommitURLTemplate, %s vs %s", a.CommitURLTemplate, b.CommitURLTemplate)
		}
	})
	t.Run("different FileURLTemplate", func(t *testing.T) {
		b := a
		b.FileURLTemplate = "otherFileUrlTemplate"
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if a.FileURLTemplate != b.FileURLTemplate {
			t.Fatalf("got different FileURLTemplate, %s vs %s", a.FileURLTemplate, b.FileURLTemplate)
		}
	})
	t.Run("different LineFragmentTemplate", func(t *testing.T) {
		b := a
		b.LineFragmentTemplate = "otherLineFragmentTemplate"
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if a.LineFragmentTemplate != b.LineFragmentTemplate {
			t.Fatalf("got different LineFragmentTemplate, %s vs %s", a.LineFragmentTemplate, b.LineFragmentTemplate)
		}
	})
	t.Run("all same", func(t *testing.T) {
		b := a
		mutated, err := a.MergeMutable(&b)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if mutated {
			t.Fatalf("want mutated=false, got true")
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("got different Repository, %v vs %v", a, b)
		}
	})
	t.Run("removed RawConfig key", func(t *testing.T) {
		// Unsetting a zoekt.* git config key such as zoekt.topics has to
		// update the index instead of keeping the old value.
		r := Repository{Name: "name", RawConfig: map[string]string{"public": "1", "topics": "go,search"}}
		x := Repository{Name: "name", RawConfig: map[string]string{"public": "1"}}
		mutated, err := r.MergeMutable(&x)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if !mutated {
			t.Fatalf("want mutated=true, got false")
		}
		if want := map[string]string{"public": "1"}; !reflect.DeepEqual(r.RawConfig, want) {
			t.Fatalf("got RawConfig %v, want %v", r.RawConfig, want)
		}
	})
	t.Run("RawConfig name and id are not compared", func(t *testing.T) {
		// The Sourcegraph indexserver writes zoekt.name to git config but
		// leaves it out of the RawConfig it compares against.
		r := Repository{Name: "name", RawConfig: map[string]string{"name": "name", "id": "1", "public": "1"}}
		x := Repository{Name: "name", RawConfig: map[string]string{"public": "1"}}
		mutated, err := r.MergeMutable(&x)
		if err != nil {
			t.Fatalf("got err %v", err)
		}
		if mutated {
			t.Fatalf("want mutated=false, got true")
		}
		if want := map[string]string{"name": "name", "id": "1", "public": "1"}; !reflect.DeepEqual(r.RawConfig, want) {
			t.Fatalf("got RawConfig %v, want %v", r.RawConfig, want)
		}
	})
}

func TestRepositoryHasTopic(t *testing.T) {
	r := Repository{RawConfig: map[string]string{"topics": "go,Code-Search, grpc ,,"}}
	for topic, want := range map[string]bool{
		"go":          true,
		"GO":          true,
		"code-search": true,
		"grpc":        true,
		"":            false,
		"search":      false,
		"go,grpc":     false,
	} {
		if got := r.HasTopic(topic); got != want {
			t.Errorf("HasTopic(%q) = %t, want %t", topic, got, want)
		}
	}

	var none Repository
	for _, topic := range []string{"go", ""} {
		if none.HasTopic(topic) {
			t.Errorf("repository without topics: HasTopic(%q) = true", topic)
		}
	}
}

func TestMonthsSince1970(t *testing.T) {
	tests := []struct {
		name     string
		input    time.Time
		expected uint16
	}{
		{"Before 1970", time.Date(1950, 12, 31, 0, 0, 0, 0, time.UTC), 0},
		{"Unix 0", time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), 0},
		{"Feb 1970", time.Date(1970, 2, 1, 0, 0, 0, 0, time.UTC), 1},
		{"Year 1989", time.Date(1989, 12, 13, 0, 0, 0, 0, time.UTC), 239},
		{"Sep 2024", time.Date(2024, 9, 20, 0, 0, 0, 0, time.UTC), 656},
		{"Oct 2024", time.Date(2024, 10, 20, 0, 0, 0, 0, time.UTC), 657},
		{"Apr 7431", time.Date(7431, 4, 1, 0, 0, 0, 0, time.UTC), 65535},
		{"9999", time.Date(9999, 0, 0, 0, 0, 0, 0, time.UTC), 65535},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := monthsSince1970(tt.input)
			if result != tt.expected {
				t.Errorf("expected %d, got %d", tt.expected, result)
			}
		})
	}
}

// TestRepositoryUnmarshalJSONStackOverflowFix tests that the UnmarshalJSON method
// for Repository doesn't cause a stack overflow due to infinite recursion.
// This test creates a scenario that would trigger the bug where the type alias
// was incorrectly defined as a pointer type, causing recursive calls during
// JSON unmarshaling of nested SubRepoMap structures.
func TestRepositoryUnmarshalJSONStackOverflowFix(t *testing.T) {
	// Create a JSON with nested SubRepoMap containing Repository objects
	// This specifically tests the recursive scenario that causes stack overflow
	jsonData := `{
		"id": 12345,
		"name": "test-repo",
		"url": "https://example.com/test-repo",
		"branches": [
			{
				"name": "main",
				"version": "abc123"
			}
		],
		"rawconfig": {
			"repoid": "12345"
		},
		"subrepomap": {
			"submodule1": {
				"id": 11111,
				"name": "submodule1",
				"url": "https://example.com/submodule1",
				"rawconfig": {
					"repoid": "11111"
				},
				"subrepomap": {
					"nested-submodule": {
						"id": 33333,
						"name": "nested-submodule",
						"rawconfig": {
							"repoid": "33333"
						}
					}
				}
			},
			"submodule2": {
				"id": 22222,
				"name": "submodule2",
				"rawconfig": {
					"repoid": "22222"
				}
			}
		}
	}`

	// Attempt to unmarshal the JSON data into a Repository struct
	// This would previously cause a stack overflow due to incorrect type alias
	var repo Repository
	err := json.Unmarshal([]byte(jsonData), &repo)

	// Verify that unmarshaling succeeds without stack overflow
	if err != nil {
		t.Fatalf("Failed to unmarshal Repository JSON: %v", err)
	}

	// Basic verification
	if repo.ID != 12345 {
		t.Errorf("Expected ID 12345, got %d", repo.ID)
	}

	if repo.Name != "test-repo" {
		t.Errorf("Expected Name 'test-repo', got '%s'", repo.Name)
	}

	// Verify nested SubRepoMap handling doesn't cause stack overflow
	if repo.SubRepoMap == nil {
		t.Fatalf("Expected SubRepoMap to be non-nil")
	}

	if len(repo.SubRepoMap) != 2 {
		t.Fatalf("Expected 2 subrepos in SubRepoMap, got %d", len(repo.SubRepoMap))
	}

	// Verify nested repository unmarshaling worked correctly
	submodule1, exists := repo.SubRepoMap["submodule1"]
	if !exists {
		t.Fatalf("Expected submodule1 to exist in SubRepoMap")
	}

	if submodule1.ID != 11111 {
		t.Errorf("Expected submodule1 ID 11111, got %d", submodule1.ID)
	}

	// Verify deeply nested SubRepoMap works
	if submodule1.SubRepoMap == nil {
		t.Fatalf("Expected submodule1 SubRepoMap to be non-nil")
	}

	nestedSubmodule, exists := submodule1.SubRepoMap["nested-submodule"]
	if !exists {
		t.Fatalf("Expected nested-submodule to exist")
	}

	if nestedSubmodule.ID != 33333 {
		t.Errorf("Expected nested-submodule ID 33333, got %d", nestedSubmodule.ID)
	}
}

func TestParseRepoID(t *testing.T) {
	cases := []struct {
		in      string
		want    uint32
		wantErr bool
	}{
		{in: "1", want: 1},
		{in: "0", want: 0},
		{in: "4294967295", want: math.MaxUint32},
		{in: "", wantErr: true},
		{in: "4294967296", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "12abc", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseRepoID(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseRepoID(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ParseRepoID(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// The JSON ID and TenantID are authoritative. RawConfig only fills them in for
// old shards that lack them, and invalid values there are ignored.
func TestRepositoryUnmarshalJSON_RawConfigIDs(t *testing.T) {
	type testCase struct {
		name         string
		data         string
		wantID       uint32
		wantTenantID int
	}
	cases := []testCase{{
		name:         "legacy shard without fields",
		data:         `{"name":"r","rawconfig":{"repoid":"12","tenantID":"3"}}`,
		wantID:       12,
		wantTenantID: 3,
	}, {
		name:         "fields win over raw config",
		data:         `{"name":"r","ID":7,"TenantID":5,"rawconfig":{"repoid":"12","tenantID":"3"}}`,
		wantID:       7,
		wantTenantID: 5,
	}}
	for _, v := range []string{"4294967296", "abc", ""} {
		cases = append(cases, testCase{
			name:         "invalid raw config " + v,
			data:         `{"name":"r","ID":7,"TenantID":5,"rawconfig":{"repoid":"` + v + `","tenantID":"` + v + `"}}`,
			wantID:       7,
			wantTenantID: 5,
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var repo Repository
			if err := json.Unmarshal([]byte(tc.data), &repo); err != nil {
				t.Fatal(err)
			}
			if repo.ID != tc.wantID || repo.TenantID != tc.wantTenantID {
				t.Fatalf("got ID %d TenantID %d, want %d %d", repo.ID, repo.TenantID, tc.wantID, tc.wantTenantID)
			}
		})
	}
}

// zoekt-sourcegraph-indexserver sets both "priority" and "latestCommitDate".
// The commit date ranks the repository, but its priority still orders shards
// and is reported with its results.
func TestRepositoryUnmarshalJSON_Priority(t *testing.T) {
	date := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		rawConfig    map[string]string
		wantPriority float64
		wantRank     uint16
	}{{
		name:         "priority",
		rawConfig:    map[string]string{"priority": "5000"},
		wantPriority: 5000,
		wantRank:     math.MaxUint16 / 2,
	}, {
		name:         "priority and latestCommitDate",
		rawConfig:    map[string]string{"priority": "5000", "latestCommitDate": "1"},
		wantPriority: 5000,
		wantRank:     monthsSince1970(date),
	}, {
		name:         "latestCommitDate",
		rawConfig:    map[string]string{"latestCommitDate": "1"},
		wantPriority: 0,
		wantRank:     monthsSince1970(date),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(&Repository{Name: "r", LatestCommitDate: date, RawConfig: tc.rawConfig})
			if err != nil {
				t.Fatal(err)
			}
			var repo Repository
			if err := json.Unmarshal(data, &repo); err != nil {
				t.Fatal(err)
			}
			if repo.GetPriority() != tc.wantPriority || repo.Rank != tc.wantRank {
				t.Fatalf("got priority %v rank %d, want %v %d", repo.GetPriority(), repo.Rank, tc.wantPriority, tc.wantRank)
			}
		})
	}
}

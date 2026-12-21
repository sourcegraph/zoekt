package index

import (
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
)

func TestNewBuilderValidatesShardRepository(t *testing.T) {
	for _, tc := range []struct {
		name    string
		repo    zoekt.Repository
		wantErr string
	}{
		{name: "invalid template", repo: zoekt.Repository{Name: "repo", FileURLTemplate: "{{"}, wantErr: "template:"},
		{name: "too many branches", repo: zoekt.Repository{Name: "repo", Branches: make([]zoekt.RepositoryBranch, 65)}, wantErr: "too many branches"},
		{name: "maximum branches", repo: zoekt.Repository{Name: "repo", Branches: make([]zoekt.RepositoryBranch, 64)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilder(Options{IndexDir: t.TempDir(), DisableCTags: true, RepositoryDescription: tc.repo})
			if tc.wantErr == "" {
				if err != nil || b == nil {
					t.Fatalf("NewBuilder() = %v, %v; want valid builder", b, err)
				}
				return
			}
			if b != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewBuilder() = %v, %v; want error containing %q", b, err, tc.wantErr)
			}
		})
	}
}

func BenchmarkBuilderStart(b *testing.B) {
	for _, build := range []bool{false, true} {
		name := "constructor"
		if build {
			name = "single-file"
		}
		b.Run(name, func(b *testing.B) {
			opts := Options{IndexDir: b.TempDir(), DisableCTags: true, RepositoryDescription: zoekt.Repository{Name: "repo"}}
			b.ReportAllocs()
			for b.Loop() {
				builder, err := NewBuilder(opts)
				if err != nil {
					b.Fatal(err)
				}
				if !build {
					continue
				}
				if err := builder.AddFile("main.go", []byte("package main\n")); err != nil {
					b.Fatal(err)
				}
				if err := builder.Finish(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// keys is the keys of repos, in order.
func keys(repos []RepoSummary) []string {
	out := make([]string, len(repos))
	for i, s := range repos {
		out[i] = s.Key()
	}
	return out
}

// A listing is read a page at a time, forwards and backwards, in the order
// of the whole listing, with a model before the dataset of the same name.
func TestRepoPages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	shared := file(t, r, "a.bin", "shared content")
	for _, key := range []string{"acme/a", "acme/b", "datasets/acme/b", "datasets/acme/c", "acme/d", "datasets/acme/e"} {
		if _, err := r.Commit(ctx, CommitInput{Repo: key, Branch: "main", Files: []File{shared}}); err != nil {
			t.Fatal(err)
		}
	}
	all := []string{"acme/a", "acme/b", "datasets/acme/b", "datasets/acme/c", "acme/d", "datasets/acme/e"}

	tests := []struct {
		name string
		q    RepoQuery
		want []string
		more bool
	}{
		{"everything, on one page", RepoQuery{}, all, false},
		{"the first page", RepoQuery{Limit: 2}, all[:2], true},
		{"after a model, its dataset comes next", RepoQuery{After: "acme/b", Limit: 2}, all[2:4], true},
		{"after a dataset, the next name", RepoQuery{After: "datasets/acme/b", Limit: 2}, all[3:5], true},
		{"the last page", RepoQuery{After: "acme/d", Limit: 2}, all[5:], false},
		{"after the end", RepoQuery{After: "datasets/acme/e", Limit: 2}, []string{}, false},
		{"after a repository that is not there", RepoQuery{After: "acme/bb", Limit: 10}, all[3:], false},
		{"before a dataset, the model of its name", RepoQuery{Before: "datasets/acme/c", Limit: 2}, all[1:3], true},
		{"before a model, the dataset before it", RepoQuery{Before: "acme/d", Limit: 3}, all[1:4], true},
		{"before, to the beginning", RepoQuery{Before: "datasets/acme/b", Limit: 5}, all[:2], false},
		{"models only", RepoQuery{Type: TypeModel, Limit: 2}, []string{"acme/a", "acme/b"}, true},
		{"models only, after a dataset's name", RepoQuery{Type: TypeModel, After: "datasets/acme/b"}, []string{"acme/d"}, false},
		{"datasets only", RepoQuery{Type: TypeDataset, After: "datasets/acme/b", Limit: 1}, []string{"datasets/acme/c"}, true},
		{"datasets only, before a model's name", RepoQuery{Type: TypeDataset, Before: "acme/d"}, []string{"datasets/acme/b", "datasets/acme/c"}, false},
		{"a limit over the most is the most", RepoQuery{Limit: MaxRepoPage + 1}, all, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page, err := r.ListRepoPage(ctx, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if got := keys(page.Repos); !slices.Equal(got, tc.want) || page.More != tc.more {
				t.Fatalf("page = %v, more %v; want %v, more %v", got, page.More, tc.want, tc.more)
			}
		})
	}

	// Each page has the totals the whole listing has.
	whole, err := r.ListRepos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(whole); !slices.Equal(got, all) {
		t.Fatalf("ListRepos = %v, want %v", got, all)
	}
	for _, s := range whole {
		if s.Revisions != 1 || s.StoredBytes != int64(len("shared content")) {
			t.Errorf("%s: %d revisions, %d bytes", s.Key(), s.Revisions, s.StoredBytes)
		}
	}
}

// ListRepos reads every page, however many there are.
func TestListReposReadsEveryPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	n := MaxRepoPage + 3
	for i := range n {
		if _, err := r.CreateRepo(ctx, fmt.Sprintf("acme/m%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	all, err := r.ListRepos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n || all[0].Name != "acme/m00000" || all[n-1].Name != fmt.Sprintf("acme/m%05d", n-1) {
		t.Fatalf("listed %d repositories, want %d", len(all), n)
	}
	first, err := r.ListRepoPage(ctx, RepoQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Repos) != MaxRepoPage || !first.More {
		t.Fatalf("the first page has %d repositories, more %v", len(first.Repos), first.More)
	}
}

// A page costs in proportion to the page: every table the statement reads
// is searched through an index, never scanned whole.
func TestRepoPageUsesTheIndexes(t *testing.T) {
	t.Parallel()
	r := open(t)
	for _, q := range []RepoQuery{
		{},
		{Type: TypeModel},
		{Type: TypeDataset, After: "datasets/acme/x", Limit: 10},
		{After: "acme/x"},
		{Before: "datasets/acme/x", Limit: 10},
	} {
		plan := queryPlan(t, r, q)
		for _, step := range plan {
			for _, table := range []string{"repos", "commits", "files", "blobs"} {
				// The tables are scanned under their names or their aliases.
				for _, name := range []string{table, aliases[table]} {
					if name != "" && (step == "SCAN "+name || strings.HasPrefix(step, "SCAN "+name+" ")) {
						t.Errorf("%+v: the plan scans %s whole: %q\n%s", q, table, step, strings.Join(plan, "\n"))
					}
				}
			}
		}
	}
}

// queryPlan is the steps of SQLite's plan for the statement of q.
func queryPlan(t *testing.T, r *Registry, q RepoQuery) []string {
	t.Helper()
	query, args, _ := repoPageQuery(q)
	rows, err := r.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// aliases are the names the listing's statement gives the tables.
var aliases = map[string]string{"commits": "c", "files": "f", "blobs": "b"}

// HasRevisions tells an empty repository from one with revisions, and one
// repository's revisions are not another's, even of the same name.
func TestHasRevisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	for _, key := range []string{"acme/empty", "datasets/acme/model"} {
		if _, err := r.CreateRepo(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{file(t, r, "a", "a")}}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		key  string
		want bool
	}{
		{"acme/empty", false},
		{"acme/model", true},
		{"datasets/acme/model", false},
	}
	for _, tc := range tests {
		repo, err := r.GetRepo(ctx, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.HasRevisions(ctx, repo); err != nil || got != tc.want {
			t.Errorf("%s: HasRevisions = %v, %v; want %v", tc.key, got, err, tc.want)
		}
	}
}

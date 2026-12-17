// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/blob"
)

// buildVersion4 writes a database in the layout v0.5.0 writes (schema
// version 4): what buildVersion3 writes, plus the follow list with the
// mirrored model on it.
func buildVersion4(t *testing.T, dir string) {
	t.Helper()
	buildVersion3(t, dir)
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "registry.db"))+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{
		followsSchema,
		"PRAGMA user_version = 4",
		"INSERT INTO follows (repo_id, branch, all_refs, created_at) VALUES (2, 'main', 0, '2026-11-01T00:00:00.000000000Z')",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("building the version 4 database: %s: %v", stmt, err)
		}
	}
}

// A data directory written by v0.5.0 (schema version 4) opens and keeps
// everything it holds; its revisions name no upstream of their own, and the
// repository's upstream still says where they came from. A revision
// recorded after the upgrade keeps the upstream it was taken from.
func TestUpgradeFromSchemaVersion4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	buildVersion4(t, dir)

	r, err := Open(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("open a version 4 data directory: %v", err)
	}
	defer func() { _ = r.Close() }()
	var v int
	if err := r.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("schema version = %d (%v), want %d", v, err, schemaVersion)
	}
	checkVersion3Contents(t, r)
	if list, err := r.Follows(ctx); err != nil || len(list) != 1 || list[0].Key() != "hub/mirrored" {
		t.Fatalf("follow list after the upgrade: %+v, %v", list, err)
	}
	old, err := r.Resolve(ctx, "hub/mirrored", upstreamSHA)
	if err != nil || old.Upstream != "" || old.Source != SourceMirror {
		t.Fatalf("a revision recorded before the upgrade: %+v, %v", old, err)
	}
	repo, err := r.GetRepo(ctx, "hub/mirrored")
	if err != nil || repo.Upstream != "https://hub.example" {
		t.Fatalf("the repository's upstream after the upgrade: %+v, %v", repo, err)
	}

	// A revision recorded now keeps where it came from, read back by every
	// way a revision is read.
	const second = "https://second.example"
	content, err := r.PutBlob(ctx, strings.NewReader("from the second upstream"), blob.Expect{Size: -1})
	if err != nil {
		t.Fatal(err)
	}
	const sha = "2222222222222222222222222222222222222222"
	if _, err := r.Commit(ctx, CommitInput{Repo: "hub/mirrored", SHA: sha, Source: SourceMirror, Upstream: second,
		Files: []File{{Path: "b.txt", SHA256: content.SHA256}}}); err != nil {
		t.Fatal(err)
	}
	const lazy = "3333333333333333333333333333333333333333"
	if _, err := r.CommitLazy(ctx, LazyInput{Repo: "hub/mirrored", SHA: lazy, Upstream: second, OnlyFromUpstream: true,
		Files: []File{{Path: "c.txt", Size: 3, GitOID: "30d74d258442c7c65512eafab474568dd706c430"}}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sha, lazy} {
		c, err := r.Resolve(ctx, "hub/mirrored", id)
		if err != nil || c.Upstream != second {
			t.Fatalf("revision %s: upstream %q, %v; want %s", id, c.Upstream, err, second)
		}
	}
	list, err := r.Commits(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range list {
		got[c.SHA] = c.Upstream
	}
	if got[sha] != second || got[lazy] != second || got[upstreamSHA] != "" {
		t.Fatalf("revisions' upstreams as listed: %v", got)
	}
}

// An upgrade from version 4 that is interrupted leaves the database at
// version 4, and the next start upgrades it.
func TestInterruptedUpgradeFromSchemaVersion4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	buildVersion4(t, dir)

	stop := errors.New("the process died")
	if r, err := openWithHook(context.Background(), dir, nil, func(v int) error {
		if v == 5 {
			return stop
		}
		return nil
	}); !errors.Is(err, stop) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("open with the upgrade interrupted: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "registry.db"))+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var v, columns int
	err = raw.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT COUNT(*) FROM pragma_table_info('commits') WHERE name = 'upstream')`).Scan(&v, &columns)
	_ = raw.Close()
	if err != nil || v != 4 || columns != 0 {
		t.Fatalf("after the interrupted upgrade: version %d, %d upstream columns (%v); want the version 4 database untouched", v, columns, err)
	}
	r, err := Open(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("open after the interrupted upgrade: %v", err)
	}
	defer func() { _ = r.Close() }()
	checkVersion3Contents(t, r)
}

// An upgrade whose context is cancelled part-way (the server is told to
// stop while it migrates) is abandoned as a failed one is: the database
// stays at version 4, and the next start upgrades it.
func TestCancelledUpgradeFromSchemaVersion4(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	buildVersion4(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, err := openWithHook(ctx, dir, nil, func(v int) error {
		if v == 5 {
			cancel() // the last step has run, and nothing is committed yet
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		if r != nil {
			_ = r.Close()
		}
		t.Fatalf("open with its context cancelled during the upgrade: %v, want it abandoned", err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "registry.db"))+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var v, columns int
	err = raw.QueryRowContext(context.Background(), `SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT COUNT(*) FROM pragma_table_info('commits') WHERE name = 'upstream')`).Scan(&v, &columns)
	_ = raw.Close()
	if err != nil || v != 4 || columns != 0 {
		t.Fatalf("after the cancelled upgrade: version %d, %d upstream columns (%v); want the version 4 database untouched", v, columns, err)
	}
	r, err = Open(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("open after the cancelled upgrade: %v", err)
	}
	defer func() { _ = r.Close() }()
	checkVersion3Contents(t, r)
}

// Versions before this one recorded an upstream's address as configured,
// with any password in it, in the repository, the revision and its
// message. Revisions are never rewritten, so every read masks it.
func TestUpstreamPasswordsRecordedEarlierAreMaskedOnRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	const (
		raw    = "https://svc:s3cr3t@hub.internal"
		masked = "https://svc:xxxxx@hub.internal"
		mirSHA = "4444444444444444444444444444444444444444"
		lazSHA = "5555555555555555555555555555555555555555"
	)
	content, err := r.PutBlob(ctx, strings.NewReader("mirrored"), blob.Expect{Size: -1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(ctx, CommitInput{Repo: "hub/mirrored", SHA: mirSHA, Source: SourceMirror, Upstream: raw,
		Message: "Mirrored from " + raw, Branch: "main", Files: []File{{Path: "a.txt", SHA256: content.SHA256}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitLazy(ctx, LazyInput{Repo: "hub/lazy", SHA: lazSHA, Branch: "main", Upstream: raw,
		Message: "Mirrored from " + raw,
		Files:   []File{{Path: "c.txt", Size: 3, GitOID: "30d74d258442c7c65512eafab474568dd706c430"}}}); err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"hub/mirrored", "hub/lazy"} {
		repo, err := r.GetRepo(ctx, key)
		if err != nil || repo.Upstream != masked {
			t.Fatalf("%s: the repository's upstream is %q, %v", key, repo.Upstream, err)
		}
		c, err := r.Resolve(ctx, key, "main")
		if err != nil || c.Upstream != masked || c.Message != "Mirrored from "+masked {
			t.Fatalf("%s: the revision says %q, %q, %v", key, c.Upstream, c.Message, err)
		}
		list, err := r.Commits(ctx, repo)
		if err != nil || len(list) != 1 || list[0].Upstream != masked || list[0].Message != "Mirrored from "+masked {
			t.Fatalf("%s: the revisions listed: %+v, %v", key, list, err)
		}
	}
	repos, err := r.ListRepos(ctx)
	if err != nil || len(repos) != 2 {
		t.Fatalf("list: %+v, %v", repos, err)
	}
	for _, s := range repos {
		if s.Upstream != masked {
			t.Fatalf("%s is listed with upstream %q", s.Name, s.Upstream)
		}
	}
}

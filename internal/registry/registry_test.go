// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/blob"
)

func open(t *testing.T) *Registry {
	t.Helper()
	r, err := Open(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func put(t *testing.T, r *Registry, content string) blob.Info {
	t.Helper()
	info, err := r.PutBlob(context.Background(), strings.NewReader(content), blob.Expect{Size: -1})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func file(t *testing.T, r *Registry, path, content string) File {
	t.Helper()
	return File{Path: path, SHA256: put(t, r, content).SHA256, LFS: true}
}

func TestCommitAndResolve(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)

	first, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Tags: []string{"v1"},
		Files: []File{file(t, r, "config.json", "{}"), file(t, r, "weights/model.bin", "AAAA")}})
	if err != nil {
		t.Fatal(err)
	}
	if !IsSHA(first.SHA) {
		t.Fatalf("revision id %q is not 40 hex characters", first.SHA)
	}

	second, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main",
		Files: []File{file(t, r, "config.json", `{"v":2}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if second.SHA == first.SHA || second.Parent != first.SHA {
		t.Fatalf("second revision = %+v, want a new id with parent %s", second, first.SHA)
	}

	tests := []struct {
		rev      string
		wantSHA  string
		wantPath []string
	}{
		{"main", second.SHA, []string{"config.json"}},
		{"v1", first.SHA, []string{"config.json", "weights/model.bin"}},
		{first.SHA, first.SHA, []string{"config.json", "weights/model.bin"}},
	}
	for _, tc := range tests {
		c, err := r.Resolve(ctx, "acme/model", tc.rev)
		if err != nil {
			t.Fatalf("resolve %s: %v", tc.rev, err)
		}
		if c.SHA != tc.wantSHA {
			t.Errorf("resolve %s = %s, want %s", tc.rev, c.SHA, tc.wantSHA)
		}
		files, err := r.Files(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, f := range files {
			paths = append(paths, f.Path)
		}
		if strings.Join(paths, ",") != strings.Join(tc.wantPath, ",") {
			t.Errorf("files at %s = %v, want %v", tc.rev, paths, tc.wantPath)
		}
	}

	// The old revision still serves its original bytes after main moved on.
	old, _ := r.Resolve(ctx, "acme/model", first.SHA)
	f, err := r.File(ctx, old, "config.json")
	if err != nil {
		t.Fatal(err)
	}
	rc, _, err := r.OpenBlob(ctx, f.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "{}" {
		t.Fatalf("old revision content = %q", got)
	}
}

func TestCommitRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	base, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Tags: []string{"v1"},
		Files: []File{file(t, r, "a.txt", "a")}})
	if err != nil {
		t.Fatal(err)
	}
	changed := []File{file(t, r, "a.txt", "changed")}

	tests := []struct {
		name string
		in   CommitInput
		want error
	}{
		{"tag cannot move", CommitInput{Repo: "acme/model", Branch: "main", Tags: []string{"v1"}, Files: changed}, ErrConflict},
		{"tag cannot be used as a branch", CommitInput{Repo: "acme/model", Branch: "v1", Files: changed}, ErrConflict},
		{"file must be uploaded first", CommitInput{Repo: "acme/model", Branch: "main",
			Files: []File{{Path: "x", SHA256: strings.Repeat("0", 64)}}}, ErrBlobMissing},
		{"empty revision", CommitInput{Repo: "acme/model", Branch: "main"}, ErrInvalid},
		{"duplicate path", CommitInput{Repo: "acme/model", Branch: "main", Files: append(changed, changed...)}, ErrInvalid},
		{"path escapes", CommitInput{Repo: "acme/model", Branch: "main",
			Files: []File{{Path: "../x", SHA256: changed[0].SHA256}}}, ErrInvalid},
		{"file and directory share a name", CommitInput{Repo: "acme/model", Branch: "main",
			Files: []File{{Path: "a", SHA256: changed[0].SHA256}, {Path: "a/b", SHA256: changed[0].SHA256}}}, ErrInvalid},
		{"repository needs a namespace", CommitInput{Repo: "model", Branch: "main", Files: changed}, ErrInvalid},
		{"reserved namespace", CommitInput{Repo: "api/model", Branch: "main", Files: changed}, ErrInvalid},
		{"branch that looks like a revision id", CommitInput{Repo: "acme/model", Branch: strings.Repeat("a", 40), Files: changed}, ErrInvalid},
		{"fixed id reused for different content", CommitInput{Repo: "acme/model", SHA: base.SHA, Files: changed}, ErrConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Commit(ctx, tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}

	// None of the rejected commits may have changed anything.
	c, err := r.Resolve(ctx, "acme/model", "main")
	if err != nil || c.SHA != base.SHA {
		t.Fatalf("main = %s (%v), want unchanged %s", c.SHA, err, base.SHA)
	}
}

func TestValidatePath(t *testing.T) {
	t.Parallel()
	good := []string{"config.json", "tokenizer/vocab.txt", "weights (final).bin", "模型/权重.bin", "a b/c~d", strings.Repeat("p", 1024)}
	for _, p := range good {
		if err := ValidatePath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	bad := map[string]string{
		"empty":                  "",
		"too long":               strings.Repeat("p", 1025),
		"backslash":              `dir\file`,
		"parent directory":       "../x",
		"current directory":      "a/./b",
		"empty segment":          "a//b",
		"leading slash":          "/a",
		"trailing slash":         "a/",
		"NUL":                    "a\x00b",
		"escape sequence":        "ok\x1b[2J\x1b[Hfake listing",
		"newline":                "a\nb",
		"carriage return":        "a\rb",
		"tab":                    "a\tb",
		"backspace":              "a\bb",
		"bell, the lowest":       "\x07",
		"unit separator, 0x1f":   "a\x1fb",
		"delete, 0x7f":           "a\x7fb",
		"control char in subdir": "dir\x1b/file",
	}
	for name, p := range bad {
		if err := ValidatePath(p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s (%q): got %v, want ErrInvalid", name, p, err)
		}
	}
}

func TestValidateRefName(t *testing.T) {
	t.Parallel()
	good := []string{"main", "v1.0", "release/2026-12", "feature_x", "分支", strings.Repeat("r", maxRefName)}
	for _, name := range good {
		if err := ValidateRefName(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	bad := map[string]string{
		"empty":                 "",
		"too long":              strings.Repeat("r", maxRefName+1),
		"a revision id":         strings.Repeat("a", 40),
		"space":                 "a b",
		"double dot":            "a..b",
		"escape sequence":       "main\x1b]8;;https://example.invalid\x07",
		"NUL":                   "a\x00b",
		"backspace":             "a\bb",
		"bell, the lowest":      "\x07",
		"unit separator, 0x1f":  "a\x1fb",
		"delete, 0x7f":          "a\x7fb",
		"newline":               "a\nb",
		"control char in a dir": "release\x1b/x",
	}
	for name, ref := range bad {
		if err := ValidateRefName(ref); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s (%q): got %v, want ErrInvalid", name, ref, err)
		}
	}
}

func TestTokenNamesRefuseControlCharacters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	for _, name := range []string{"ci\x1b[2J", "a\x00b", "a\x7fb", "a\tb"} {
		if _, err := r.CreateToken(ctx, name, RoleRead); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", name, err)
		}
	}
	if _, err := r.CreateToken(ctx, "ci runner é", RoleRead); err != nil {
		t.Errorf("an ordinary name: %v", err)
	}
}

// The control-character rule for ref and token names applies to what is
// recorded from then on. A ref or a token recorded before it must still be
// listed, resolved, used and removed.
func TestRefsAndTokensWithNamesNowRefusedStayUsable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	const odd = "main\x1b[31m" // accepted before the rule
	if err := ValidateRefName(odd); err == nil {
		t.Fatal("the name is supposed to be one that is refused today")
	}
	first, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{file(t, r, "a.txt", "a")}})
	if err != nil {
		t.Fatal(err)
	}
	// Record both the way an older version would have.
	if _, err := r.db.ExecContext(ctx, "INSERT INTO refs (repo_id, name, kind, sha, updated_at) VALUES (?, ?, ?, ?, ?)",
		first.RepoID, odd, KindBranch, first.SHA, "2026-01-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	const secret = "md_an-old-token-of-enough-length"
	if _, err := r.db.ExecContext(ctx, "INSERT INTO tokens (name, hash, role, created_at) VALUES (?, ?, ?, ?)",
		odd, hashToken(secret), RoleRead, "2026-01-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}

	if c, err := r.Resolve(ctx, "acme/model", odd); err != nil || c.SHA != first.SHA {
		t.Fatalf("resolve the old ref: %+v, %v", c, err)
	}
	repo, err := r.GetRepo(ctx, "acme/model")
	if err != nil {
		t.Fatal(err)
	}
	refs, err := r.Refs(ctx, repo)
	if err != nil || !slices.ContainsFunc(refs, func(x Ref) bool { return x.Name == odd }) {
		t.Fatalf("refs = %+v, %v", refs, err)
	}
	if tok, ok, err := r.Authenticate(ctx, secret); err != nil || !ok || tok.Name != odd {
		t.Fatalf("authenticate with the old token: %+v, %v, %v", tok, ok, err)
	}
	tokens, err := r.ListTokens(ctx)
	if err != nil || !slices.ContainsFunc(tokens, func(x Token) bool { return x.Name == odd }) {
		t.Fatalf("tokens = %+v, %v", tokens, err)
	}
	if err := r.RevokeToken(ctx, odd); err != nil {
		t.Fatalf("revoke the old token: %v", err)
	}
	// Recording a ref of that name anew is what the rule refuses.
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: odd, Merge: true, Files: []File{file(t, r, "b.txt", "b")}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("committing to the old ref: got %v, want ErrInvalid", err)
	}
	if _, err := r.DeleteRepo(ctx, "acme/model"); err != nil {
		t.Fatal(err)
	}
}

// A path rule added later applies to what is written from then on. A
// revision recorded before it, with a path the rule would refuse, must
// still be listed, served, built on and deleted.
func TestRevisionsWithPathsNowRefusedStayReadable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	const odd = "notes\x1b[31m.txt" // accepted by v0.3.0
	if err := ValidatePath(odd); err == nil {
		t.Fatal("the path is supposed to be one that is refused today")
	}
	first, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{file(t, r, "a.txt", "a")}})
	if err != nil {
		t.Fatal(err)
	}
	// Put the file there the way an older version would have.
	info := put(t, r, "odd")
	if _, err := r.db.ExecContext(ctx, "INSERT INTO files (commit_id, path, size, sha256, git_oid, lfs) VALUES (?, ?, ?, ?, ?, 1)",
		first.ID, odd, info.Size, info.SHA256, info.GitOID); err != nil {
		t.Fatal(err)
	}

	c, err := r.Resolve(ctx, "acme/model", "main")
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.Files(ctx, c)
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %+v, %v", files, err)
	}
	if f, err := r.File(ctx, c, odd); err != nil || f.SHA256 != info.SHA256 {
		t.Fatalf("file = %+v, %v", f, err)
	}
	// A commit that adds to the branch carries the old path along.
	second, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true, Files: []File{file(t, r, "b.txt", "b")}})
	if err != nil {
		t.Fatalf("building on the revision: %v", err)
	}
	if files, _ := r.Files(ctx, second); len(files) != 3 {
		t.Fatalf("%d files after a merge commit, want 3", len(files))
	}
	// And it can be removed by name.
	third, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true, Delete: []string{odd},
		Files: []File{file(t, r, "c.txt", "c")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.File(ctx, third, odd); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("after deleting it: %v", err)
	}
	// Recording it anew is what the rule refuses.
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true,
		Files: []File{{Path: odd, SHA256: info.SHA256}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("recording the path again: got %v, want ErrInvalid", err)
	}
	if _, err := r.DeleteRepo(ctx, "acme/model"); err != nil {
		t.Fatal(err)
	}
}

func TestIdenticalPushIsNotANewRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	in := CommitInput{Repo: "acme/model", Branch: "main", Files: []File{file(t, r, "a.txt", "a")}}
	first, err := r.Commit(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.Commit(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if again.SHA != first.SHA {
		t.Fatalf("re-pushing identical content created revision %s", again.SHA)
	}
}

func TestMergeOverlaysOnBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main",
		Files: []File{file(t, r, "a.txt", "a"), file(t, r, "b.txt", "b")}}); err != nil {
		t.Fatal(err)
	}
	c, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true,
		Files: []File{file(t, r, "b.txt", "B2"), file(t, r, "c.txt", "c")}})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := r.Files(ctx, c)
	if len(files) != 3 {
		t.Fatalf("merged revision has %d files, want 3", len(files))
	}
}

func TestDeleteRepoFreesOnlyUnsharedBlobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	shared := file(t, r, "shared.bin", "shared")
	only := file(t, r, "only.bin", "only in one")
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/one", Branch: "main", Files: []File{shared, only}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/two", Branch: "main", Files: []File{shared}}); err != nil {
		t.Fatal(err)
	}
	st, _ := r.Stats(ctx)
	if st.Blobs != 2 || st.LogicalBytes <= st.StoredBytes {
		t.Fatalf("stats before delete = %+v, want 2 blobs with deduplication", st)
	}

	res, err := r.DeleteRepo(ctx, "acme/one")
	if err != nil {
		t.Fatal(err)
	}
	if res.Blobs != 1 || res.Bytes != int64(len("only in one")) {
		t.Fatalf("delete freed %+v, want exactly the unshared blob", res)
	}
	if _, _, err := r.OpenBlob(ctx, only.SHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("unshared blob still on disk: %v", err)
	}
	if rc, _, err := r.OpenBlob(ctx, shared.SHA256); err != nil {
		t.Fatalf("shared blob was removed: %v", err)
	} else {
		_ = rc.Close()
	}
	if _, err := r.Resolve(ctx, "acme/one", "main"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("deleted repo still resolves: %v", err)
	}
	if _, err := r.Resolve(ctx, "acme/two", "main"); err != nil {
		t.Fatalf("other repo broken by delete: %v", err)
	}
}

func TestGCKeepsReferencedAndRecentBlobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	kept := file(t, r, "kept.bin", "kept")
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{kept}}); err != nil {
		t.Fatal(err)
	}
	orphan := put(t, r, "uploaded but never committed")

	// Too young to collect: its commit may still be on the way.
	if res, err := r.GC(ctx, time.Hour); err != nil || res.Blobs != 0 {
		t.Fatalf("gc with grace = %+v, %v; want nothing removed", res, err)
	}
	res, err := r.GC(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Blobs != 1 {
		t.Fatalf("gc removed %d blobs, want 1", res.Blobs)
	}
	if _, ok, _ := r.StatBlob(ctx, orphan.SHA256); ok {
		t.Fatal("orphan blob survived gc")
	}
	if _, ok, _ := r.StatBlob(ctx, kept.SHA256); !ok {
		t.Fatal("gc removed a referenced blob")
	}
}

func TestTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	secret, err := r.CreateToken(ctx, "ci", RoleWrite)
	if err != nil {
		t.Fatal(err)
	}
	if tok, ok, _ := r.Authenticate(ctx, secret); !ok || tok.Name != "ci" || tok.Role != RoleWrite {
		t.Fatalf("authenticate = %+v, %v", tok, ok)
	}
	for _, bad := range []string{"", "md_wrong", secret + "x"} {
		if _, ok, _ := r.Authenticate(ctx, bad); ok {
			t.Errorf("token %q was accepted", bad)
		}
	}
	if _, err := r.CreateToken(ctx, "ci", RoleRead); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := r.CreateToken(ctx, "x", "root"); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown role: %v", err)
	}
	if err := r.RevokeToken(ctx, "ci"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := r.Authenticate(ctx, secret); ok {
		t.Fatal("revoked token still works")
	}
	if err := r.RevokeToken(ctx, "ci"); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("revoking twice: %v", err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Open(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := r.PutBlob(ctx, strings.NewReader("persist me"), blob.Expect{Size: -1})
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{{Path: "f", SHA256: info.SHA256}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	r2, err := Open(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	got, err := r2.Resolve(ctx, "acme/model", "main")
	if err != nil || got.SHA != c.SHA {
		t.Fatalf("after reopen main = %s (%v), want %s", got.SHA, err, c.SHA)
	}
	rc, _, err := r2.OpenBlob(ctx, info.SHA256)
	if err != nil {
		t.Fatalf("blob missing after reopen: %v", err)
	}
	_ = rc.Close()
}

func TestDeleteAndParentCheckInMergeCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	base, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Files: []File{
		file(t, r, "keep.txt", "keep"), file(t, r, "drop.txt", "drop"),
		file(t, r, "dir/a.bin", "a"), file(t, r, "dir/sub/b.bin", "b"), file(t, r, "dirx/c.bin", "c"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	next, err := r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true, ExpectParent: base.SHA,
		Delete: []string{"drop.txt", "dir/", "never-existed.txt"},
		Files:  []File{file(t, r, "new.txt", "new")}})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := r.Files(ctx, next)
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	// "dir/" removes the directory and everything under it, and nothing
	// that merely starts with the same letters.
	if got := strings.Join(paths, ","); got != "dirx/c.bin,keep.txt,new.txt" {
		t.Fatalf("files after delete = %s", got)
	}

	// The branch moved, so a commit made against the old revision is refused.
	_, err = r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true, ExpectParent: base.SHA,
		Files: []File{file(t, r, "late.txt", "late")}})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale parent: got %v, want ErrConflict", err)
	}
	if c, _ := r.Resolve(ctx, "acme/model", "main"); c.SHA != next.SHA {
		t.Fatal("a refused commit moved the branch")
	}
	// Deleting every file leaves nothing to record.
	_, err = r.Commit(ctx, CommitInput{Repo: "acme/model", Branch: "main", Merge: true,
		Delete: []string{"dirx/", "keep.txt", "new.txt"}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty result: got %v, want ErrInvalid", err)
	}
}

// A blob is found by git blob id only once a mirrored revision uses it.
func TestFindMirroredBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	info := put(t, r, "a small file kept in git upstream")
	found := func() bool {
		got, ok, err := r.FindMirroredBlob(ctx, info.GitOID, info.Size)
		if err != nil {
			t.Fatal(err)
		}
		if ok && got.SHA256 != info.SHA256 {
			t.Fatalf("found %s, want %s", got.SHA256, info.SHA256)
		}
		return ok
	}
	if found() {
		t.Fatal("found a blob that nothing references")
	}
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/pushed", Branch: "main", Files: []File{{Path: "f", SHA256: info.SHA256}}}); err != nil {
		t.Fatal(err)
	}
	if found() {
		t.Fatal("found a blob that only a pushed revision references")
	}
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/mirrored", SHA: strings.Repeat("a", 40), Source: SourceMirror,
		Upstream: "https://hub.example", Files: []File{{Path: "f", SHA256: info.SHA256}}}); err != nil {
		t.Fatal(err)
	}
	if !found() {
		t.Fatal("did not find a blob a mirrored revision references")
	}
	if _, ok, _ := r.FindMirroredBlob(ctx, info.GitOID, info.Size+1); ok {
		t.Fatal("found a blob of another size")
	}
}

func TestCreateRepoAndBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)

	created, err := r.CreateRepo(ctx, "acme/empty")
	if err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	if created, err := r.CreateRepo(ctx, "acme/empty"); err != nil || created {
		t.Fatalf("second create = %v, %v; want it to report the repository already existed", created, err)
	}
	if _, err := r.CreateRepo(ctx, "no-namespace"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	// An empty repository exists but has no revision to resolve.
	if _, err := r.Resolve(ctx, "acme/empty", "main"); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("resolve on an empty repository: %v, want ErrRevisionNotFound", err)
	}
	if err := r.CreateBranch(ctx, "acme/empty", "dev", "main"); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("branch from nothing: %v", err)
	}

	c, err := r.Commit(ctx, CommitInput{Repo: "acme/empty", Branch: "main", Files: []File{file(t, r, "a.txt", "a")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(ctx, "acme/empty", "dev", "main"); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(ctx, "acme/empty", "dev"); err != nil || got.SHA != c.SHA {
		t.Fatalf("dev = %s (%v), want %s", got.SHA, err, c.SHA)
	}
	if err := r.CreateBranch(ctx, "acme/empty", "dev", "main"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate branch: %v", err)
	}
	if err := r.CreateBranch(ctx, "acme/empty", strings.Repeat("a", 40), "main"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("branch named like a revision id: %v", err)
	}
}

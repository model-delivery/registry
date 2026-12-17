// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/registry"
)

// A commit the registry refuses as a conflict is answered 412 only when
// the branch moved under the client: that is what huggingface_hub reports
// as a parent-commit mismatch. Every other conflict is 409, so the client
// shows the registry's reason instead.
func TestHFCommitConflicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fs, err := blob.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(context.Background(), t.TempDir(), fs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	s := &Server{reg: reg, log: slog.New(slog.DiscardHandler)}

	put := func(content string) string {
		t.Helper()
		b, err := reg.PutBlob(ctx, strings.NewReader(content), blob.Expect{Size: -1})
		if err != nil {
			t.Fatal(err)
		}
		return b.SHA256
	}
	a, b := put("a"), put("b")
	const revision = "1111111111111111111111111111111111111111"
	first, err := reg.Commit(ctx, registry.CommitInput{Repo: "acme/up", Branch: "main", Tags: []string{"v1"},
		Files: []registry.File{{Path: "a.txt", SHA256: a}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Commit(ctx, registry.CommitInput{Repo: "acme/up", Branch: "main",
		Files: []registry.File{{Path: "b.txt", SHA256: b}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Commit(ctx, registry.CommitInput{Repo: "acme/up", SHA: revision, Source: registry.SourceMirror,
		Files: []registry.File{{Path: "a.txt", SHA256: a}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CommitLazy(ctx, registry.LazyInput{Repo: "hub/lazy", Branch: "main", SHA: revision,
		Files: []registry.File{{Path: "c.txt", Size: 3, GitOID: "30d74d258442c7c65512eafab474568dd706c430"}}}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		in   registry.CommitInput
		want int
		say  string
	}{
		{"the branch moved under the client", registry.CommitInput{Repo: "acme/up", Branch: "main", Merge: true, ExpectParent: first.SHA,
			Files: []registry.File{{Path: "x.txt", SHA256: a}}}, http.StatusPreconditionFailed, "moved"},
		{"the branch has files never fetched", registry.CommitInput{Repo: "hub/lazy", Branch: "main", Merge: true,
			Files: []registry.File{{Path: "x.txt", SHA256: a}}}, http.StatusConflict, "modelctl mirror hub/lazy"},
		{"the branch is a tag", registry.CommitInput{Repo: "acme/up", Branch: "v1", Merge: true,
			Files: []registry.File{{Path: "x.txt", SHA256: a}}}, http.StatusConflict, "is a tag"},
		{"the revision exists with other content", registry.CommitInput{Repo: "acme/up", SHA: revision, Source: registry.SourceMirror,
			Files: []registry.File{{Path: "b.txt", SHA256: b}}}, http.StatusConflict, "different content"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := reg.Commit(ctx, tc.in)
			if !errors.Is(err, registry.ErrConflict) {
				t.Fatalf("the registry answered %v, want a conflict", err)
			}
			rec := httptest.NewRecorder()
			s.hfCommitRefused(rec, httptest.NewRequest(http.MethodPost, "/api/models/acme/up/commit/main", nil), err)
			if rec.Code != tc.want || !strings.Contains(rec.Header().Get("X-Error-Message"), tc.say) {
				t.Fatalf("status %d, X-Error-Message %q; want %d mentioning %q", rec.Code, rec.Header().Get("X-Error-Message"), tc.want, tc.say)
			}
		})
	}
}

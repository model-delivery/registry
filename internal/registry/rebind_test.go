// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// Rebind changes a repository's upstream only from the address the caller
// saw, so that of several callers one does it; never for a repository
// created here, and never for one it does not hold.
func TestRebind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := open(t)
	mirrored(t, r, "acme/tiny")
	if _, err := r.Commit(ctx, CommitInput{Repo: "acme/pushed", Branch: "main", Files: []File{file(t, r, "a.txt", "a")}}); err != nil {
		t.Fatal(err)
	}

	if ok, err := r.Rebind(ctx, "acme/tiny", "https://elsewhere.example", "https://new.example"); err != nil || ok {
		t.Fatalf("from an address it does not have: %v, %v", ok, err)
	}
	if ok, err := r.Rebind(ctx, "acme/pushed", "", "https://new.example"); err != nil || ok {
		t.Fatalf("a repository created here: %v, %v", ok, err)
	}
	if _, err := r.Rebind(ctx, "acme/absent", "https://hub.example", "https://new.example"); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("a repository it does not hold: %v", err)
	}

	var changed atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			ok, err := r.Rebind(ctx, "acme/tiny", "https://hub.example", "https://new.example")
			if err != nil {
				t.Error(err)
			}
			if ok {
				changed.Add(1)
			}
		})
	}
	wg.Wait()
	if changed.Load() != 1 {
		t.Fatalf("rebound %d times, want once", changed.Load())
	}
	for key, want := range map[string]string{"acme/tiny": "https://new.example", "acme/pushed": ""} {
		if repo, err := r.GetRepo(ctx, key); err != nil || repo.Upstream != want {
			t.Fatalf("%s: upstream %q, %v; want %q", key, repo.Upstream, err, want)
		}
	}
	// The revision keeps the upstream its listing came from.
	if c, err := r.Resolve(ctx, "acme/tiny", "main"); err != nil || c.Upstream != "https://hub.example" {
		t.Fatalf("revision: %+v, %v", c, err)
	}
}

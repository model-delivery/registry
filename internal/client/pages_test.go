// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// pagingRegistry answers the model listing in pages of the documents given,
// each linking to the next with the link link makes of its cursor, and
// records the queries it was asked.
func pagingRegistry(t *testing.T, pages []string, link func(cursor string) string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.URL.Path != "/api/v1/repos" {
			http.NotFound(w, r)
			return
		}
		at := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			_, _ = fmt.Sscanf(c, "page%d", &at)
		}
		if at+1 < len(pages) {
			w.Header().Set("Link", "<"+link(fmt.Sprintf("page%d", at+1))+`>; rel="next"`)
		}
		_, _ = fmt.Fprint(w, pages[at])
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, ""), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
}

// The listing is followed page by page, each handed over as it arrives,
// with its repositories as the registry sent them.
func TestListRepositoryPages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pages := []string{
		`{"repos":[{"name":"acme/a","extra":1},{"name":"acme/b"}]}`,
		`{"repos":[{"name":"acme/c"}]}`,
		`{"repos":[]}`,
	}
	relative := func(c string) string { return "/api/v1/repos?cursor=" + c + "&limit=2" }

	t.Run("every page, in order", func(t *testing.T) {
		t.Parallel()
		cl, asked := pagingRegistry(t, pages, relative)
		var got []string
		var more []bool
		err := cl.ListRepositoryPages(ctx, Model, func(p RepoPage) error {
			for i, r := range p.Repos {
				got = append(got, r.Name+"="+string(p.RawRepos[i]))
			}
			more = append(more, p.More)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{`acme/a={"name":"acme/a","extra":1}`, `acme/b={"name":"acme/b"}`, `acme/c={"name":"acme/c"}`}
		if strings.Join(got, " ") != strings.Join(want, " ") || fmt.Sprint(more) != "[true true false]" {
			t.Fatalf("pages gave %v, more %v", got, more)
		}
		if a := asked(); strings.Join(a, " ") != "/api/v1/repos? /api/v1/repos?cursor=page1&limit=2 /api/v1/repos?cursor=page2&limit=2" {
			t.Fatalf("asked %v", a)
		}
	})

	t.Run("a link to another address is asked of this one", func(t *testing.T) {
		t.Parallel()
		elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			t.Error("the client followed the link to another address")
		}))
		t.Cleanup(elsewhere.Close)
		cl, asked := pagingRegistry(t, pages, func(c string) string { return elsewhere.URL + "/somewhere/else?cursor=" + c })
		list, err := cl.ListRepos(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Repos) != 3 || len(asked()) != 3 {
			t.Fatalf("listed %d repositories in %d requests", len(list.Repos), len(asked()))
		}
	})

	t.Run("several pages are held as one document of the same shape", func(t *testing.T) {
		t.Parallel()
		cl, _ := pagingRegistry(t, pages, relative)
		list, err := cl.ListRepos(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string][]json.RawMessage
		if err := json.Unmarshal(list.Raw, &doc); err != nil || len(doc) != 1 || len(doc["repos"]) != 3 || string(doc["repos"][0]) != `{"name":"acme/a","extra":1}` {
			t.Fatalf("Raw = %s (%v)", list.Raw, err)
		}
	})

	t.Run("one page is held as it arrived", func(t *testing.T) {
		t.Parallel()
		cl, _ := pagingRegistry(t, pages[:1], relative)
		list, err := cl.ListRepos(ctx)
		if err != nil || string(list.Raw) != pages[0] {
			t.Fatalf("Raw = %s (%v)", list.Raw, err)
		}
	})

	t.Run("a link back to the same page is an error, not a loop", func(t *testing.T) {
		t.Parallel()
		cl, _ := pagingRegistry(t, []string{pages[0], pages[1], pages[1]}, func(string) string { return "/api/v1/repos?cursor=page1" })
		if _, err := cl.ListRepos(ctx); err == nil || !strings.Contains(err.Error(), "next page") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("an error from the caller stops the listing", func(t *testing.T) {
		t.Parallel()
		cl, asked := pagingRegistry(t, pages, relative)
		stop := errors.New("enough")
		if err := cl.ListRepositoryPages(ctx, Model, func(RepoPage) error { return stop }); !errors.Is(err, stop) {
			t.Fatalf("err = %v", err)
		}
		if len(asked()) != 1 {
			t.Fatalf("asked %v", asked())
		}
	})
}

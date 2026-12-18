// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// nextLink is the target of a Link header's next-page link, or "".
func nextLink(resp *http.Response) string {
	m := regexp.MustCompile(`<([^>]*)>; rel="next"`).FindStringSubmatch(resp.Header.Get("Link"))
	if m == nil {
		return ""
	}
	return m[1]
}

// The repository listing is read a page at a time: at most limit
// repositories, and a Link header naming the next page while there is one.
// The document is the one it has always been.
func TestRepositoryListingPages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in := regtest.Start(t, server.Config{AnonymousRead: true})
	for _, key := range []string{"acme/a", "acme/b", "acme/c", "datasets/acme/a", "datasets/acme/b"} {
		if _, err := in.Reg.CreateRepo(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	names := func(path string) ([]string, string) {
		t.Helper()
		resp := do(t, http.MethodGet, in.URL+path, "", nil, nil)
		var doc struct {
			Repos []struct {
				Name string `json:"name"`
			} `json:"repos"`
		}
		next := nextLink(resp)
		decode(t, resp, &doc)
		out := make([]string, len(doc.Repos))
		for i, r := range doc.Repos {
			out[i] = r.Name
		}
		return out, next
	}

	t.Run("one page, with no link, when everything fits", func(t *testing.T) {
		t.Parallel()
		got, next := names("/api/v1/repos")
		if strings.Join(got, ",") != "acme/a,acme/b,acme/c" || next != "" {
			t.Fatalf("listed %v, next %q", got, next)
		}
	})
	for _, root := range []string{"/api/v1/repos", "/api/v1/datasets"} {
		t.Run("followed page by page: "+root, func(t *testing.T) {
			t.Parallel()
			var all []string
			path := root + "?limit=1"
			for pages := 0; path != ""; pages++ {
				if pages > 5 {
					t.Fatalf("still paging after %v", all)
				}
				got, next := names(path)
				if len(got) > 1 {
					t.Fatalf("%s: %d repositories on a page of 1", path, len(got))
				}
				all = append(all, got...)
				if next != "" && !strings.HasPrefix(next, root+"?") {
					t.Fatalf("the next page is %q, not a page of %s", next, root)
				}
				path = next
			}
			want := "acme/a,acme/b,acme/c"
			if root == "/api/v1/datasets" {
				want = "acme/a,acme/b"
			}
			if strings.Join(all, ",") != want {
				t.Fatalf("listed %v, want %s", all, want)
			}
		})
	}
	t.Run("a limit over the most is the most", func(t *testing.T) {
		t.Parallel()
		got, next := names(fmt.Sprintf("/api/v1/repos?limit=%d", registry.MaxRepoPage+1))
		if len(got) != 3 || next != "" {
			t.Fatalf("listed %v, next %q", got, next)
		}
	})
	for _, bad := range []string{"0", "-1", "ten", "1.5"} {
		t.Run("limit "+bad+" is refused", func(t *testing.T) {
			t.Parallel()
			resp := do(t, http.MethodGet, in.URL+"/api/v1/repos?limit="+bad, "", nil, nil)
			if msg := body(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(msg, "limit") {
				t.Fatalf("status %d: %s", resp.StatusCode, msg)
			}
		})
	}
}

// A listing of more repositories than a page holds is paged without being
// asked: a client that does not follow the link sees the first page.
func TestRepositoryListingHasADefaultPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in := regtest.Start(t, server.Config{AnonymousRead: true})
	for i := range registry.MaxRepoPage + 1 {
		if _, err := in.Reg.CreateRepo(ctx, fmt.Sprintf("acme/m%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	resp := do(t, http.MethodGet, in.URL+"/api/v1/repos", "", nil, nil)
	next := nextLink(resp)
	var doc struct {
		Repos []map[string]any `json:"repos"`
	}
	decode(t, resp, &doc)
	if len(doc.Repos) != registry.MaxRepoPage || next != fmt.Sprintf("/api/v1/repos?cursor=acme%%2Fm%05d", registry.MaxRepoPage-1) {
		t.Fatalf("%d repositories, next %q", len(doc.Repos), next)
	}
	resp = do(t, http.MethodGet, in.URL+next, "", nil, nil)
	decode(t, resp, &doc)
	if len(doc.Repos) != 1 || doc.Repos[0]["name"] != fmt.Sprintf("acme/m%05d", registry.MaxRepoPage) || nextLink(resp) != "" {
		t.Fatalf("the second page: %v, next %q", doc.Repos, nextLink(resp))
	}

	// The web UI's home page shows the same page, with a link to the next,
	// and that page a link back.
	page := body(t, do(t, http.MethodGet, in.URL+"/", "", nil, nil))
	links := regexp.MustCompile(`href="([^"]*)" rel="(next|prev)"`).FindAllStringSubmatch(page, -1)
	if len(links) != 1 || links[0][2] != "next" || strings.Contains(page, fmt.Sprintf("acme/m%05d<", registry.MaxRepoPage)) {
		t.Fatalf("the home page's links: %v", links)
	}
	second := body(t, do(t, http.MethodGet, in.URL+html.UnescapeString(links[0][1]), "", nil, nil))
	back := regexp.MustCompile(`href="([^"]*)" rel="(next|prev)"`).FindAllStringSubmatch(second, -1)
	if !strings.Contains(second, fmt.Sprintf("acme/m%05d<", registry.MaxRepoPage)) || len(back) != 1 || back[0][2] != "prev" {
		t.Fatalf("the second page's links: %v", back)
	}
	previous := body(t, do(t, http.MethodGet, in.URL+html.UnescapeString(back[0][1]), "", nil, nil))
	again := regexp.MustCompile(`href="([^"]*)" rel="(next|prev)"`).FindAllStringSubmatch(previous, -1)
	if !strings.Contains(previous, "acme/m00000<") || !strings.Contains(previous, fmt.Sprintf("acme/m%05d<", registry.MaxRepoPage-1)) ||
		len(again) != 1 || again[0][2] != "next" {
		t.Fatalf("back on the first page, the links: %v", again)
	}
}

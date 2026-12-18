// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// A catalogue larger than one page of the listing is listed whole, a page
// at a time. --json prints what it printed when the listing was one
// document: that document's shape, with every repository as the registry
// sent it, written as the pages arrive.
func TestListReadsEveryPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in := regtest.Start(t, server.Config{AnonymousRead: true})
	n := registry.MaxRepoPage + 2
	for i := range n {
		if _, err := in.Reg.CreateRepo(ctx, fmt.Sprintf("acme/m%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		env := map[string]string{"MODELCTL_ENDPOINT": in.URL}
		if code := Run(ctx, args, &out, &errOut, func(k string) string { return env[k] }); code != 0 {
			t.Fatalf("modelctl %v: exit code %d: %s", args, code, errOut.String())
		}
		return out.String()
	}

	// What the registry sends, page by page, as one document.
	var all []json.RawMessage
	for path := "/api/v1/repos?limit=700"; path != ""; {
		resp, err := http.Get(in.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Repos []json.RawMessage `json:"repos"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page.Repos...)
		path = ""
		if link := resp.Header.Get("Link"); link != "" {
			path = strings.TrimSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
		}
	}
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string][]json.RawMessage{"repos": all}); err != nil {
		t.Fatal(err)
	}
	if len(all) != n {
		t.Fatalf("the registry listed %d repositories, want %d", len(all), n)
	}
	if got := run("list", "--json"); got != want.String() {
		t.Fatalf("list --json printed\n%.400s\n...\nwant\n%.400s\n...", got, want.String())
	}

	table := run("list")
	for _, name := range []string{"acme/m00000", fmt.Sprintf("acme/m%05d", registry.MaxRepoPage-1), fmt.Sprintf("acme/m%05d", n-1)} {
		if !strings.Contains(table, name+" ") {
			t.Errorf("the table does not list %s", name)
		}
	}
	if rows := strings.Count(table, "acme/m"); rows != n {
		t.Errorf("the table has %d rows, want %d", rows, n)
	}
	if strings.Count(table, "REPOSITORY") != 1 {
		t.Errorf("the table has more than one heading:\n%.300s", table)
	}
}

// An empty listing of several pages is still a document of the same shape.
func TestJSONListWritesWhatPrintJSONWrites(t *testing.T) {
	t.Parallel()
	for _, elements := range [][]json.RawMessage{
		nil,
		{json.RawMessage(`{"name":"a<b>&c","n":[1,2,{}]}`)},
		{json.RawMessage(`{"a":1}`), json.RawMessage(`{"b":{"c":[]}}`), json.RawMessage(`[]`)},
	} {
		var got bytes.Buffer
		l := newJSONList(&got, "repos")
		// In two parts, as two pages arrive.
		half := len(elements) / 2
		if err := l.add(elements[:half]); err != nil {
			t.Fatal(err)
		}
		if err := l.add(elements[half:]); err != nil {
			t.Fatal(err)
		}
		if err := l.end(); err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		c := &command{e: &env{stdout: &want, stderr: io.Discard}}
		doc := map[string][]json.RawMessage{"repos": elements}
		if elements == nil {
			doc["repos"] = []json.RawMessage{}
		}
		if err := c.printJSON(doc); err != nil {
			t.Fatal(err)
		}
		if got.String() != want.String() {
			t.Errorf("wrote\n%s\nwant\n%s", got.String(), want.String())
		}
	}
}

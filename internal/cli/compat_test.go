// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/nettest"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// What scripts and other programs read from the registry is guarded here:
// the keys of every /api/v1 document and streamed line, the keys of every
// `modelctl ... --json` output, the exit codes of modelctl, and the flags
// and environment variables of `modelctl serve`. Adding a key passes.
// Removing or renaming one, or leaving out one that was always sent, fails:
// that is a breaking change, which needs a deliberate decision and a
// release note. The Hugging Face compatible routes are guarded by test/e2e
// against the real client, not here.
//
// The golden files are in testdata/compat. After a deliberate change, run
// `task test:compat:update` (go test ./internal/cli/ -run TestCompat -update)
// and commit what it writes.

var updateCompat = flag.Bool("update", false, "rewrite the golden files in testdata/compat from the current answers")

const compatDir = "testdata/compat"

// removedSinceFile lists keys that v0.6.1 printed and that are gone on
// purpose, each with the reason.
const removedSinceFile = "removed-since-0.6.1.txt"

// serveSettingsFile lists the flags and environment variables of serve.
const serveSettingsFile = "serve-settings.txt"

// TestCompatDocumentsKeepTheirKeys seeds a registry so that the optional
// fields show (a mirrored repository with an upstream, a pushed one, a
// dataset, a followed repository, a file not fetched yet, a token, a
// backup, a failed sync, a damaged file), collects every document, and
// compares their keys with the golden files.
func TestCompatDocumentsKeepTheirKeys(t *testing.T) {
	t.Parallel()
	c := seedCompat(t)
	c.collect()

	names := make([]string, 0, len(c.samples))
	for name := range c.samples {
		names = append(names, name)
	}
	sort.Strings(names)
	if *updateCompat {
		for _, name := range names {
			writeGolden(t, name, c.sources[name], keyPaths(c.samples[name]))
		}
		return
	}
	for _, name := range names {
		golden, err := readGolden(name)
		if err != nil {
			t.Errorf("%s: no golden file (%v); run the test with -update to write it", name, err)
			continue
		}
		current := keyPaths(c.samples[name])
		for _, problem := range compareKeys(golden, current) {
			t.Errorf("%s: %s", name, problem)
		}
		for _, added := range addedKeys(golden, current) {
			t.Logf("%s: new key %s; run the test with -update to record it", name, added)
		}
	}
	// A document no longer collected at all is a document gone.
	files, err := filepath.Glob(filepath.Join(compatDir, "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".txt")
		if name+".txt" == removedSinceFile || name+".txt" == serveSettingsFile {
			continue
		}
		if _, ok := c.samples[name]; !ok {
			t.Errorf("%s: the golden file describes a document this test no longer collects", name)
		}
	}
	checkRemovedList(t, names)
}

// keyInfo is what is known of one key path over every sample of a
// document: its JSON types, and whether every object that could hold it
// did.
type keyInfo struct {
	types    map[string]bool
	optional bool
}

// keyPaths lists the key paths of the samples: "repos[].name" is the name
// of each element of the array under "repos".
func keyPaths(samples [][]byte) map[string]keyInfo {
	instances := map[string]int{} // objects seen at a path
	present := map[string]int{}   // times a key path was in its object
	types := map[string]map[string]bool{}
	note := func(path, typ string) {
		if types[path] == nil {
			types[path] = map[string]bool{}
		}
		types[path][typ] = true
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			instances[path]++
			for k, child := range v {
				p := k
				if path != "" {
					p = path + "." + k
				}
				present[p]++
				note(p, jsonType(child))
				walk(p, child)
			}
		case []any:
			for _, child := range v {
				note(path+"[]", jsonType(child))
				walk(path+"[]", child)
			}
		}
	}
	for _, raw := range samples {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			panic(fmt.Sprintf("not JSON: %q: %v", raw, err))
		}
		walk("", v)
	}
	out := map[string]keyInfo{}
	for p, ts := range types {
		info := keyInfo{types: ts}
		if !strings.HasSuffix(p, "[]") {
			parent := ""
			if i := strings.LastIndex(p, "."); i >= 0 {
				parent = p[:i]
			}
			info.optional = present[p] < instances[parent]
		}
		out[p] = info
	}
	return out
}

func jsonType(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	}
	return "null"
}

// line is how a key path is written in a golden file: the path, "?" when
// it is not always present, and its types.
func (k keyInfo) line(path string) string {
	ts := make([]string, 0, len(k.types))
	for t := range k.types {
		ts = append(ts, t)
	}
	sort.Strings(ts)
	if k.optional {
		path += "?"
	}
	return path + " " + strings.Join(ts, "|")
}

// compareKeys reports each golden key that the current answers no longer
// have, have with another type, or no longer always send.
func compareKeys(golden, current map[string]keyInfo) []string {
	var problems []string
	for _, p := range sortedKeys(golden) {
		want := golden[p]
		got, ok := current[p]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s is gone (golden: %s)", p, want.line(p)))
		case !sameTypes(got, want):
			problems = append(problems, fmt.Sprintf("%s has another type: golden %q, now %q", p, want.line(p), got.line(p)))
		case got.optional && !want.optional:
			problems = append(problems, fmt.Sprintf("%s is no longer always sent: golden %q, now %q", p, want.line(p), got.line(p)))
		}
	}
	return problems
}

func sameTypes(a, b keyInfo) bool {
	if len(a.types) != len(b.types) {
		return false
	}
	for t := range a.types {
		if !b.types[t] {
			return false
		}
	}
	return true
}

// addedKeys is the current key paths the golden file does not have.
func addedKeys(golden, current map[string]keyInfo) []string {
	var added []string
	for _, p := range sortedKeys(current) {
		if _, ok := golden[p]; !ok {
			added = append(added, current[p].line(p))
		}
	}
	return added
}

func sortedKeys(m map[string]keyInfo) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func goldenPath(name string) string { return filepath.Join(compatDir, name+".txt") }

func writeGolden(t *testing.T, name string, sources map[string]bool, keys map[string]keyInfo) {
	t.Helper()
	var b strings.Builder
	for _, s := range slices.Sorted(maps.Keys(sources)) {
		fmt.Fprintf(&b, "# %s\n", s)
	}
	b.WriteString("# Key paths and their JSON types; \"?\" marks a key that is not always sent.\n")
	b.WriteString("# Adding a key is fine. Removing or renaming one is a breaking change (CONTRIBUTING.md).\n")
	for _, p := range sortedKeys(keys) {
		b.WriteString(keys[p].line(p) + "\n")
	}
	if err := os.MkdirAll(compatDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goldenPath(name), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readGolden(name string) (map[string]keyInfo, error) {
	data, err := os.ReadFile(goldenPath(name))
	if err != nil {
		return nil, err
	}
	out := map[string]keyInfo{}
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		path, typs, ok := strings.Cut(l, " ")
		if !ok {
			return nil, fmt.Errorf("unreadable line %q", l)
		}
		info := keyInfo{types: map[string]bool{}}
		if p, cut := strings.CutSuffix(path, "?"); cut {
			path, info.optional = p, true
		}
		for _, typ := range strings.Split(typs, "|") {
			info.types[typ] = true
		}
		out[path] = info
	}
	return out, nil
}

// checkRemovedList holds the list of deliberate removals to the golden
// files: each entry names a document that exists and a key its golden file
// does not require any more. An entry for a key that is back is stale.
func checkRemovedList(t *testing.T, names []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(compatDir, removedSinceFile))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, n := range names {
		known[n] = true
	}
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		fields := strings.Fields(l)
		if len(fields) < 2 || !known[fields[0]] {
			t.Errorf("%s: %q does not name a document and a key", removedSinceFile, l)
			continue
		}
		golden, err := readGolden(fields[0])
		if err != nil {
			continue // reported above
		}
		if k, ok := golden[fields[1]]; ok && !k.optional {
			t.Errorf("%s: %s %s is listed as removed, but its golden file still requires it", removedSinceFile, fields[0], fields[1])
		}
	}
}

// ---- the seeded registry ----

// The ways the proxy in front of the upstream hub behaves.
const (
	hubNormal  int32 = iota
	hubTampers       // answers weights.bin with other bytes
	hubDown          // answers every request with 503
)

// compatRun is a registry seeded for the compatibility test, with the
// samples collected so far.
type compatRun struct {
	t        *testing.T
	ctx      context.Context
	hub      *regtest.Instance
	hubMode  atomic.Int32
	local    *regtest.Instance
	tinySHA  string // acme/tiny main on the hub, as first pushed
	damaged  string // digest of a stored file to damage
	samples  map[string][][]byte
	sources  map[string]map[string]bool // what each document's samples are answers to
	pushDir  string
	pushDir2 string
}

func seedCompat(t *testing.T) *compatRun {
	t.Helper()
	c := &compatRun{t: t, ctx: context.Background(), samples: map[string][][]byte{}, sources: map[string]map[string]bool{}}
	c.hub = regtest.Start(t, server.Config{AnonymousRead: true})
	target, err := url.Parse(c.hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch c.hubMode.Load() {
		case hubDown:
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		case hubTampers:
			if strings.Contains(r.URL.Path, "/resolve/") && strings.HasSuffix(r.URL.Path, "/weights.bin") {
				_, _ = io.WriteString(w, "not the weights")
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	// The one upstream has a scope that covers every repository, so that
	// the upstreams' documents carry the scope key and nothing else changes.
	c.local = regtest.Start(t, server.Config{AnonymousRead: true, PullThrough: true,
		Upstreams: []server.UpstreamConfig{{URL: front.URL, Scope: []string{"*/*", "datasets/*/*"}}}})

	hubClient := client.New(c.hub.URL, c.hub.Admin)
	tiny := map[string]string{"config.json": `{"a":1}`, "weights.bin": strings.Repeat("w", 4096)}
	pushed := c.hubPush(hubClient, "acme/tiny", tiny, "v1")
	c.tinySHA = pushed.SHA
	c.hubPushTo(hubClient, "acme/tiny", "old", map[string]string{"config.json": `{"old":1}`}, "")
	c.damaged = kit.SHA256Hex([]byte(tiny["config.json"]))
	c.hubPush(hubClient, "acme/lazy", map[string]string{"config.json": "{}", "weights.bin": strings.Repeat("l", 2048)}, "")
	c.hubPush(hubClient, "acme/bad", map[string]string{"weights.bin": strings.Repeat("b", 1024)}, "")
	c.hubPush(hubClient, "datasets/acme/table", map[string]string{"data.csv": "a,b\n1,2\n"}, "")

	c.pushDir = regtest.WriteTree(t, map[string]string{"config.json": `{"p":1}`, "sub/weights.bin": strings.Repeat("p", 1024)})
	c.pushDir2 = regtest.WriteTree(t, map[string]string{"extra.txt": "more"})
	return c
}

func (c *compatRun) hubPush(cl *client.Client, key string, files map[string]string, tag string) client.PushResult {
	c.t.Helper()
	return c.hubPushTo(cl, key, "", files, tag)
}

// hubPushTo pushes files to branch (main when empty) of the hub's
// repository key, with tag if it is not empty.
func (c *compatRun) hubPushTo(cl *client.Client, key, branch string, files map[string]string, tag string) client.PushResult {
	c.t.Helper()
	opt := client.PushOptions{Branch: branch}
	if tag != "" {
		opt.Tags = []string{tag}
	}
	res, err := cl.Push(c.ctx, regtest.WriteTree(c.t, files), key, opt)
	if err != nil {
		c.t.Fatalf("seeding the hub with %s: %v", key, err)
	}
	return res
}

// add keeps one sample of the document name, which source describes.
func (c *compatRun) add(name, source string, doc []byte) {
	c.t.Helper()
	if !json.Valid(doc) {
		c.t.Fatalf("%s: not JSON: %q", name, doc)
	}
	c.samples[name] = append(c.samples[name], bytes.Clone(doc))
	if c.sources[name] == nil {
		c.sources[name] = map[string]bool{}
	}
	c.sources[name][source] = true
}

// call sends a request to the seeded registry and returns the answer's
// status and body.
func (c *compatRun) call(method, path, token, body string) (int, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(c.ctx, method, c.local.URL+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, data
}

// api adds the answer to a request as a sample of name, and requires the
// status.
func (c *compatRun) api(name string, wantStatus int, method, path, token, body string) []byte {
	c.t.Helper()
	status, data := c.call(method, path, token, body)
	if status != wantStatus {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, wantStatus, data)
	}
	c.add(name, method+" "+genericPath(path), data)
	return data
}

// stream adds each line of a streamed answer as a sample of prefix and
// the line's event.
func (c *compatRun) stream(prefix, method, path, token, body string) {
	c.t.Helper()
	status, data := c.call(method, path, token, body)
	if status != http.StatusOK {
		c.t.Fatalf("%s %s: status %d: %s", method, path, status, data)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		var line struct {
			Event string `json:"event"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil || line.Event == "" {
			c.t.Fatalf("%s %s: unreadable line %q", method, path, sc.Text())
		}
		c.add(prefix+"."+line.Event, method+" "+genericPath(path)+", the "+line.Event+" line", sc.Bytes())
	}
}

// cli runs modelctl against the seeded registry, requires its exit code,
// and adds what it printed as a sample of name.
func (c *compatRun) cli(name string, wantCode int, args ...string) {
	c.t.Helper()
	var out, errOut bytes.Buffer
	env := map[string]string{"MODELCTL_ENDPOINT": c.local.URL, "MODELCTL_TOKEN": c.local.Admin}
	code := Run(c.ctx, append(args, "--json"), &out, &errOut, func(k string) string { return env[k] })
	if code != wantCode {
		c.t.Fatalf("modelctl %s: exit code %d, want %d\n%s%s", strings.Join(args, " "), code, wantCode, out.String(), errOut.String())
	}
	c.add(name, "modelctl "+strings.Join(genericArgs(args), " ")+" --json", out.Bytes())
}

var shaInPath = regexp.MustCompile(`[0-9a-f]{40,64}`)

// genericPath is a request path as a golden file names it: without the
// revision ids and digests that differ from run to run.
func genericPath(p string) string { return shaInPath.ReplaceAllString(p, "{id}") }

func genericArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		switch {
		case shaInPath.MatchString(a):
			a = "{id}"
		case filepath.IsAbs(a):
			a = "{path}"
		}
		out[i] = a
	}
	return out
}

// collect makes the requests and runs the commands whose answers the
// golden files describe, in an order that leaves every optional field
// something to show.
func (c *compatRun) collect() {
	t, l := c.t, c.local
	admin, write := l.Admin, l.Write

	// Mirroring: a dataset over the API, then a model with modelctl, then
	// the same model again, by revision id, with nothing left to download.
	c.stream("api.mirror", http.MethodPost, "/api/v1/mirror", write, `{"repo":"acme/table","type":"dataset","revision":"main"}`)
	c.cli("cli.mirror", 0, "mirror", "acme/tiny")
	c.cli("cli.mirror", 0, "mirror", "acme/tiny", "--revision", "v1")
	c.cli("cli.mirror", 0, "mirror", "acme/tiny", "--revision", "old")
	c.cli("cli.mirror", 0, "mirror", "acme/tiny", "--revision", c.tinySHA)
	c.cli("cli.mirror", 0, "mirror", "acme/table", "--repo-type", "dataset")
	c.stream("api.mirror", http.MethodPost, "/api/v1/mirror", write, `{"repo":"acme/tiny","revision":"main"}`)

	// A mirror that fails part-way: its last line is an error line.
	c.hubMode.Store(hubTampers)
	c.stream("api.mirror", http.MethodPost, "/api/v1/mirror", write, `{"repo":"acme/bad","revision":"main"}`)
	c.hubMode.Store(hubNormal)

	// The upstream's main moves, its tag v1 names another revision, its
	// branch old is gone and it has a new branch dev: every ref, then, has
	// something to report.
	hubClient := client.New(c.hub.URL, c.hub.Admin)
	if _, err := hubClient.DeleteRepo(c.ctx, "acme/tiny"); err != nil {
		t.Fatal(err)
	}
	c.hubPush(hubClient, "acme/tiny", map[string]string{"config.json": `{"a":2}`, "weights.bin": strings.Repeat("v", 4096)}, "v1")
	c.hubPushTo(hubClient, "acme/tiny", "dev", map[string]string{"config.json": `{"dev":1}`}, "")
	c.cli("cli.mirror-all-refs", 0, "mirror", "acme/tiny", "--all-refs", "--follow")
	c.hubPushTo(hubClient, "acme/tiny", "dev2", map[string]string{"config.json": `{"dev":2}`}, "")
	c.stream("api.mirror-all-refs", http.MethodPost, "/api/v1/mirror", write, `{"repo":"acme/tiny","all_refs":true}`)
	c.stream("api.mirror-all-refs", http.MethodPost, "/api/v1/mirror", write, `{"repo":"acme/table","type":"dataset","all_refs":true}`)

	// Following and syncing.
	c.api("api.follow", http.StatusOK, http.MethodPost, "/api/v1/datasets/acme/table/follow", write, `{"branch":"main"}`)
	c.api("api.follow", http.StatusOK, http.MethodPost, "/api/v1/repos/acme/tiny/follow", write, `{"all_refs":true}`)
	c.api("api.sync", http.StatusOK, http.MethodPost, "/api/v1/datasets/acme/table/sync", write, "")
	c.cli("cli.sync", 0, "sync", "acme/tiny")

	// Pull-through: a revision whose files are not fetched yet.
	c.api("api.revision", http.StatusOK, http.MethodGet, "/api/v1/repos/acme/lazy/revisions/main", "", "")
	c.cli("cli.inspect-revision", 0, "inspect", "acme/lazy", "--revision", "main")

	// Pushing: twice to one branch (the second has a parent), and a dataset.
	c.cli("cli.push", 0, "push", c.pushDir, "acme/pushed", "--tag", "v1", "--message", "first")
	c.cli("cli.push", 0, "push", c.pushDir2, "acme/pushed", "--merge", "--message", "second")
	c.cli("cli.push", 0, "push", c.pushDir, "local/data", "--repo-type", "dataset")
	blob := `{"x":1}`
	digest := kit.SHA256Hex([]byte(blob))
	status, data := c.call(http.MethodPut, "/api/v1/blobs/"+digest, write, blob)
	if status != http.StatusCreated {
		t.Fatalf("PUT blob: %d %s", status, data)
	}
	c.add("api.blob", "PUT /api/v1/blobs/{sha256}", data)
	c.api("api.commit", http.StatusCreated, http.MethodPost, "/api/v1/repos/acme/api/commits", write,
		`{"files":[{"path":"x.json","sha256":"`+digest+`"}],"message":"by the API"}`)
	c.api("api.commit", http.StatusCreated, http.MethodPost, "/api/v1/datasets/acme/api/commits", write,
		`{"files":[{"path":"x.json","sha256":"`+digest+`"}],"branch":"dev","tags":["t1"]}`)

	// Reading.
	c.api("api.repos", http.StatusOK, http.MethodGet, "/api/v1/repos", "", "")
	c.api("api.repos", http.StatusOK, http.MethodGet, "/api/v1/datasets", "", "")
	// A page of the listing is the same document.
	c.api("api.repos", http.StatusOK, http.MethodGet, "/api/v1/repos?limit=1", "", "")
	for _, p := range []string{"/api/v1/repos/acme/tiny", "/api/v1/repos/acme/pushed", "/api/v1/repos/acme/lazy", "/api/v1/datasets/acme/table"} {
		c.api("api.repo", http.StatusOK, http.MethodGet, p, "", "")
	}
	for _, p := range []string{"/api/v1/repos/acme/tiny/revisions/v1", "/api/v1/repos/acme/pushed/revisions/main", "/api/v1/datasets/acme/table/revisions/main"} {
		c.api("api.revision", http.StatusOK, http.MethodGet, p, "", "")
	}
	c.api("api.error", http.StatusNotFound, http.MethodGet, "/api/v1/repos/acme/none", "", "")
	c.api("api.error", http.StatusBadRequest, http.MethodPost, "/api/v1/mirror", write, `{"repo":`)
	c.api("api.stats", http.StatusOK, http.MethodGet, "/api/v1/stats", "", "")
	c.api("api.healthz", http.StatusOK, http.MethodGet, "/healthz", "", "")
	c.cli("cli.list", 0, "list")
	c.cli("cli.list", 0, "list", "--repo-type", "dataset")
	c.cli("cli.inspect", 0, "inspect", "acme/tiny")
	c.cli("cli.inspect", 0, "inspect", "acme/pushed")
	c.cli("cli.inspect-revision", 0, "inspect", "acme/pushed", "--revision", "main")
	c.cli("cli.inspect-revision", 0, "inspect", "acme/table", "--repo-type", "dataset", "--revision", "main")
	c.cli("cli.pull", 0, "pull", "acme/pushed", "--dir", filepath.Join(t.TempDir(), "pushed"))
	c.cli("cli.pull", 0, "pull", "acme/table", "--repo-type", "dataset", "--dir", filepath.Join(t.TempDir(), "table"))

	// The upstream is down: a sync fails, and the follow list and the
	// upstreams say so.
	c.hubMode.Store(hubDown)
	c.api("api.sync", http.StatusBadGateway, http.MethodPost, "/api/v1/repos/acme/tiny/sync", write, "")
	c.hubMode.Store(hubNormal)
	c.api("api.follows", http.StatusOK, http.MethodGet, "/api/v1/follows", "", "")
	c.cli("cli.follow-list", 0, "follow", "list")
	c.api("api.upstreams", http.StatusOK, http.MethodGet, "/api/v1/upstreams", admin, "")
	c.cli("cli.upstreams", 0, "upstreams")

	// Tokens.
	c.api("api.token-created", http.StatusCreated, http.MethodPost, "/api/v1/tokens", admin, `{"name":"api","role":"read"}`)
	c.cli("cli.token-create", 0, "token", "create", "ci", "--role", "write")
	c.api("api.tokens", http.StatusOK, http.MethodGet, "/api/v1/tokens", admin, "")
	c.cli("cli.token-list", 0, "token", "list")
	c.cli("cli.token-revoke", 0, "token", "revoke", "ci")

	// Backups.
	c.api("api.backup", http.StatusCreated, http.MethodPost, "/api/v1/backups", admin, "")
	c.cli("cli.backup-now", 0, "backup", "now")
	c.api("api.backups", http.StatusOK, http.MethodGet, "/api/v1/backups", admin, "")
	c.cli("cli.backup-list", 0, "backup", "list")
	c.cli("cli.backup-download", 0, "backup", "download", filepath.Join(t.TempDir(), "snapshot.db"))

	// Removing.
	c.cli("cli.delete", 0, "delete", "acme/pushed", "--yes")
	c.api("api.delete", http.StatusOK, http.MethodDelete, "/api/v1/datasets/local/data", admin, "")
	c.api("api.gc", http.StatusOK, http.MethodPost, "/api/v1/gc", admin, "")
	c.cli("cli.gc", 0, "gc")

	// A stored file that no longer matches its digest.
	stored := filepath.Join(l.Data, "blobs", "sha256", c.damaged[:2], c.damaged)
	if err := os.Chmod(stored, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte(`{"a":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c.stream("api.verify", http.MethodPost, "/api/v1/verify", admin, "")
	c.cli("cli.verify", 1, "verify")

	// Last, as a sync of everything carries on after the answer.
	c.cli("cli.follow-stop", 0, "follow", "stop", "acme/tiny")
	c.cli("cli.sync-all", 0, "sync", "--all")
	c.api("api.sync-all", http.StatusAccepted, http.MethodPost, "/api/v1/sync", write, "")
}

// ---- what is not a document ----

// The exit codes scripts test for: 0 for success, 2 for a command line
// modelctl cannot use, 1 for a request that failed.
func TestCompatExitCodes(t *testing.T) {
	t.Parallel()
	reg := newScripted(t, map[string]answer{
		"GET /api/v1/repos":        {body: `{"repos":[]}`},
		"GET /api/v1/repos/acme/x": {status: http.StatusNotFound, body: `{"error":"repository not found"}`},
	})
	gone := nettest.GoneURL(t)
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want int
	}{
		{"version", []string{"version"}, nil, 0},
		{"help", []string{"help"}, nil, 0},
		{"a command's help", []string{"list", "--help"}, nil, 0},
		{"a request that succeeded", []string{"list"}, nil, 0},
		{"no command", nil, nil, 2},
		{"an unknown command", []string{"nonsense"}, nil, 2},
		{"an unknown flag", []string{"list", "--no-such-flag"}, nil, 2},
		{"too few arguments", []string{"push"}, nil, 2},
		{"a missing confirmation", []string{"delete", "acme/x"}, nil, 2},
		{"an unknown repository type", []string{"list", "--repo-type", "space"}, nil, 2},
		{"a request the registry refused", []string{"inspect", "acme/x"}, nil, 1},
		{"a registry that cannot be reached", []string{"list"}, map[string]string{"MODELCTL_ENDPOINT": gone}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if code, out, errOut := reg.run(t, tc.env, tc.args...); code != tc.want {
				t.Errorf("modelctl %v: exit code %d, want %d\n%s%s", tc.args, code, tc.want, out, errOut)
			}
		})
	}
}

// The flags and environment variables `modelctl serve` accepts. A new one
// is added to the golden file by -update; one that is gone fails.
func TestCompatServeSettings(t *testing.T) {
	t.Parallel()
	var help bytes.Buffer
	read := map[string]bool{}
	// A flag's default is read from its variable before the flags are
	// parsed, so --help reads every variable that is not a secret.
	code := Run(context.Background(), []string{"serve", "--help"}, io.Discard, &help, func(k string) string {
		read[k] = true
		return ""
	})
	if code != 0 {
		t.Fatalf("serve --help: exit code %d\n%s", code, help.String())
	}
	current := map[string]bool{}
	for _, m := range regexp.MustCompile(`\n  -([a-z0-9-]+)`).FindAllStringSubmatch(help.String(), -1) {
		current["flag --"+m[1]] = true
	}
	// The secrets are read later, so the ones --help names count too.
	for _, v := range regexp.MustCompile(`\b(?:REGISTRY|AWS)_[A-Z0-9_]+`).FindAllString(help.String(), -1) {
		current["env "+v] = true
	}
	for k := range read {
		current["env "+k] = true
	}
	golden := filepath.Join(compatDir, serveSettingsFile)
	if *updateCompat {
		lines := make([]string, 0, len(current))
		for k := range current {
			lines = append(lines, k)
		}
		sort.Strings(lines)
		text := "# The flags and environment variables of modelctl serve.\n" +
			"# Adding one is fine. Removing or renaming one is a breaking change (CONTRIBUTING.md).\n" +
			strings.Join(lines, "\n") + "\n"
		if err := os.WriteFile(golden, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v; run the test with -update to write it", err)
	}
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !current[l] {
			t.Errorf("modelctl serve no longer has %s", l)
		}
	}
}

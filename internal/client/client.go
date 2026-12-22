// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package client is the Go client for a registry server. modelctl is a
// thin shell around it: every request the command line makes is a method
// here, and every answer is a named type.
//
// The package shares only the HTTP API with the server (docs/api.md): it
// declares the documents it reads itself and imports none of the server's
// types.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/model-delivery/registry/internal/kit"
)

// Client talks to one registry.
type Client struct {
	Endpoint string
	Token    string
	HTTP     *http.Client
}

// New returns a client for the registry at endpoint.
func New(endpoint, token string) *Client {
	return &Client{Endpoint: strings.TrimRight(endpoint, "/"), Token: token, HTTP: &http.Client{CheckRedirect: checkRedirect}}
}

const maxRedirects = 10

// ErrTokenWithheld is a refusal by an address the registry redirected to,
// which was not sent the token.
var ErrTokenWithheld = errors.New("the token was not sent on to another address")

var errRedirectedAway = errors.New("what was sent is not sent on to it; use the registry's own address")

// checkRedirect decides what follows a request when the registry redirects
// it. The token goes to the registry's own scheme, host and port and no
// other: Go's client would also send it to any port of the same host, to
// its subdomains and from HTTPS to HTTP, and with --s3-redirect the other
// address is an object store. A download may be redirected there without
// the token; a request that sends something is not, since its body can hold
// an upstream's token.
func checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0]
	switch {
	case len(via) >= maxRedirects:
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	case staysWith(first.URL, req.URL):
		return nil
	case first.Method != http.MethodGet && first.Method != http.MethodHead:
		return errRedirectedAway
	}
	req.Header.Del("Authorization")
	return nil
}

// staysWith reports whether to is still the registry at from: the same
// origin, or the same host moved from plain HTTP to HTTPS, each on its
// usual port.
func staysWith(from, to *url.URL) bool {
	if !strings.EqualFold(from.Hostname(), to.Hostname()) {
		return false
	}
	if from.Scheme == "http" && to.Scheme == "https" {
		return port(from) == "80" && port(to) == "443"
	}
	return from.Scheme == to.Scheme && port(from) == port(to)
}

func port(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "https":
		return "443"
	}
	return "80"
}

// APIError is a non-2xx answer from the registry.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "not authorized: sign in with modelctl login, or set MODELCTL_TOKEN (or --token) to a valid access token"
	case http.StatusForbidden:
		return "forbidden: " + e.Message
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

const (
	// maxErrorBody is how much of an error answer is read for its message.
	maxErrorBody = 4096
	// Progress streams (mirror, verify) are read a line at a time: a buffer
	// of progressLineBuffer to start with, growing to maxProgressLine for a
	// long line. Nothing the registry sends comes near the larger figure.
	progressLineBuffer = 64 << 10
	maxProgressLine    = 4 << 20
)

// request is one call to the registry. Only method and path are needed;
// the rest is for requests that send something.
type request struct {
	method string
	// path is the escaped path and query, starting with a slash.
	path   string
	header http.Header
	body   io.Reader
	// size is the length of body when net/http cannot tell it for itself,
	// as with a file. Left at zero, the body is sent without a declared
	// length unless net/http knows it.
	size int64
}

// get is the request for reading path.
func get(path string) request { return request{method: http.MethodGet, path: path} }

// do sends req and returns the answer if it is a success. Anything else
// comes back as an *APIError carrying the registry's message.
func (c *Client) do(ctx context.Context, r request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, c.Endpoint+r.path, r.body)
	if err != nil {
		return nil, err
	}
	if r.body != nil && r.size > 0 {
		req.ContentLength = r.size
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if errors.Is(err, errRedirectedAway) {
		return nil, fmt.Errorf("the registry at %s redirects to another address: %w", c.Endpoint, errRedirectedAway)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot reach the registry at %s: %w", c.Endpoint, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if at := resp.Request.URL; resp.StatusCode == http.StatusUnauthorized && c.Token != "" && !staysWith(req.URL, at) {
		return nil, fmt.Errorf("%w: %s redirects to %s://%s; use that address instead if it is your registry", ErrTokenWithheld, c.Endpoint, at.Scheme, at.Host)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var doc struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &doc) == nil && doc.Error != "" {
		msg = doc.Error
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return nil, &APIError{Status: resp.StatusCode, Message: msg}
}

// jsonRequest is a request that sends in as its JSON body; nil sends none.
func jsonRequest(method, path string, in any) (request, error) {
	r := request{method: method, path: path}
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return request{}, err
		}
		r.body, r.header = bytes.NewReader(raw), http.Header{"Content-Type": {"application/json"}}
	}
	return r, nil
}

// document performs a JSON request and decodes the answer into out. It
// also returns the answer exactly as the registry sent it, which is what
// the result types keep in their Raw field. An answer that is not the
// document expected is an error, never a zero value.
func (c *Client) document(ctx context.Context, method, path string, in, out any) (json.RawMessage, error) {
	req, err := jsonRequest(method, path, in)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("unreadable answer from the registry at %s: %w", c.Endpoint, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("unexpected answer from the registry at %s: %w", c.Endpoint, err)
	}
	return raw, nil
}

// RepoType is a repository's type, as the registry's API names it.
type RepoType string

// The repository types. A document that names no type describes a model.
const (
	Model   RepoType = "model"
	Dataset RepoType = "dataset"
)

// ParseRepoType reads a repository type as a person writes one (the hf
// CLI's --repo-type). The empty string is a model.
func ParseRepoType(s string) (RepoType, error) {
	switch RepoType(s) {
	case "", Model:
		return Model, nil
	case Dataset:
		return Dataset, nil
	}
	return "", fmt.Errorf("repository type must be model or dataset, not %q", s)
}

// RepoKey is how this client's methods name a repository: by its name for
// a model, and "datasets/" and its name for a dataset, which is the path
// the Hub gives each.
func RepoKey(typ RepoType, name string) string {
	if typ == Dataset {
		return kit.DatasetKey(name)
	}
	return name
}

// repoPath is the API path of the repository with key repo: under
// /api/v1/repos for a model and /api/v1/datasets for a dataset.
func repoPath(repo string) string {
	if name, dataset := kit.SplitKey(repo); dataset {
		return "/api/v1/datasets/" + kit.EscapePath(name)
	}
	return "/api/v1/repos/" + kit.EscapePath(repo)
}

// ---- repositories ----

// The result types below each carry Raw: the document as the registry sent
// it, including any field this client does not know. modelctl prints it
// for --json, so that output does not depend on the client's version.

// RepoSummary is one repository in a listing.
type RepoSummary struct {
	Name string `json:"name"`
	// Type is Dataset for a dataset and empty for a model.
	Type RepoType `json:"type,omitempty"`
	// Upstream is the hub the repository was mirrored from; empty for one
	// created by a push or an upload.
	Upstream    string    `json:"upstream"`
	CreatedAt   time.Time `json:"created_at"`
	Revisions   int       `json:"revisions"`
	StoredBytes int64     `json:"stored_bytes"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// RepoList is the registry's repositories, by name.
type RepoList struct {
	Repos []RepoSummary `json:"repos"`
	// Raw is the registry's document as it arrived when it came as one page,
	// which it does for a catalogue of up to a thousand repositories. For a
	// listing of several pages it is one document of the same shape, every
	// repository in it as the registry sent it (see RepoPage).
	Raw json.RawMessage `json:"-"`
}

// RepoPage is one page of a listing of repositories, as the registry sends
// it: a document of the shape of RepoList, of at most a thousand
// repositories, and a link to the next page when there is one.
type RepoPage struct {
	Repos []RepoSummary `json:"repos"`
	// RawRepos is each repository of the page as the registry sent it.
	RawRepos []json.RawMessage `json:"-"`
	// Raw is the page's document as the registry sent it.
	Raw json.RawMessage `json:"-"`
	// More reports whether another page follows this one.
	More bool `json:"-"`
}

// ListRepos lists every model.
func (c *Client) ListRepos(ctx context.Context) (RepoList, error) {
	return c.ListRepositories(ctx, Model)
}

// ListRepositories lists every repository of type typ, reading every page
// of the listing (ListRepositoryPages) and holding them all.
func (c *Client) ListRepositories(ctx context.Context, typ RepoType) (RepoList, error) {
	out := RepoList{Repos: []RepoSummary{}}
	var raws []json.RawMessage
	pages := 0
	err := c.ListRepositoryPages(ctx, typ, func(p RepoPage) error {
		pages++
		out.Repos = append(out.Repos, p.Repos...)
		raws = append(raws, p.RawRepos...)
		if pages == 1 {
			out.Raw = p.Raw
		}
		return nil
	})
	if err != nil {
		return RepoList{}, err
	}
	if pages > 1 {
		if out.Raw, err = json.Marshal(map[string][]json.RawMessage{"repos": raws}); err != nil {
			return RepoList{}, err
		}
	}
	return out, nil
}

// ListRepositoryPages lists the repositories of type typ a page at a time,
// calling page with each one in order, so that a caller need not hold the
// whole catalogue. It follows the registry's link to the next page (a
// Link header with rel="next", as the Hugging Face Hub pages its listings)
// and stops after the last page, or at the first error page returns. A
// registry that does not page its listing (v0.7.1 and older) sends one page
// with every repository.
//
// The link is read for the place it names in the listing (its cursor and
// limit) and asked of this client's endpoint and path, never of another
// address.
func (c *Client) ListRepositoryPages(ctx context.Context, typ RepoType, page func(RepoPage) error) error {
	path := "/api/v1/repos"
	if typ == Dataset {
		path = "/api/v1/datasets"
	}
	query := ""
	for {
		p, next, err := c.repoPage(ctx, path+query)
		if err != nil {
			return err
		}
		if next != "" {
			if next == query {
				return fmt.Errorf("unexpected answer from the registry at %s: the next page of the listing is the page it was asked for", c.Endpoint)
			}
			p.More = true
		}
		if err := page(p); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		query = next
	}
}

// nextLinkRe finds the target of a Link header's next-page link.
var nextLinkRe = regexp.MustCompile(`<([^>]*)>\s*;\s*rel="?next"?`)

// repoPage reads one page of a repository listing at path, and returns the
// query of the next page ("?cursor=..."), or "" when there is none.
func (c *Client) repoPage(ctx context.Context, path string) (RepoPage, string, error) {
	resp, err := c.do(ctx, get(path))
	if err != nil {
		return RepoPage{}, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return RepoPage{}, "", fmt.Errorf("unreadable answer from the registry at %s: %w", c.Endpoint, err)
	}
	var typed struct {
		Repos []RepoSummary `json:"repos"`
	}
	var raws struct {
		Repos []json.RawMessage `json:"repos"`
	}
	if err := json.Unmarshal(raw, &typed); err != nil {
		return RepoPage{}, "", fmt.Errorf("unexpected answer from the registry at %s: %w", c.Endpoint, err)
	}
	if err := json.Unmarshal(raw, &raws); err != nil {
		return RepoPage{}, "", fmt.Errorf("unexpected answer from the registry at %s: %w", c.Endpoint, err)
	}
	p := RepoPage{Repos: typed.Repos, RawRepos: raws.Repos, Raw: raw}
	if p.Repos == nil {
		p.Repos = []RepoSummary{}
	}
	m := nextLinkRe.FindStringSubmatch(resp.Header.Get("Link"))
	if m == nil {
		return p, "", nil
	}
	link, err := url.Parse(m[1])
	if err != nil || link.Query().Get("cursor") == "" {
		return RepoPage{}, "", fmt.Errorf("unexpected answer from the registry at %s: a next-page link it cannot follow: %q", c.Endpoint, m[1])
	}
	next := url.Values{"cursor": {link.Query().Get("cursor")}}
	if limit := link.Query().Get("limit"); limit != "" {
		next.Set("limit", limit)
	}
	return p, "?" + next.Encode(), nil
}

// Ref is a branch or tag and the revision it names.
type Ref struct {
	Name string `json:"name"`
	// Kind is "branch" or "tag".
	Kind string `json:"kind"`
	SHA  string `json:"sha"`
}

// RevisionSummary is one revision in a repository's history.
type RevisionSummary struct {
	SHA string `json:"sha"`
	// Source is "push" or "mirror".
	Source string `json:"source"`
	// Files is how many files the revision has, and Bytes their total size.
	Files     int       `json:"files"`
	Bytes     int64     `json:"bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// RepoDetail is a repository with its refs and its revisions, newest first.
type RepoDetail struct {
	Name     string   `json:"name"`
	Type     RepoType `json:"type,omitempty"` // Dataset, or empty for a model
	Upstream string   `json:"upstream"`
	// UpstreamPosition is the place in the registry's list of the upstream
	// the repository is bound to: the one its branches, tags and listings
	// are asked of. Binding is BindingBound then, BindingUnconfigured when
	// its upstream is no longer configured, and empty for a repository
	// created here or a registry of v0.6.1 or older.
	UpstreamPosition int               `json:"upstream_position"`
	Binding          string            `json:"binding"`
	Refs             []Ref             `json:"refs"`
	Revisions        []RevisionSummary `json:"revisions"`
	Raw              json.RawMessage   `json:"-"`
}

// The bindings of a repository the registry holds from an upstream.
const (
	BindingBound        = "bound"
	BindingUnconfigured = "unconfigured"
	// BindingOutOfScope: the upstream it comes from is configured, and
	// its scope does not cover the repository; nothing is asked about its
	// names until it is moved with MirrorRebind.
	BindingOutOfScope = "out_of_scope"
)

// Repo describes one repository; repo is its key (RepoKey).
func (c *Client) Repo(ctx context.Context, repo string) (RepoDetail, error) {
	var out RepoDetail
	raw, err := c.document(ctx, http.MethodGet, repoPath(repo), nil, &out)
	out.Raw = raw
	return out, err
}

// Freed is the answer to an operation that removes stored files: how many
// were freed and how much space that was.
type Freed struct {
	Blobs int   `json:"blobs"`
	Bytes int64 `json:"bytes"`
	// Warning is set when the operation was done and some files could not
	// then be removed from storage. It is not an error: what was asked for
	// happened.
	Warning string          `json:"warning"`
	Raw     json.RawMessage `json:"-"`
}

// DeleteRepo deletes the repository with key repo and frees the files only
// it used.
func (c *Client) DeleteRepo(ctx context.Context, repo string) (Freed, error) {
	var out Freed
	raw, err := c.document(ctx, http.MethodDelete, repoPath(repo), nil, &out)
	out.Raw = raw
	return out, err
}

// GC removes stored files that no revision references.
func (c *Client) GC(ctx context.Context) (Freed, error) {
	var out Freed
	raw, err := c.document(ctx, http.MethodPost, "/api/v1/gc", nil, &out)
	out.Raw = raw
	return out, err
}

// ---- tokens ----

// CreatedToken is a new access token. Token is its secret, which the
// registry shows this once and does not keep.
type CreatedToken struct {
	Name  string          `json:"name"`
	Role  string          `json:"role"`
	Token string          `json:"token"`
	Raw   json.RawMessage `json:"-"`
}

// CreateToken mints an access token with the given role: "read", "write"
// or "admin".
func (c *Client) CreateToken(ctx context.Context, name, role string) (CreatedToken, error) {
	var out CreatedToken
	raw, err := c.document(ctx, http.MethodPost, "/api/v1/tokens", map[string]string{"name": name, "role": role}, &out)
	if err == nil && out.Token == "" {
		err = fmt.Errorf("the registry at %s answered without the new token's secret", c.Endpoint)
	}
	out.Raw = raw
	return out, err
}

// TokenInfo is an access token as listed: never its secret.
type TokenInfo struct {
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// TokenList is the registry's access tokens.
type TokenList struct {
	Tokens []TokenInfo     `json:"tokens"`
	Raw    json.RawMessage `json:"-"`
}

// ListTokens lists the access tokens.
func (c *Client) ListTokens(ctx context.Context) (TokenList, error) {
	var out TokenList
	raw, err := c.document(ctx, http.MethodGet, "/api/v1/tokens", nil, &out)
	out.Raw = raw
	return out, err
}

// RevokeToken makes the token with this name stop working. The registry
// answers a revocation with no document.
func (c *Client) RevokeToken(ctx context.Context, name string) error {
	resp, err := c.do(ctx, request{method: http.MethodDelete, path: "/api/v1/tokens/" + url.PathEscape(name)})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// ---- backups ----

// Backup is one stored metadata backup.
type Backup struct {
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// SnapshotContents is what a verified snapshot of the metadata holds.
type SnapshotContents struct {
	SchemaVersion int   `json:"schema_version"`
	Repos         int   `json:"repos"`
	Revisions     int   `json:"revisions"`
	Size          int64 `json:"size"`
}

// BackupResult is a backup that was just taken and stored.
type BackupResult struct {
	Backup   Backup           `json:"backup"`
	Contents SnapshotContents `json:"contents"`
	// Warning is set when the backup was stored and something after that
	// went wrong, such as removing old backups.
	Warning string          `json:"warning"`
	Raw     json.RawMessage `json:"-"`
}

// BackupNow takes a backup of the metadata and stores it with the model
// files.
func (c *Client) BackupNow(ctx context.Context) (BackupResult, error) {
	var out BackupResult
	raw, err := c.document(ctx, http.MethodPost, "/api/v1/backups", nil, &out)
	out.Raw = raw
	return out, err
}

// BackupList is the stored backups, oldest first.
type BackupList struct {
	Backups []Backup        `json:"backups"`
	Raw     json.RawMessage `json:"-"`
}

// ListBackups lists the stored backups.
func (c *Client) ListBackups(ctx context.Context) (BackupList, error) {
	var out BackupList
	raw, err := c.document(ctx, http.MethodGet, "/api/v1/backups", nil, &out)
	out.Raw = raw
	return out, err
}

// DownloadSnapshot saves a fresh snapshot of the metadata database to dst,
// which must not exist, and returns how many bytes were written. A
// download that fails part-way leaves no file.
func (c *Client) DownloadSnapshot(ctx context.Context, dst string) (int64, error) {
	resp, err := c.do(ctx, get("/api/v1/backups/snapshot"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return kit.WriteNewFile(dst, resp.Body)
}

// ---- revisions ----

// File is one file of a revision as the registry reports it.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// GitOID is the file's git object id. SHA256 is empty for a file the
	// registry lists but has not fetched from its upstream yet, unless the
	// file is LFS-tracked; such a file is then verified against GitOID,
	// which for a non-LFS file is the git blob id of its content.
	GitOID string `json:"git_oid"`
	LFS    bool   `json:"lfs"`
	// Pending is true while the registry has not fetched the file's content.
	Pending bool `json:"pending"`
}

// matches reports whether the file at path has the content f describes.
func (f File) matches(path string) bool {
	if f.SHA256 != "" {
		digest, _, err := hashFile(path)
		return err == nil && digest == f.SHA256
	}
	oid, err := gitBlobID(path)
	return err == nil && !f.LFS && oid == f.GitOID
}

// gitBlobID is the id git gives the content of the file at path.
func gitBlobID(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // a path under the directory the user named.
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	fi, err := file.Stat()
	if err != nil {
		return "", err
	}
	return kit.GitBlobID(file, fi.Size())
}

// Revision is a revision and its files.
type Revision struct {
	Repo     string   `json:"repo"`
	RepoType RepoType `json:"repo_type,omitempty"` // Dataset, or empty for a model
	SHA      string   `json:"sha"`
	Files    []File   `json:"files"`
	// Raw is the document as the registry sent it.
	Raw json.RawMessage `json:"-"`
}

// Key is the key (RepoKey) of the revision's repository.
func (r Revision) Key() string { return RepoKey(r.RepoType, r.Repo) }

// Revision resolves a branch, tag or revision id of the repository with key
// repo.
func (c *Client) Revision(ctx context.Context, repo, rev string) (Revision, error) {
	var out Revision
	raw, err := c.document(ctx, http.MethodGet, repoPath(repo)+"/revisions/"+url.PathEscape(rev), nil, &out)
	out.Raw = raw
	return out, err
}

// ---- progress streams ----

// The kinds of line in a progress stream. Mirror sends EventStart, an
// EventFile per file, then EventDone; Verify sends EventStart, an
// EventBlob per stored file, then EventDone. Either ends with EventError
// instead when it could not finish.
const (
	EventStart = "start"
	EventFile  = "file"
	EventBlob  = "blob"
	EventDone  = "done"
	EventError = "error"
)

// VerifyOK is the Status of a stored file that passed the check.
const VerifyOK = "ok"

// progressLine is a line of a progress stream: it says which kind it is
// and, for an EventError, what went wrong.
type progressLine interface {
	outcome() (kind, failure string)
}

// rawKeeper is a progress line that keeps its last line as it arrived
// (MirrorEvent.Raw).
type rawKeeper interface {
	keepRaw(json.RawMessage)
}

// cutShort is what a caller is told when a progress stream stops before
// its last line: lost when the connection failed, ended when the registry
// closed it.
type cutShort struct{ lost, ended string }

// stream sends req and reads the answer as a stream of JSON lines. Each
// line goes to progress, until the EventDone line, which is the result, or
// an EventError line, which is the error. A stream that ends before either
// is an error too: without its last line nothing says how the run went.
func stream[E progressLine](ctx context.Context, c *Client, req request, cut cutShort, progress func(E)) (E, error) {
	var none E
	resp, err := c.do(ctx, req)
	if err != nil {
		return none, err
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, progressLineBuffer), maxProgressLine)
	for sc.Scan() {
		var e E
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return none, fmt.Errorf("unreadable progress line from registry: %w", err)
		}
		switch kind, failure := e.outcome(); kind {
		case EventError:
			return none, errors.New(failure)
		case EventDone:
			if k, ok := any(&e).(rawKeeper); ok {
				k.keepRaw(bytes.Clone(sc.Bytes()))
			}
			return e, nil
		}
		if progress != nil {
			progress(e)
		}
	}
	if err := sc.Err(); err != nil {
		return none, fmt.Errorf("%s: %w", cut.lost, err)
	}
	return none, errors.New(cut.ended)
}

// MirrorEvent is one progress line from a mirror run.
type MirrorEvent struct {
	Event           string   `json:"event"`
	Repo            string   `json:"repo"`
	RepoType        RepoType `json:"repo_type,omitempty"` // Dataset, or empty for a model
	SHA             string   `json:"sha"`
	Ref             string   `json:"ref"`
	Path            string   `json:"path"`
	Status          string   `json:"status"`
	Size            int64    `json:"size"`
	Files           int      `json:"files"`
	Bytes           int64    `json:"bytes"`
	DownloadedBytes int64    `json:"downloaded_bytes"`
	ReusedBytes     int64    `json:"reused_bytes"`
	Error           string   `json:"error"`
	// On an EventRef line of a mirror of every ref: the ref (in Ref), its
	// Kind, its Outcome, where the registry's ref was before (Previous)
	// and why, for anything but mirrored and unchanged (Detail).
	Kind     string `json:"kind"`
	Outcome  string `json:"outcome"`
	Previous string `json:"previous"`
	Detail   string `json:"detail"`
	// Refs is every ref's result, on the EventDone line of a mirror of
	// every ref.
	Refs []RefResult `json:"refs"`
	// Raw is the EventDone line as the registry sent it; nil on the other
	// lines.
	Raw json.RawMessage `json:"-"`
}

func (e *MirrorEvent) keepRaw(raw json.RawMessage) { e.Raw = raw }

// EventRef is the line of a mirror of every ref that reports one ref.
const EventRef = "ref"

// What a mirror of every ref, or a sync, did with a ref (RefResult.Outcome).
const (
	RefMirrored        = "mirrored"
	RefUnchanged       = "unchanged"
	RefTagMoved        = "tag_moved"
	RefConflict        = "conflict"
	RefDeletedUpstream = "deleted_upstream"
	RefFailed          = "failed"
	// RefHeld: with several upstreams, a branch that came from an upstream
	// earlier in the list than the one that answered stays where it is.
	RefHeld = "held"
)

// RefResult is what a mirror of every ref, or a sync, did with one ref.
type RefResult struct {
	Name string `json:"name"`
	// Kind is "branch" or "tag".
	Kind    string `json:"kind"`
	Outcome string `json:"outcome"`
	// SHA is the revision the upstream's ref points at; Previous the one
	// the registry's pointed at before.
	SHA      string `json:"sha"`
	Previous string `json:"previous"`
	// Detail says why, for every outcome but mirrored and unchanged.
	Detail string `json:"detail"`
}

// mirrorRequest is a mirror request for the repository with key repo, to
// the route at path.
func mirrorRequest(path, repo, revision, upstreamToken string, allRefs bool) (request, error) {
	body := map[string]any{"repo": repo, "upstream_token": upstreamToken}
	if allRefs {
		body["all_refs"] = true
	} else {
		body["revision"] = revision
	}
	if name, dataset := kit.SplitKey(repo); dataset {
		// Only a dataset names its type, so a model's request is what it
		// always was; a registry too old for datasets refuses the field.
		body["repo"], body["type"] = name, string(Dataset)
	}
	return jsonRequest(http.MethodPost, path, body)
}

// mirrorCut is what a mirror is told when its stream stops early.
var mirrorCut = cutShort{
	lost:  "connection to registry lost during mirror",
	ended: "registry closed the connection before the mirror finished",
}

// Mirror asks the registry to import repo@revision from its upstream and
// reports progress as it happens. repo is a key (RepoKey), so a dataset is
// "datasets/namespace/name". It returns the final "done" event.
func (c *Client) Mirror(ctx context.Context, repo, revision, upstreamToken string, progress func(MirrorEvent)) (MirrorEvent, error) {
	req, err := mirrorRequest("/api/v1/mirror", repo, revision, upstreamToken, false)
	if err != nil {
		return MirrorEvent{}, err
	}
	return stream(ctx, c, req, mirrorCut, progress)
}

// MirrorAllRefs asks the registry to import every branch and tag of repo
// from its upstream, reporting progress as it happens: the start and file
// lines of each revision fetched, and an EventRef line per ref. It returns
// the final "done" event, whose Refs says how each ref went; a ref that
// failed is reported there, not as the error.
func (c *Client) MirrorAllRefs(ctx context.Context, repo, upstreamToken string, progress func(MirrorEvent)) (MirrorEvent, error) {
	req, err := mirrorRequest("/api/v1/mirror", repo, "", upstreamToken, true)
	if err != nil {
		return MirrorEvent{}, err
	}
	return stream(ctx, c, req, mirrorCut, progress)
}

// MirrorRebind is Mirror, or MirrorAllRefs with allRefs, that also moves a
// repository the registry holds to another upstream: its names are asked
// of the upstreams in order, and it is bound to the one that answers. It
// needs an admin token, and a registry of v0.6.1 or older answers 404.
func (c *Client) MirrorRebind(ctx context.Context, repo, revision, upstreamToken string, allRefs bool, progress func(MirrorEvent)) (MirrorEvent, error) {
	if allRefs {
		revision = ""
	}
	req, err := mirrorRequest("/api/v1/mirror/rebind", repo, revision, upstreamToken, allRefs)
	if err != nil {
		return MirrorEvent{}, err
	}
	return stream(ctx, c, req, mirrorCut, progress)
}

// ---- keeping mirrors up to date ----

// FollowOptions says what a followed repository follows: one branch, or
// every branch and tag. Neither set follows its only branch, or main.
type FollowOptions struct {
	Branch  string `json:"branch,omitempty"`
	AllRefs bool   `json:"all_refs,omitempty"`
}

// FollowEntry is a followed repository and how its checks have gone.
type FollowEntry struct {
	Name string   `json:"name"`
	Type RepoType `json:"type,omitempty"` // Dataset, or empty for a model
	// Branch is the followed branch; empty when AllRefs is set.
	Branch    string    `json:"branch"`
	AllRefs   bool      `json:"all_refs"`
	CreatedAt time.Time `json:"created_at"`
	// The times are zero until each has happened.
	LastCheck   time.Time `json:"last_check"`
	LastSuccess time.Time `json:"last_success"`
	LastChange  time.Time `json:"last_change"`
	LastError   string    `json:"last_error"`
	LastErrorAt time.Time `json:"last_error_at"`
	// Failures is how many checks in a row have failed.
	Failures int `json:"failures"`
	// NextCheck is when the registry's schedule checks it next; zero when
	// it has none.
	NextCheck time.Time `json:"next_check"`
	// Upstream is the address it is checked against, and UpstreamPosition
	// and Binding say how (see RepoDetail). A registry of v0.6.1 or older
	// sends none of them.
	Upstream         string `json:"upstream"`
	UpstreamPosition int    `json:"upstream_position"`
	Binding          string `json:"binding"`
}

// Key is the followed repository's key (RepoKey).
func (f FollowEntry) Key() string { return RepoKey(f.Type, f.Name) }

// Followed is the answer to Follow: the repository's entry.
type Followed struct {
	FollowEntry
	Raw json.RawMessage `json:"-"`
}

// Follow has the registry keep the repository with key repo up to date
// with its upstream. Only a repository created by mirroring or
// pull-through can be followed.
func (c *Client) Follow(ctx context.Context, repo string, opt FollowOptions) (Followed, error) {
	var out Followed
	raw, err := c.document(ctx, http.MethodPost, repoPath(repo)+"/follow", opt, &out)
	out.Raw = raw
	return out, err
}

// Unfollow stops keeping the repository with key repo up to date. The
// registry answers with no document.
func (c *Client) Unfollow(ctx context.Context, repo string) error {
	resp, err := c.do(ctx, request{method: http.MethodDelete, path: repoPath(repo) + "/follow"})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// FollowList is the registry's followed repositories.
type FollowList struct {
	Follows []FollowEntry `json:"follows"`
	// IntervalSeconds is the registry's sync schedule; 0 when it has none.
	IntervalSeconds int64           `json:"interval_seconds"`
	Raw             json.RawMessage `json:"-"`
}

// ListFollows lists the followed repositories, models and datasets.
func (c *Client) ListFollows(ctx context.Context) (FollowList, error) {
	var out FollowList
	raw, err := c.document(ctx, http.MethodGet, "/api/v1/follows", nil, &out)
	out.Raw = raw
	return out, err
}

// UpstreamStatus is one of the registry's upstreams and how it has been
// doing since the server started. No token is ever part of it.
type UpstreamStatus struct {
	// Position is its place in the order upstreams are tried, from 1.
	Position int    `json:"position"`
	URL      string `json:"url"`
	// Token says whether a token is configured for it.
	Token bool `json:"token"`
	// Scope is the patterns of the repositories it is asked about; empty
	// when it has none, and from a registry of v0.6.1 or older.
	Scope []string `json:"scope"`
	// Breaker is closed (it is asked), open (it has been failing and is
	// skipped) or half_open (the next request tries it).
	Breaker string `json:"breaker"`
	// The times are zero until each has happened.
	LastSuccess       time.Time `json:"last_success"`
	LastFailure       time.Time `json:"last_failure"`
	LastFailureCause  string    `json:"last_failure_cause"`
	LastFailureReason string    `json:"last_failure_reason"`
}

// UpstreamList is the registry's upstreams, in the order they are tried.
type UpstreamList struct {
	Upstreams []UpstreamStatus `json:"upstreams"`
	Raw       json.RawMessage  `json:"-"`
}

// Upstreams lists the registry's upstreams and the state of each. It needs
// the admin role.
func (c *Client) Upstreams(ctx context.Context) (UpstreamList, error) {
	var out UpstreamList
	raw, err := c.document(ctx, http.MethodGet, "/api/v1/upstreams", nil, &out)
	out.Raw = raw
	return out, err
}

// SyncResult is what a check of a followed repository did.
type SyncResult struct {
	Name            string          `json:"name"`
	Type            RepoType        `json:"type,omitempty"`
	CheckedAt       time.Time       `json:"checked_at"`
	Changed         bool            `json:"changed"`
	Refs            []RefResult     `json:"refs"`
	DownloadedBytes int64           `json:"downloaded_bytes"`
	Raw             json.RawMessage `json:"-"`
}

// Sync has the registry check the followed repository with key repo
// against its upstream now, and returns when the check is over. A check
// that failed is an *APIError with the reason.
func (c *Client) Sync(ctx context.Context, repo string) (SyncResult, error) {
	var out SyncResult
	raw, err := c.document(ctx, http.MethodPost, repoPath(repo)+"/sync", nil, &out)
	out.Raw = raw
	return out, err
}

// SyncQueued is the answer to SyncAll: the keys of the repositories whose
// checks were started.
type SyncQueued struct {
	Queued []string        `json:"queued"`
	Raw    json.RawMessage `json:"-"`
}

// SyncAll has the registry start a check of every followed repository. It
// returns at once; the checks take their turns on the registry.
func (c *Client) SyncAll(ctx context.Context) (SyncQueued, error) {
	var out SyncQueued
	raw, err := c.document(ctx, http.MethodPost, "/api/v1/sync", nil, &out)
	out.Raw = raw
	return out, err
}

func (e MirrorEvent) outcome() (kind, failure string) { return e.Event, e.Error }

// VerifyEvent is one line of a verify run: "start", then a "blob" per
// stored file, then "done".
type VerifyEvent struct {
	Event string `json:"event"`
	// For "blob": the file checked and what was found. Status is "ok",
	// "missing", "damaged" or "unreadable"; Repos names repositories that
	// use a file something is wrong with.
	SHA256 string   `json:"sha256,omitempty"`
	Size   int64    `json:"size,omitempty"`
	Status string   `json:"status,omitempty"`
	Detail string   `json:"detail,omitempty"`
	Repos  []string `json:"repos,omitempty"`
	// For "start": what is about to be checked. For "done": what was.
	Blobs  int    `json:"blobs"`
	Bytes  int64  `json:"bytes"`
	Failed int    `json:"failed"`
	Error  string `json:"error,omitempty"`
}

// Verify asks the registry to re-read every stored file and check it
// against its digest, reporting each file as it is checked. It returns the
// final "done" event. Files that fail the check are reported through
// progress and counted in the result; they are not an error.
func (c *Client) Verify(ctx context.Context, progress func(VerifyEvent)) (VerifyEvent, error) {
	return stream(ctx, c, request{method: http.MethodPost, path: "/api/v1/verify"}, cutShort{
		lost:  "connection to registry lost during the check",
		ended: "registry closed the connection before the check finished; run it again",
	}, progress)
}

func (e VerifyEvent) outcome() (kind, failure string) { return e.Event, e.Error }

// ---- push ----

// PushOptions controls Push.
type PushOptions struct {
	Branch  string
	Tags    []string
	Message string
	Merge   bool
	// Progress is called once per file with whether it had to be uploaded.
	Progress func(path string, size int64, uploaded bool)
}

// PushResult is the revision a push produced.
type PushResult struct {
	Repo     string   `json:"repo"`
	RepoType RepoType `json:"repo_type,omitempty"` // Dataset, or empty for a model
	SHA      string   `json:"sha"`
	// Raw is the revision document as the registry sent it.
	Raw json.RawMessage `json:"-"`
}

// Push uploads the files under dir and records them as a new revision of
// the repository with key repo. Files the registry already holds (by
// SHA-256) are not sent again.
func (c *Client) Push(ctx context.Context, dir, repo string, opt PushOptions) (PushResult, error) {
	type entry struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	var files []entry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != dir && (name == ".git" || name == ".cache") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		digest, size, err := hashFile(p)
		if err != nil {
			return err
		}
		uploaded, err := c.uploadBlob(ctx, p, digest, size)
		if err != nil {
			return fmt.Errorf("upload %s: %w", rel, err)
		}
		if opt.Progress != nil {
			opt.Progress(rel, size, uploaded)
		}
		files = append(files, entry{Path: rel, SHA256: digest})
		return nil
	})
	if err != nil {
		return PushResult{}, err
	}
	if len(files) == 0 {
		return PushResult{}, fmt.Errorf("no files found under %s", dir)
	}
	var out PushResult
	out.Raw, err = c.document(ctx, http.MethodPost, repoPath(repo)+"/commits", map[string]any{
		"branch": opt.Branch, "tags": opt.Tags, "message": opt.Message, "merge": opt.Merge, "files": files,
	}, &out)
	return out, err
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p) //nolint:gosec // path comes from walking the directory the user named.
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// uploadBlob sends the file at p unless the registry already stores its
// content, and reports whether it had to.
func (c *Client) uploadBlob(ctx context.Context, p, digest string, size int64) (bool, error) {
	blobPath := "/api/v1/blobs/" + digest
	resp, err := c.do(ctx, request{method: http.MethodHead, path: blobPath})
	if err == nil {
		_ = resp.Body.Close()
		return false, nil
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		return false, err
	}
	f, err := os.Open(p) //nolint:gosec // see hashFile.
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	resp, err = c.do(ctx, request{
		method: http.MethodPut, path: blobPath, body: f, size: size,
		header: http.Header{"Content-Type": {"application/octet-stream"}},
	})
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	return true, nil
}

// ---- pull ----

// Pull downloads every file of repo@rev into dir and verifies each one
// against the SHA-256 the registry recorded. Files already present and
// correct are kept; interrupted downloads resume where they stopped.
func (c *Client) Pull(ctx context.Context, repo, rev, dir string, progress func(path string, size int64, fetched bool)) (Revision, error) {
	revision, err := c.Revision(ctx, repo, rev)
	if err != nil {
		return Revision{}, err
	}
	dsts, err := place(dir, revision.Files)
	if err != nil {
		return Revision{}, err
	}
	for i, f := range revision.Files {
		dst := dsts[i]
		fetched := false
		if !f.matches(dst) {
			if err := c.download(ctx, revision, f, dst); err != nil {
				return Revision{}, fmt.Errorf("download %s: %w", f.Path, err)
			}
			fetched = true
		}
		if progress != nil {
			progress(f.Path, f.Size, fetched)
		}
	}
	return revision, nil
}

// isWindows says whether file names here follow the rules of Windows.
const isWindows = runtime.GOOS == "windows"

// place is where each of files goes under dir, checked before anything is
// written. Each path must stay inside dir and name no device (safeJoin),
// and each must be a file of its own here: two paths that this file system
// would take for one file are refused, since the second written would
// replace the first and leave a file the registry does not show under that
// name. On Windows a name that would be written under another name is
// refused too.
func place(dir string, files []File) ([]string, error) {
	dsts := make([]string, len(files))
	for i, f := range files {
		dst, err := safeJoin(dir, f.Path)
		if err != nil {
			return nil, err
		}
		dsts[i] = dst
	}
	named := make(map[string]string, len(files))
	folded := make(map[string]string, len(files))
	var sameButCase []string
	for _, f := range files {
		name := localName(f.Path)
		if other, ok := named[name]; ok {
			why := "the revision lists that path twice"
			if isWindows {
				why = "Windows drops a dot or space at the end of a name and reads a backslash as a separator"
			}
			return nil, sameFile(other, f.Path, dir, why)
		}
		named[name] = f.Path
		key := strings.ToLower(name)
		if other, ok := folded[key]; ok && sameButCase == nil {
			sameButCase = []string{other, f.Path}
		}
		folded[key] = f.Path
	}
	if sameButCase != nil {
		ignores, err := ignoresCase(dir)
		if err != nil {
			return nil, err
		}
		if ignores {
			return nil, sameFile(sameButCase[0], sameButCase[1], dir, "this file system ignores letter case")
		}
	}
	if isWindows {
		for _, f := range files {
			if name := localName(f.Path); name != filepath.FromSlash(f.Path) {
				return nil, fmt.Errorf("refusing to write %q: Windows drops a dot or space at the end of a name, so it would be written as %q, which the repository does not list; "+
					"pull the revision on another system, or rename the file in the repository", f.Path, filepath.ToSlash(name))
			}
		}
	}
	return dsts, nil
}

func sameFile(a, b, dir, why string) error {
	return fmt.Errorf("refusing to pull: %q and %q would be the same file in %s, because %s; "+
		"pull the revision onto a file system that tells them apart, or rename one of them in the repository", a, b, dir, why)
}

// localName is the name the local file system gives repoPath: on Windows,
// without the dots and spaces it drops from the end of each name.
func localName(repoPath string) string {
	local := filepath.FromSlash(repoPath)
	if !isWindows {
		return local
	}
	segs := strings.Split(local, `\`)
	for i, seg := range segs {
		if seg != "." && seg != ".." {
			segs[i] = strings.TrimRight(seg, ". ")
		}
	}
	return strings.Join(segs, `\`)
}

// ignoresCase reports whether the file system at dir takes names that
// differ only in letter case for the same file. It asks the file system,
// with an empty file it removes again: that differs between systems, and
// between directories of one system.
func ignoresCase(dir string) (bool, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return false, err
	}
	probe, err := os.CreateTemp(dir, ".modelctl-probe-*")
	if err != nil {
		return false, err
	}
	name := probe.Name()
	_ = probe.Close()
	defer func() { _ = os.Remove(name) }()
	lower, err := os.Stat(name)
	if err != nil {
		return false, err
	}
	upper, err := os.Stat(filepath.Join(dir, strings.ToUpper(filepath.Base(name))))
	return err == nil && os.SameFile(lower, upper), nil
}

// windowsDevices are the names Windows keeps for devices. Before Windows 11
// a name is the device whatever extension follows it, so "CON.txt" is the
// console.
var windowsDevices = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true,
	"COM0": true, "COM1": true, "COM2": true, "COM3": true, "COM4": true,
	"COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"COM\u00b9": true, "COM\u00b2": true, "COM\u00b3": true,
	"LPT0": true, "LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true,
	"LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	"LPT\u00b9": true, "LPT\u00b2": true, "LPT\u00b3": true,
}

// safeJoin places a repository path under dir and refuses anything that
// would land outside it, and on Windows a name that is a device.
func safeJoin(dir, repoPath string) (string, error) {
	local := filepath.FromSlash(repoPath)
	if isWindows {
		for seg := range strings.SplitSeq(local, `\`) {
			base, _, _ := strings.Cut(seg, ".")
			if windowsDevices[strings.ToUpper(strings.TrimRight(base, " "))] {
				return "", fmt.Errorf("refusing to write %q: Windows reserves that name for a device; pull the revision on another system, or rename the file in the repository", repoPath)
			}
		}
	}
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("refusing to write outside the target directory: %q", repoPath)
	}
	return filepath.Join(dir, local), nil
}

// partSuffix names a download in progress, beside where the file will be.
const partSuffix = ".part"

func (c *Client) download(ctx context.Context, rev Revision, f File, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	part := dst + partSuffix
	out, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o640) //nolint:gosec // dst was checked by safeJoin.
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()

	// Re-hash whatever an earlier attempt left, then ask for the rest.
	h := sha256.New()
	have, err := io.Copy(h, out)
	if err != nil {
		return err
	}
	// restart drops what the part file holds, so that the file is taken
	// from its first byte.
	restart := func() error {
		h.Reset()
		if err := out.Truncate(0); err != nil {
			return err
		}
		_, err := out.Seek(0, io.SeekStart)
		return err
	}
	// A part that cannot be the start of this file is not worth keeping, and
	// failing over it would fail every later pull the same way: one that is
	// larger than the file, or as large and not its content.
	stale := have > f.Size
	if have == f.Size && have > 0 {
		if f.SHA256 != "" {
			stale = hex.EncodeToString(h.Sum(nil)) != f.SHA256
		} else {
			stale = !f.matches(part)
		}
	}
	if stale {
		have = 0
		if err := restart(); err != nil {
			return err
		}
	}
	if have < f.Size {
		if err := c.fetchRange(ctx, rev, f, have, out, h, restart); err != nil {
			if errors.Is(err, errOversized) {
				// Nothing of an answer like that is worth resuming from.
				_ = out.Close()
				_ = os.Remove(part)
			}
			return err
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); f.SHA256 != "" && got != f.SHA256 {
		_ = out.Close()
		_ = os.Remove(part)
		return fmt.Errorf("integrity check failed: expected sha256 %s, got %s", f.SHA256, got)
	}
	if f.SHA256 == "" {
		// The registry had not fetched this file when it was listed, so it
		// could only name it by git blob id. Check against that.
		if err := out.Sync(); err != nil {
			return err
		}
		if !f.matches(part) {
			_ = out.Close()
			_ = os.Remove(part)
			return fmt.Errorf("integrity check failed: content does not match git blob id %s", f.GitOID)
		}
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(part, dst)
}

// fetchRange downloads f from offset to its end into out, which already
// holds the bytes before offset, and adds what it writes to h.
//
// A registry may answer a request for the rest of a file with the whole of
// it (200 where 206 was asked for): a server or proxy that ignores Range,
// or this registry for a file whose earlier bytes it does not vouch for.
// That body is never added to what is there. restart empties out and h, and
// the whole file is taken from its first byte.
func (c *Client) fetchRange(ctx context.Context, rev Revision, f File, offset int64, out io.Writer, h hash.Hash, restart func() error) error {
	req := get("/" + kit.EscapePath(rev.Key()) + "/resolve/" + rev.SHA + "/" + kit.EscapePath(f.Path))
	if offset > 0 {
		req.header = http.Header{"Range": {fmt.Sprintf("bytes=%d-", offset)}}
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if offset > 0 && resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the registry answered the request for the rest of the file with status %d; "+
				"delete the %s file beside where it goes and pull again", resp.StatusCode, partSuffix)
		}
		if err := restart(); err != nil {
			return err
		}
		offset = 0
	}
	// The registry said how large the file is. Take that much and one byte
	// more: enough to tell that it is sending too much, without writing
	// whatever it sends to disk until the disk is full.
	want := f.Size - offset
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, want+1))
	if err != nil {
		return err
	}
	if n > want {
		return fmt.Errorf("%w: it lists this file as %d bytes. The download was stopped and discarded; "+
			"check that %s is the registry you meant, and run `modelctl verify` against it if it is yours", errOversized, f.Size, c.Endpoint)
	}
	return nil
}

// errOversized reports a download that kept going past the file's size.
var errOversized = errors.New("the registry sent more data than the size it lists")

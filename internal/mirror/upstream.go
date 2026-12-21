// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package mirror imports repositories from a Hugging Face compatible hub
// into the local registry, keeping upstream revision ids and verifying
// every file against the digests the hub publishes.
package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// DefaultEndpoint is the hub mirrored from unless configured otherwise.
const DefaultEndpoint = "https://huggingface.co"

// Errors describing why the upstream refused.
var (
	ErrUpstreamNotFound = errors.New("not found upstream")
	ErrUpstreamAuth     = errors.New("upstream denied access")
	// ErrUnsafeUpstream reports that the upstream pointed the registry at
	// an address it does not follow: see guard.go.
	ErrUnsafeUpstream = errors.New("the upstream pointed at an address the registry does not follow")
)

// upstreamError marks a failure as the upstream's or the network's doing:
// it could not be reached, answered with an error, sent something that is
// not what it listed. It adds nothing to the message.
type upstreamError struct{ err error }

func (e upstreamError) Error() string { return e.err.Error() }
func (e upstreamError) Unwrap() error { return e.err }

// blame marks err as caused by the upstream. A request this side gave up
// on (a cancelled context) is nobody's failure and is left unmarked.
func blame(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || FromUpstream(err) {
		return err
	}
	return upstreamError{err}
}

// FromUpstream reports whether err was caused by the upstream or the
// network between: not found, access denied, an address the registry does
// not follow, a transport failure, a malformed answer, or content that did
// not match its digest. Everything else that can go wrong in a mirror is
// this registry's own failure (its disk, its database), and a caller that
// answers a client should not describe that as the upstream's.
func FromUpstream(err error) bool {
	return errors.As(err, new(upstreamError)) || errors.Is(err, ErrUpstreamNotFound) ||
		errors.Is(err, ErrUpstreamAuth) || errors.Is(err, ErrUnsafeUpstream)
}

// ended reports whether err is the end of a body: io.EOF itself. An error
// that only wraps it is a failure. net/http reports a connection closed
// before any answer as an error wrapping io.EOF, and taking that for the
// end of the data would pass an upstream that answered nothing off as one
// that sent an empty file.
func ended(err error) bool {
	return err == io.EOF //nolint:errorlint // the value itself, on purpose
}

// blamedBody is an upstream response body whose read errors are marked as
// the upstream's, so they can be told from a failure to store what was read.
type blamedBody struct{ io.ReadCloser }

func (b blamedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !ended(err) {
		err = blame(err)
	}
	return n, err
}

// Upstream talks to a hub's public HTTP API: one of the upstreams the
// operator lists (Upstreams).
//
// The operator configures its address, Endpoint, and trusts it, and its
// Token goes to that address and nowhere else. Everything else the upstream
// can make the registry contact (a redirect, a link to the next page of a
// listing) is held to the rules in guard.go, and that includes the address
// of another configured upstream.
type Upstream struct {
	Endpoint string
	Token    string
	// Scope, when not empty, is the repositories this upstream is asked
	// about, as patterns over their keys (MatchAny): it is asked about
	// those and nothing else, and they are asked of the upstreams whose
	// scope matches them and of no other. See Upstreams.
	Scope []string
	// Client overrides the HTTP client. The default refuses to connect to
	// local and private addresses other than the configured endpoint's; a
	// client supplied here does its own dialling, so that check is then
	// limited to addresses written as IP literals.
	Client *http.Client
	// Instance names the registry that is asking, in the ViaHeader of every
	// request sent to this upstream (via.go). Empty adds no name.
	Instance string
	// Log receives what the upstream sent with an error answer, which is
	// kept out of the errors returned to callers. Nil discards it.
	Log *slog.Logger
	// retryWait, when set, replaces the growing wait between the
	// reconnections of one download. Tests set it so that running out of
	// reconnections takes no time.
	retryWait time.Duration
	// listing, when set, replaces the bounds on a file listing. Tests set
	// it so that a listing past them can be small.
	listing listingBounds
}

func (u *Upstream) endpoint() string {
	if u.Endpoint == "" {
		return DefaultEndpoint
	}
	return strings.TrimRight(u.Endpoint, "/")
}

func (u *Upstream) client() *http.Client {
	if u.Client != nil {
		return u.Client
	}
	return guardedClient
}

// Info is the part of a hub's model description the mirror relies on, plus
// the full document for provenance.
type Info struct {
	ID  string
	SHA string
	Raw json.RawMessage
}

// Entry is one file in an upstream revision.
type Entry struct {
	Path string
	Size int64
	// OID is the git object id the hub lists for the file.
	OID string
	// LFSSHA256 is the content digest for LFS-tracked files, empty otherwise.
	LFSSHA256 string
}

// Bounds on what one upstream is allowed to make the registry do or hold.
const (
	// maxRedirects is how many redirects one request follows, as net/http does.
	maxRedirects = 10
	// maxInfoBytes is the most that is read of a model description, and of
	// a repository's list of branches and tags.
	maxInfoBytes = 32 << 20
	// maxLoggedErrorBody is how much of an error answer's body is logged.
	maxLoggedErrorBody = 512
	// maxErrorDetail is how much of the hub's one-line reason is passed on.
	maxErrorDetail = 200
	// maxResumes is how many times one download reconnects after its
	// connection drops, and resumeDelay is the wait before the first of
	// them; each later one waits that much longer.
	maxResumes  = 5
	resumeDelay = 500 * time.Millisecond
)

// Bounds on one revision's file listing. The listing is held in memory and
// recorded in one transaction, so it has to end somewhere. The Hub's largest
// repositories list a few hundred thousand files, in pages of 1,000 entries
// of about 250 bytes each (some 250 KB a page). These bounds are several
// times that; a listing past one of them is refused, not cut short.
const (
	// maxListingFiles is how many files one revision may list.
	maxListingFiles = 1_000_000
	// maxListingPages is how many pages of a file listing are followed.
	maxListingPages = 10_000
	// maxListingPageBytes is the most that is read of one page.
	maxListingPageBytes = 16 << 20
	// maxListingBytes is the most that is read of all the pages together:
	// a million files at about 500 bytes each.
	maxListingBytes = 512 << 20
)

// listingBounds are the bounds a file listing is held to. The zero value
// means the constants above; tests set smaller ones.
type listingBounds struct {
	files, pages, pageBytes, bytes int64
}

func (b listingBounds) orDefault() listingBounds {
	if b == (listingBounds{}) {
		return listingBounds{files: maxListingFiles, pages: maxListingPages, pageBytes: maxListingPageBytes, bytes: maxListingBytes}
	}
	return b
}

// bounded reads at most limit bytes of r. Unlike io.LimitReader it does not
// end quietly at the bound: an answer that goes on past it is an error, so
// a document cut short is never taken for the whole of it.
type bounded struct {
	r     io.Reader
	left  int64
	read  int64
	limit int64
	what  string
}

func newBounded(r io.Reader, limit int64, what string) *bounded {
	return &bounded{r: r, left: limit, limit: limit, what: what}
}

func (b *bounded) Read(p []byte) (int, error) {
	if b.left <= 0 {
		// The bound is reached. An answer that ends here is within it.
		var one [1]byte
		n, err := b.r.Read(one[:])
		if n > 0 {
			return 0, fmt.Errorf("the upstream's %s is larger than the %s this registry reads", b.what, kit.HumanBytes(b.limit))
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	b.read += int64(n)
	return n, err
}

// get fetches rawURL, following redirects itself, one hop at a time, so
// that each hop is checked before it is contacted:
//
//   - The token goes only to the configured endpoint's own scheme, host and
//     port. Go's client would also send it to any subdomain of the first
//     host a request went to; a hub's file storage is often exactly that,
//     and has no use for the token.
//   - A hop to any other host is refused if that host is a loopback,
//     private or link-local address (guard.go).
func (u *Upstream) get(ctx context.Context, rawURL string, header http.Header) (*http.Response, error) {
	home, err := url.Parse(u.endpoint())
	if err != nil || home.Host == "" {
		return nil, fmt.Errorf("the upstream address %q is not a URL", u.endpoint())
	}
	target, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	client := *u.client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	for hop := 0; ; hop++ {
		trusted := sameOrigin(home, target)
		hopCtx := ctx
		if !trusted {
			if hopCtx, err = guardHop(ctx, target); err != nil {
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(hopCtx, http.MethodGet, target.String(), nil)
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("User-Agent", "model-delivery-registry")
		if u.Token != "" && trusted {
			req.Header.Set("Authorization", "Bearer "+u.Token)
		}
		// Only the upstream itself is told: a host it redirects to has no
		// use for the chain.
		if via := viaFor(ctx, u.Instance); via != "" && trusted {
			req.Header.Set(ViaHeader, via)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, unavailable{err: fmt.Errorf("reach upstream: %w", err)}
		}
		if !isRedirect(resp.StatusCode) {
			return u.checked(ctx, resp, trusted)
		}
		next, err := resp.Location()
		_ = resp.Body.Close()
		switch {
		case err != nil:
			return nil, fmt.Errorf("upstream answered %d without saying where to go: %w", resp.StatusCode, err)
		case hop == maxRedirects:
			return nil, fmt.Errorf("upstream redirected more than %d times", maxRedirects)
		case next.Scheme != "http" && next.Scheme != "https":
			return nil, fmt.Errorf("%w: it redirected to a %q address", ErrUnsafeUpstream, next.Scheme)
		}
		target = next
	}
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// checked returns resp if it is a success, and otherwise the error it
// stands for. What the upstream wrote in an error body goes to the log and
// never into the error: the error travels back to whoever made the request,
// and the body could be another service's page.
func (u *Upstream) checked(ctx context.Context, resp *http.Response, trusted bool) (*http.Response, error) {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxLoggedErrorBody))
	if u.Log != nil {
		level := slog.LevelWarn
		if resp.StatusCode == http.StatusNotFound {
			level = slog.LevelDebug // an everyday answer to a wrong name
		}
		at := *resp.Request.URL
		at.RawQuery, at.User = "", nil // a signed address carries its grant in the query
		u.Log.Log(ctx, level, "the upstream answered with an error", "status", resp.StatusCode, "url", at.String(), "body", string(body))
	}
	// The one-line reason a hub puts in this header is worth passing on,
	// when it is the configured hub that said it.
	detail := ""
	if trusted {
		detail = strings.TrimSpace(resp.Header.Get("X-Error-Message"))
		if len(detail) > maxErrorDetail {
			detail = detail[:maxErrorDetail]
		}
	}
	if detail != "" {
		detail = ": " + detail
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint := "the repository is private or gated; supply an upstream token that has access"
		if u.Token != "" {
			hint = "the upstream token was rejected or lacks access to this repository"
		}
		return nil, fmt.Errorf("%w (%d): %s", ErrUpstreamAuth, resp.StatusCode, hint)
	case http.StatusNotFound:
		err := fmt.Errorf("%w%s", ErrUpstreamNotFound, detail)
		// A hub says which of the two it did not find. Only the configured
		// hub's word is taken, as with the reason above.
		if trusted && resp.Header.Get("X-Error-Code") == hubCodeRevisionNotFound {
			return nil, missingRevision{err}
		}
		return nil, err
	case http.StatusTooManyRequests:
		return nil, unavailable{err: fmt.Errorf("upstream returned %d%s", resp.StatusCode, detail), status: resp.StatusCode}
	default:
		err := fmt.Errorf("upstream returned %d%s", resp.StatusCode, detail)
		if resp.StatusCode >= http.StatusInternalServerError {
			return nil, unavailable{err: err, status: resp.StatusCode}
		}
		return nil, err
	}
}

// hubCodeRevisionNotFound is the X-Error-Code a hub sends with a "not
// found" for a revision of a repository it has.
const hubCodeRevisionNotFound = "RevisionNotFound"

// unavailable marks a failure that says the upstream itself is not working:
// it could not be reached, it answered with a server error, or it asked the
// registry to slow down. It is what an upstream's breaker counts
// (upstreams.go). status is the status it answered with; 0 when it could not
// be reached. It adds nothing to the message.
type unavailable struct {
	err    error
	status int
}

func (e unavailable) Error() string { return e.err.Error() }
func (e unavailable) Unwrap() error { return e.err }

// missingRevision marks a "not found" for a revision of a repository the
// upstream has: the upstream has the repository and not that branch, tag or
// revision id. errors.Is still finds ErrUpstreamNotFound in it.
type missingRevision struct{ err error }

func (e missingRevision) Error() string { return e.err.Error() }
func (e missingRevision) Unwrap() error { return e.err }

// apiRepo is the address in the hub's API of the repository whose key
// (registry.RepoKey) is key: under /api/models/ for a model and
// /api/datasets/ for a dataset.
func (u *Upstream) apiRepo(key string) string {
	if typ, name := registry.SplitRepoKey(key); typ == registry.TypeDataset {
		return u.endpoint() + "/api/datasets/" + name
	}
	return u.endpoint() + "/api/models/" + key
}

// info resolves a revision (branch, tag or revision id) of the repository
// whose key is repo, upstream.
func (u *Upstream) info(ctx context.Context, repo, revision string) (Info, error) {
	resp, err := u.get(ctx, u.apiRepo(repo)+"/revision/"+url.PathEscape(revision), nil)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(newBounded(resp.Body, maxInfoBytes, "model description"))
	if err != nil {
		return Info{}, fmt.Errorf("read upstream model info: %w", err)
	}
	var doc struct {
		ID  string `json:"id"`
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Info{}, fmt.Errorf("parse upstream model info: %w", err)
	}
	if doc.ID == "" || doc.SHA == "" {
		return Info{}, errors.New("upstream model info has no id or revision")
	}
	return Info{ID: doc.ID, SHA: doc.SHA, Raw: raw}, nil
}

// UpstreamRef is a branch or tag as the upstream lists it.
type UpstreamRef struct {
	Name string
	Kind registry.RefKind
	// SHA is the revision id it points at.
	SHA string
}

// maxRefs is how many branches and tags of one repository are read from
// the upstream; a listing longer than that is refused, not cut short.
const maxRefs = 10000

// refs lists the branches and tags of the repository whose key is repo,
// upstream: branches first, then tags, each in the order the upstream gave
// them. The hub's other kinds of ref (conversions, pull requests) are not
// asked for. A ref whose target is not a revision id makes the whole
// listing an error: it is not what a hub sends.
func (u *Upstream) refs(ctx context.Context, repo string) ([]UpstreamRef, error) {
	resp, err := u.get(ctx, u.apiRepo(repo)+"/refs", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	type listed struct {
		Name         string `json:"name"`
		TargetCommit string `json:"targetCommit"`
	}
	var doc struct {
		Branches []listed `json:"branches"`
		Tags     []listed `json:"tags"`
	}
	if err := json.NewDecoder(newBounded(resp.Body, maxInfoBytes, "list of branches and tags")).Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse upstream refs: %w", err)
	}
	if len(doc.Branches)+len(doc.Tags) > maxRefs {
		return nil, fmt.Errorf("upstream lists more than %d branches and tags", maxRefs)
	}
	var out []UpstreamRef
	for _, group := range []struct {
		kind registry.RefKind
		refs []listed
	}{{registry.KindBranch, doc.Branches}, {registry.KindTag, doc.Tags}} {
		for _, r := range group.refs {
			if !registry.IsSHA(r.TargetCommit) {
				return nil, fmt.Errorf("upstream %s %q points at %q, which is not a 40-character revision id", group.kind, r.Name, r.TargetCommit)
			}
			out = append(out, UpstreamRef{Name: r.Name, Kind: group.kind, SHA: r.TargetCommit})
		}
	}
	return out, nil
}

var nextLinkRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

// tree lists every file in a revision of the repository whose key is repo,
// following the hub's pagination.
func (u *Upstream) tree(ctx context.Context, repo, sha string) ([]Entry, error) {
	home, err := url.Parse(u.endpoint())
	if err != nil {
		return nil, fmt.Errorf("the upstream address %q is not a URL", u.endpoint())
	}
	bound := u.listing.orDefault()
	next := u.apiRepo(repo) + "/tree/" + url.PathEscape(sha) + "?recursive=true&expand=false"
	var out []Entry
	left := bound.bytes
	for pages := int64(0); next != ""; pages++ {
		if pages == bound.pages {
			return nil, fmt.Errorf("upstream file listing goes on past %d pages, more than this registry reads", bound.pages)
		}
		resp, err := u.get(ctx, next, nil)
		if err != nil {
			return nil, err
		}
		var page []struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
			OID  string `json:"oid"`
			LFS  *struct {
				OID  string `json:"oid"`
				Size int64  `json:"size"`
			} `json:"lfs"`
		}
		body := newBounded(resp.Body, bound.pageBytes, "file listing page")
		if left < bound.pageBytes {
			// The last of the bound on the whole listing; a breach names that.
			body = newBounded(resp.Body, left, "file listing")
			body.limit = bound.bytes
		}
		err = json.NewDecoder(body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("parse upstream file listing: %w", err)
		}
		left -= body.read
		for _, e := range page {
			if e.Type != "file" {
				continue
			}
			if int64(len(out)) == bound.files {
				return nil, fmt.Errorf("upstream file listing names more than %d files, more than this registry records for one revision", bound.files)
			}
			entry := Entry{Path: e.Path, Size: e.Size, OID: e.OID}
			if e.LFS != nil {
				entry.LFSSHA256 = e.LFS.OID
				entry.Size = e.LFS.Size
			}
			// A negative size would read as "not known" further on, and
			// escape every bound on what is fetched.
			if entry.Size < 0 || e.Size < 0 {
				return nil, errors.New("upstream file listing gives a file a negative size")
			}
			out = append(out, entry)
		}
		next = ""
		if m := nextLinkRe.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
			ref, err := resp.Request.URL.Parse(m[1])
			if err != nil {
				return nil, fmt.Errorf("parse upstream pagination link: %w", err)
			}
			// A listing continues where it began. The next page is an API
			// call, sent with the token, so it goes nowhere else.
			if !sameOrigin(home, ref) {
				return nil, fmt.Errorf("%w: its file listing continues on another host, %s", ErrUnsafeUpstream, ref.Host)
			}
			next = ref.String()
		}
	}
	return out, nil
}

// open streams a file's content. repo is the repository's key, which is
// also the path the hub serves its files under (registry.RepoKey). If the
// connection drops part-way the returned reader reconnects and continues
// from where it stopped.
func (u *Upstream) open(ctx context.Context, repo, sha, path string) io.ReadCloser {
	return u.openFile(ctx, repo, sha, path, false)
}

// openFile is open. With failFast, a first connection that fails is not
// retried: the caller has another upstream to ask. Once the file has begun
// to arrive, a dropped connection is resumed either way.
func (u *Upstream) openFile(ctx context.Context, repo, sha, path string, failFast bool) io.ReadCloser {
	fileURL := u.endpoint() + "/" + repo + "/resolve/" + sha + "/" + kit.EscapePath(path)
	return &resumeReader{ctx: ctx, backoff: u.retryWait, failFast: failFast, open: func(offset int64) (io.ReadCloser, error) {
		h := http.Header{"Accept-Encoding": {"identity"}}
		if offset > 0 {
			h.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		resp, err := u.get(ctx, fileURL, h)
		if err != nil {
			return nil, err
		}
		if offset > 0 && resp.StatusCode != http.StatusPartialContent {
			// The server ignored the range and is sending the whole file
			// again: skip what we already have.
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("skip to resume offset: %w", err)
			}
		}
		return resp.Body, nil
	}}
}

type resumeReader struct {
	ctx     context.Context
	open    func(offset int64) (io.ReadCloser, error)
	cur     io.ReadCloser
	offset  int64
	resumes int
	// backoff, when set, replaces the growing wait between reconnections.
	// Only tests set it, to not spend seconds waiting.
	backoff time.Duration
	// failFast gives up on a first connection that fails, without retrying;
	// opened is set once a connection has succeeded.
	failFast, opened bool
}

func (r *resumeReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			body, err := r.open(r.offset)
			if err != nil {
				if (r.failFast && !r.opened) || !r.retryable(err) {
					return 0, err
				}
				continue
			}
			r.cur, r.opened = body, true
		}
		n, err := r.cur.Read(p)
		r.offset += int64(n)
		if err == nil || ended(err) {
			return n, err
		}
		_ = r.cur.Close()
		r.cur = nil
		if !r.retryable(err) {
			return n, err
		}
		if n > 0 {
			return n, nil
		}
	}
}

// retryable decides whether to reconnect after err, waiting first if so.
func (r *resumeReader) retryable(err error) bool {
	if r.ctx.Err() != nil || r.resumes >= maxResumes ||
		errors.Is(err, ErrUpstreamNotFound) || errors.Is(err, ErrUpstreamAuth) || errors.Is(err, ErrUnsafeUpstream) {
		return false
	}
	r.resumes++
	wait := r.backoff
	if wait == 0 {
		wait = time.Duration(r.resumes) * resumeDelay
	}
	select {
	case <-r.ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

func (r *resumeReader) Close() error {
	if r.cur == nil {
		return nil
	}
	err := r.cur.Close()
	r.cur = nil
	return err
}

// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// EventKind says what a line of mirror progress reports.
type EventKind string

// The lines of a mirror's progress, in the order they are sent: one start,
// a file for each file, then done or error. A mirror of every ref sends a
// start and the files of each revision it fetches, a ref line for each ref,
// and one done line at the end.
const (
	EventStart EventKind = "start"
	EventFile  EventKind = "file"
	EventRef   EventKind = "ref"
	EventDone  EventKind = "done"
	EventError EventKind = "error"
)

// FileStatus says how a file's content came to be stored.
type FileStatus string

// How a mirrored file was obtained.
const (
	// StatusDownloaded: fetched from the upstream and verified.
	StatusDownloaded FileStatus = "downloaded"
	// StatusReused: its bytes were already stored.
	StatusReused FileStatus = "reused"
)

// Event is one line of mirror progress.
type Event struct {
	Event EventKind `json:"event"`
	Repo  string    `json:"repo,omitempty"`
	// RepoType is the type of Repo, on the start and done lines; absent for
	// a model.
	RepoType registry.RepoType `json:"repo_type,omitzero"`
	SHA      string            `json:"sha,omitempty"`
	Ref      string            `json:"ref,omitempty"`
	Path     string            `json:"path,omitempty"`
	// Status of a file event.
	Status          FileStatus `json:"status,omitempty"`
	Size            int64      `json:"size,omitempty"`
	Files           int        `json:"files,omitempty"`
	Bytes           int64      `json:"bytes,omitempty"`
	DownloadedBytes int64      `json:"downloaded_bytes,omitempty"`
	ReusedBytes     int64      `json:"reused_bytes,omitempty"`
	Error           string     `json:"error,omitempty"`
	// Kind, Outcome, Previous and Detail describe one ref on a ref line of
	// a mirror of refs (see RefResult).
	Kind     registry.RefKind `json:"kind,omitempty"`
	Outcome  RefOutcome       `json:"outcome,omitempty"`
	Previous string           `json:"previous,omitempty"`
	Detail   string           `json:"detail,omitempty"`
}

// eventLine is Event without its MarshalJSON method: every field is left
// out when it is empty.
type eventLine Event

// MarshalJSON writes e as its line of progress. A field that is empty is
// left out, except on a done line. There the totals are always sent, as
// zero is an answer (nothing downloaded, nothing reused), and so is the
// ref, which is empty when the revision was asked for by its id.
func (e Event) MarshalJSON() ([]byte, error) {
	if e.Event != EventDone {
		return json.Marshal(eventLine(e))
	}
	return json.Marshal(struct {
		eventLine
		Ref             string `json:"ref"`
		Files           int    `json:"files"`
		Bytes           int64  `json:"bytes"`
		DownloadedBytes int64  `json:"downloaded_bytes"`
		ReusedBytes     int64  `json:"reused_bytes"`
	}{eventLine(e), e.Ref, e.Files, e.Bytes, e.DownloadedBytes, e.ReusedBytes})
}

// Result is what a finished mirror did.
type Result struct {
	// Repo is the key (registry.RepoKey) the revision was recorded under:
	// the upstream's name for a model, "datasets/" and its name for a
	// dataset.
	Repo string
	SHA  string
	// Ref is the branch or tag that now points at the revision; empty when the
	// revision was asked for by id.
	Ref   string
	Files int
	// Bytes is the size of the revision: DownloadedBytes that were fetched
	// plus ReusedBytes that were already stored.
	Bytes           int64
	DownloadedBytes int64
	ReusedBytes     int64
}

// doneEvent is the last line of a successful mirror's progress.
func (r Result) doneEvent() Event {
	name, typ := eventRepo(r.Repo)
	return Event{Event: EventDone, Repo: name, RepoType: typ, SHA: r.SHA, Ref: r.Ref, Files: r.Files,
		Bytes: r.Bytes, DownloadedBytes: r.DownloadedBytes, ReusedBytes: r.ReusedBytes}
}

// eventRepo is how a progress line names the repository with key key: by
// its name, with the type set only for a dataset. A model's lines are what
// they were before datasets existed, down to the Go value.
func eventRepo(key string) (string, registry.RepoType) {
	typ, name := registry.SplitRepoKey(key)
	if typ.IsZero() {
		return name, ""
	}
	return name, typ
}

// DefaultConcurrency is how many files a mirror fetches at once unless
// told otherwise.
const DefaultConcurrency = 4

// defaultRevision is what a mirror copies when no revision is named.
const defaultRevision = "main"

// maxStoredInfo is the largest upstream model description kept with a
// revision. It is provenance, shown back by the model info route; a larger
// one is not stored at all, so a revision's metadata stays small whatever
// the upstream sends.
const maxStoredInfo = 1 << 20

// target is the ref a mirrored revision is recorded under: the branch it
// moves, or the tag it creates. The zero value is neither, for a revision
// asked for by its id.
type target struct {
	name string
	kind registry.RefKind
}

// branch is the branch the revision moves, if any.
func (t target) branch() string {
	if t.kind == registry.KindBranch {
		return t.name
	}
	return ""
}

// tags is the tags the revision is given, if any.
func (t target) tags() []string {
	if t.kind == registry.KindTag {
		return []string{t.name}
	}
	return nil
}

// TagMovedError reports that an upstream tag names another revision than
// the registry's tag of the same name. Tags never move here, so the
// registry's tag stays where it is. errors.Is finds registry.ErrConflict in
// it.
type TagMovedError struct {
	Repo, Tag string
	// Local is the revision the registry's tag names; Upstream the one the
	// upstream's tag names now.
	Local, Upstream string
}

func (e *TagMovedError) Error() string {
	return fmt.Sprintf("tag %q of %s has moved upstream, from %s to %s; the registry's tag stays at %s, because a tag never moves here",
		e.Tag, e.Repo, e.Local, e.Upstream, e.Local)
}

// Is makes errors.Is(err, registry.ErrConflict) hold.
func (e *TagMovedError) Is(target error) bool { return target == registry.ErrConflict }

// Plan is a resolved upstream revision, ready to be copied.
type Plan struct {
	// set is the upstreams the revision's files are fetched from, and from
	// the one that gave the listing, which is asked first.
	set  *Upstreams
	from member
	// up is from's upstream: the one the listing came from.
	up       *Upstream
	revision string
	// target is where the revision is recorded: under the branch or tag it
	// was asked for by, as the upstream classes that name.
	target target
	// Repo is the key (registry.RepoKey) the revision is recorded under:
	// the upstream's canonical name, of the type that was asked for.
	Repo string
	// Type is the repository's type.
	Type    registry.RepoType
	Info    Info
	Entries []Entry
}

// Prepare resolves repo@revision upstream and lists its files. repo is a
// repository key (registry.RepoKey), so a dataset is asked for as
// "datasets/namespace/name". Nothing is written locally, so callers can
// report upstream errors before committing to a long transfer.
func Prepare(ctx context.Context, up *Upstream, repo, revision string) (*Plan, error) {
	return PrepareFrom(ctx, Single(up), repo, revision)
}

// PrepareFrom is Prepare from the first of the upstreams that has the
// revision (upstreams.go has the rules, including the one for names). The
// listing is taken whole from that upstream.
func PrepareFrom(ctx context.Context, set *Upstreams, repo, revision string) (*Plan, error) {
	if err := registry.ValidateRepoKey(repo); err != nil {
		return nil, err
	}
	rt, err := set.route(ctx, set.reg, repo)
	if err != nil {
		return nil, err
	}
	if len(rt.names) == 0 {
		return nil, set.unasked(rt)
	}
	plan, err := set.prepare(ctx, rt.names, repo, revision)
	return plan, set.explain(rt, err)
}

// prepare is PrepareFrom, asking the upstreams in the given order.
func (s *Upstreams) prepare(ctx context.Context, order []member, repo, revision string) (*Plan, error) {
	if err := registry.ValidateRepoKey(repo); err != nil {
		return nil, err
	}
	if revision == "" {
		revision = defaultRevision
	}
	// The first upstream that has the repository is authoritative for its
	// names: one that has it and not the name settles it. Any upstream may
	// answer for a revision id.
	var stop stopRule
	if !registry.IsSHA(revision) {
		stop = func(err error) bool { return errors.As(err, new(missingRevision)) }
	}
	var plan *Plan
	from, err := s.try(ctx, order, repo+"@"+revision, stop, func(m member) (err error) {
		plan, err = prepareAt(ctx, m.up, repo, revision)
		return err
	})
	if err != nil {
		return nil, err
	}
	plan.set, plan.from, plan.up = s, from, from.up
	s.provided(from.pos, ServedListing)
	return plan, nil
}

// prepareAt resolves repo@revision at one upstream and lists its files.
func prepareAt(ctx context.Context, up *Upstream, repo, revision string) (*Plan, error) {
	typ, _ := registry.SplitRepoKey(repo)
	// Everything that can fail from here on is the upstream's doing: it
	// could not be reached, or what it answered cannot be mirrored.
	info, err := up.info(ctx, repo, revision)
	if err != nil {
		return nil, blame(err)
	}
	// The hub answers with the canonical id, which can differ from what was
	// asked for after a rename. Store under the canonical one.
	if err := registry.ValidateRepoName(info.ID); err != nil {
		return nil, blame(fmt.Errorf("upstream repository id %q is not supported: %w", info.ID, err))
	}
	if !registry.IsSHA(info.SHA) {
		return nil, blame(fmt.Errorf("upstream revision id %q is not a 40-character hash", info.SHA))
	}
	key := registry.RepoKey(typ, info.ID)
	entries, err := up.tree(ctx, key, info.SHA)
	if err != nil {
		return nil, blame(err)
	}
	if len(entries) == 0 {
		return nil, blame(fmt.Errorf("upstream revision %s has no files", info.SHA))
	}
	for _, e := range entries {
		if err := registry.ValidatePath(e.Path); err != nil {
			return nil, blame(err)
		}
	}
	plan := &Plan{revision: revision, Repo: key, Type: typ, Info: info, Entries: entries}
	if !registry.IsSHA(revision) {
		kind, err := refKind(ctx, up, key, revision)
		if err != nil {
			return nil, blame(err)
		}
		plan.target = target{name: revision, kind: kind}
	}
	return plan, nil
}

// refKind asks the upstream whether name is a branch or a tag of the
// repository whose key is key. A hub that lists no refs at all (it answers
// "not found" for the listing) is taken to mean a branch, which is what a
// name was recorded as before tags were told apart.
func refKind(ctx context.Context, up *Upstream, key, name string) (registry.RefKind, error) {
	refs, err := up.refs(ctx, key)
	if errors.Is(err, ErrUpstreamNotFound) {
		return registry.KindBranch, nil
	}
	if err != nil {
		return "", err
	}
	// A branch wins over a tag of the same name, as it does when the hub
	// resolves the name.
	kind := registry.KindBranch
	for _, r := range refs {
		if r.Name == name {
			if r.Kind == registry.KindBranch {
				return registry.KindBranch, nil
			}
			kind = registry.KindTag
		}
	}
	return kind, nil
}

// Upstream is the address of the upstream the plan's listing came from, as
// it is recorded and shown: with any password in it masked. The requests
// themselves use the address as configured.
func (p *Plan) Upstream() string { return kit.RedactPasswords(p.up.endpoint()) }

// UpstreamPosition is that upstream's place in the list, from 1.
func (p *Plan) UpstreamPosition() int { return p.from.pos }

// storedInfo is the upstream's model description as it is kept with the
// revision: all of it, or none when it is over maxStoredInfo.
func (p *Plan) storedInfo() string {
	if len(p.Info.Raw) > maxStoredInfo {
		return ""
	}
	return string(p.Info.Raw)
}

// Bytes is the total size of the revision's files.
func (p *Plan) Bytes() int64 {
	var n int64
	for _, e := range p.Entries {
		n += e.Size
	}
	return n
}

// Execute copies the plan into reg and records the revision under its
// upstream id. Files whose bytes are already stored are not fetched again.
// The revision only becomes visible once every file is stored and verified.
//
// concurrency is how many files are fetched at once; below 1 means
// DefaultConcurrency. progress, when not nil, is called from several
// goroutines with a start event, one event per file, and a done event once
// the revision is recorded. A failure is the returned error, never an
// event: reporting it is the caller's business.
func (p *Plan) Execute(ctx context.Context, reg *registry.Registry, concurrency int, progress func(Event)) (Result, error) {
	return p.ExecuteWith(ctx, reg, Options{Concurrency: concurrency, Progress: progress})
}

// Slot waits for permission to make one request of the upstream and
// returns the function that gives it back. It fails only when ctx ends.
type Slot func(ctx context.Context) (release func(), err error)

// Options are how a mirror shares the upstream with other work.
type Options struct {
	// Concurrency is how many files are fetched at once; below 1 means
	// DefaultConcurrency.
	Concurrency int
	// Progress, when not nil, receives the progress lines, from several
	// goroutines.
	Progress func(Event)
	// FileSlot, when not nil, is held for each file while it is fetched or
	// looked up, so that the mirror never has more files in flight than it
	// is given slots, however high Concurrency is.
	FileSlot Slot
	// ListingSlot, when not nil, is held for each request of the upstream's
	// API: a revision's description, its file listing, the refs.
	ListingSlot Slot
	// Describe, when not nil, is what MirrorRefs reports a failed ref's
	// error as (RefResult.Detail); nil uses the error's text.
	Describe func(error) string
	// Rebound, when not nil, is told when the mirror binds the repository
	// to another upstream than the one it was recorded from (route.go).
	Rebound func(Rebinding)
}

// hold runs work with a slot from slot, or without one when slot is nil.
func hold(ctx context.Context, slot Slot, work func() error) error {
	if slot != nil {
		release, err := slot(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	return work()
}

// ExecuteWith is Execute with the options given in full.
func (p *Plan) ExecuteWith(ctx context.Context, reg *registry.Registry, opt Options) (Result, error) {
	progress, concurrency := opt.Progress, opt.Concurrency
	if progress == nil {
		progress = func(Event) {}
	}
	if concurrency < 1 {
		concurrency = DefaultConcurrency
	}
	repo, sha := p.Repo, p.Info.SHA
	// A tag never moves here. An upstream tag that now names another
	// revision is refused before anything is fetched.
	if tag := p.target.tags(); len(tag) == 1 {
		held, err := reg.Ref(ctx, repo, tag[0])
		switch {
		case errors.Is(err, registry.ErrRevisionNotFound), errors.Is(err, registry.ErrRepoNotFound):
		case err != nil:
			return Result{}, err
		case held.Kind == registry.KindTag && held.SHA != sha:
			return Result{}, &TagMovedError{Repo: repo, Tag: tag[0], Local: held.SHA, Upstream: sha}
		}
	}
	rt, err := p.set.route(ctx, reg, repo)
	if err != nil {
		return Result{}, err
	}
	if !rt.mayName(p.from.pos) {
		return Result{}, rt.notTheOwner(p.from)
	}
	if err := p.set.bind(ctx, reg, rt, p.from, opt.Rebound); err != nil {
		return Result{}, err
	}
	if len(rt.files) == 0 {
		return Result{}, p.set.unasked(rt)
	}
	order := startAt(rt.files, p.from.pos)
	name, typ := eventRepo(repo)
	progress(Event{Event: EventStart, Repo: name, RepoType: typ, SHA: sha, Files: len(p.Entries), Bytes: p.Bytes()})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	files := make([]registry.File, len(p.Entries))
	var (
		mu         sync.Mutex
		firstErr   error
		downloaded int64
		reused     int64
		wg         sync.WaitGroup
	)
	jobs := make(chan int)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				e := p.Entries[i]
				var f registry.File
				var fetched bool
				err := hold(ctx, opt.FileSlot, func() (err error) {
					f, fetched, err = p.set.ensureBlob(ctx, order, reg, repo, sha, e, nil, nil)
					return err
				})
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("%s: %w", e.Path, err)
						cancel()
					}
					mu.Unlock()
					continue
				}
				files[i] = f
				status := StatusReused
				if fetched {
					status = StatusDownloaded
					downloaded += f.Size
				} else {
					reused += f.Size
				}
				mu.Unlock()
				progress(Event{Event: EventFile, Path: e.Path, Size: f.Size, Status: status})
			}
		}()
	}
feed:
	for i := range p.Entries {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return Result{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	in := registry.CommitInput{
		Repo:         repo,
		SHA:          sha,
		Source:       registry.SourceMirror,
		Upstream:     p.Upstream(),
		UpstreamInfo: p.storedInfo(),
		Message:      "Mirrored from " + p.Upstream(),
		Files:        files,
		// A named revision becomes a local ref pointing at the same id, so
		// "main" keeps working offline: a branch for an upstream branch and
		// a tag for an upstream tag. A raw revision id is recorded as is.
		Branch: p.target.branch(),
		Tags:   p.target.tags(),
	}
	// The revision may already be recorded, perhaps by pull-through with
	// some files still to fetch. Every file is stored now, so the registry
	// completes it and moves the branch, in one transaction. Only when it
	// holds no such revision is this a new one to record whole; any other
	// failure is the mirror's failure.
	_, err = reg.CompleteRevision(ctx, registry.CompleteInput{
		Repo: repo, SHA: sha, Branch: in.Branch, Tags: in.Tags, Upstream: in.Upstream, Files: files,
	})
	if errors.Is(err, registry.ErrRevisionNotFound) {
		_, err = reg.Commit(ctx, in)
	}
	if err != nil {
		return Result{}, err
	}
	res := Result{Repo: repo, SHA: sha, Ref: p.target.name, Files: len(files),
		Bytes: downloaded + reused, DownloadedBytes: downloaded, ReusedBytes: reused}
	progress(res.doneEvent())
	return res, nil
}

func (p *Plan) lazyInput(branch string) registry.LazyInput {
	files := make([]registry.File, len(p.Entries))
	for i, e := range p.Entries {
		files[i] = registry.File{Path: e.Path, Size: e.Size, GitOID: e.OID, LFS: e.LFSSHA256 != "", SHA256: e.LFSSHA256}
	}
	return registry.LazyInput{
		Repo: p.Repo, Branch: branch, SHA: p.Info.SHA, Files: files,
		Upstream: p.Upstream(), UpstreamInfo: p.storedInfo(), Message: "Mirrored from " + p.Upstream(),
	}
}

// RecordLazy records the revision from its upstream file listing without
// fetching any content. Every file is listed with its size and digest;
// FetchFile brings in one file's bytes when it is first wanted.
//
// This is what pull-through calls, on a reader's request, so it only ever
// records into a repository that is new or that came from an upstream; for
// one created in this registry it fails with registry.ErrLocalRepo.
func (p *Plan) RecordLazy(ctx context.Context, reg *registry.Registry) (registry.Commit, error) {
	rt, err := p.set.route(ctx, reg, p.Repo)
	if err != nil {
		return registry.Commit{}, err
	}
	if !rt.mayName(p.from.pos) {
		return registry.Commit{}, rt.notTheOwner(p.from)
	}
	in := p.lazyInput(p.target.branch())
	in.Tags = p.target.tags()
	in.OnlyFromUpstream = true
	return reg.CommitLazy(ctx, in)
}

// FetchFile fetches the content of one pending file of revision c from up,
// verifies it against the digest recorded for it, and marks it stored.
func FetchFile(ctx context.Context, up *Upstream, reg *registry.Registry, c registry.Commit, f registry.File) error {
	_, err := FetchFileFollowed(ctx, up, reg, c, f, nil)
	return err
}

// FetchFileFollowed is FetchFile with a tail on the download, so the
// caller's readers can follow the bytes while they arrive (blob.Tail says
// what such a reader may rely on). The tail is used only if the content has
// to be downloaded; ending it is the caller's business either way.
//
// downloaded reports whether the content came from the upstream now, and
// not from a blob the registry already stored.
func FetchFileFollowed(ctx context.Context, up *Upstream, reg *registry.Registry, c registry.Commit, f registry.File, tail *blob.Tail) (downloaded bool, err error) {
	return FetchFileFrom(ctx, Single(up), reg, c, f, tail)
}

// FetchFileFrom is FetchFileFollowed from the upstreams: first the one the
// revision's listing came from (c.Upstream), then the others in order. The
// content is verified against the digest recorded for the file whichever
// upstream sends it. Once bytes of a followed download have reached the
// tail, a failure is final: no other upstream is asked for the rest.
func FetchFileFrom(ctx context.Context, set *Upstreams, reg *registry.Registry, c registry.Commit, f registry.File, tail *blob.Tail) (downloaded bool, err error) {
	return FetchFileWatched(ctx, set, reg, c, f, tail, nil)
}

// FetchFileWatched is FetchFileFrom with progress, when not nil, following
// the bytes as they are read from the upstream.
func FetchFileWatched(ctx context.Context, set *Upstreams, reg *registry.Registry, c registry.Commit, f registry.File, tail *blob.Tail, progress *Progress) (downloaded bool, err error) {
	e := Entry{Path: f.Path, Size: f.Size, OID: f.GitOID}
	if f.LFS {
		e.LFSSHA256 = f.SHA256
	}
	rt, err := set.route(ctx, reg, c.Key())
	if err != nil {
		return false, err
	}
	if len(rt.files) == 0 {
		return false, set.unasked(rt)
	}
	got, downloaded, err := set.ensureBlob(ctx, startAt(rt.files, set.Position(c.Upstream)), reg, c.Key(), c.SHA, e, tail, progress)
	if err != nil {
		return false, err
	}
	return downloaded, reg.Fulfil(ctx, c, f.Path, got.SHA256)
}

// Progress follows a file download as it is read from the upstream, for a
// caller that watches for one that has stopped moving. Its zero value is
// ready to use, and a nil *Progress follows nothing.
type Progress struct {
	read atomic.Int64
	done atomic.Bool
}

// Read is how many bytes have been read from the upstream so far, by every
// attempt together.
func (p *Progress) Read() int64 {
	if p == nil {
		return 0
	}
	return p.read.Load()
}

// Done reports whether the upstream has sent the whole file in the attempt
// under way: what is left (verifying, storing, recording) reads nothing
// more from it, however long it takes.
func (p *Progress) Done() bool { return p != nil && p.done.Load() }

// follow starts an attempt, reading from r.
func (p *Progress) follow(r io.Reader) io.Reader {
	if p == nil {
		return r
	}
	p.done.Store(false)
	return progressReader{r: r, p: p}
}

type progressReader struct {
	r io.Reader
	p *Progress
}

func (r progressReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.p.read.Add(int64(n))
	if errors.Is(err, io.EOF) {
		r.p.done.Store(true)
	}
	return n, err
}

// peekBytes is how much of a followed download is read from an upstream
// before the bytes are staged, to learn that it is sending the file.
const peekBytes = 32 << 10

// ensureBlob makes sure one upstream file's bytes are stored, downloading
// and verifying them only if they are not already present, from the
// upstreams in order. repo is the repository's key. tail, when not nil,
// follows the download, and so does progress.
func (s *Upstreams) ensureBlob(ctx context.Context, order []member, reg *registry.Registry, repo, sha string, e Entry, tail *blob.Tail, progress *Progress) (registry.File, bool, error) {
	f := registry.File{Path: e.Path, GitOID: e.OID, LFS: e.LFSSHA256 != ""}
	want := blob.Expect{Size: e.Size, Tail: tail}
	if f.LFS {
		if !blob.ValidDigest(e.LFSSHA256) {
			return f, false, blame(fmt.Errorf("upstream lists a malformed sha256 %q", e.LFSSHA256))
		}
		// For LFS files the hub publishes the SHA-256 of the content.
		want.SHA256 = e.LFSSHA256
		// Reusing a stored blob marks it as just used, as a push does, so
		// garbage collection cannot remove it while this revision is still
		// being put together.
		if info, ok, err := reg.TouchBlob(ctx, e.LFSSHA256); err != nil {
			return f, false, err
		} else if ok {
			f.SHA256, f.Size = info.SHA256, info.Size
			return f, false, nil
		}
	} else {
		// For regular files the listed id is the git blob id of the content:
		// a SHA-1, and the only digest the upstream publishes for them. That
		// is enough to check a download against, but not to pick out stored
		// content by, since anyone with the write role chooses what is
		// stored. So a stored blob stands in only if a mirrored revision
		// already uses it, meaning it once came from an upstream under this
		// same id. Otherwise the file is downloaded; such files are small.
		want.GitOID = e.OID
		if info, ok, err := reg.FindMirroredBlob(ctx, e.OID, e.Size); err != nil {
			return f, false, err
		} else if ok {
			if _, _, err := reg.TouchBlob(ctx, info.SHA256); err != nil {
				return f, false, err
			}
			f.SHA256, f.Size = info.SHA256, info.Size
			return f, false, nil
		}
	}
	// staged is set once bytes of a followed download may have reached the
	// tail: from then on a failure is not taken to another upstream.
	staged := false
	last := order[len(order)-1].pos
	from, err := s.try(ctx, order, repo+"@"+sha+": "+e.Path, func(error) bool { return staged }, func(m member) error {
		// Two things can fail below, and they are told apart: reading from
		// the upstream (marked by blamedBody) or content that is not what
		// it listed is the upstream's failure; staging and recording the
		// bytes is ours.
		more := m.pos != last
		opened := blamedBody{m.up.openFile(ctx, repo, sha, e.Path, more)}
		defer func() { _ = opened.Close() }()
		body := progress.follow(opened)
		src := body
		if tail != nil && more {
			// A follower may be sent the bytes as they are staged, so the
			// upstream has to be sending the file before staging begins: a
			// failure before the first byte can still go to the next one.
			buf := make([]byte, peekBytes)
			n, err := io.ReadAtLeast(body, buf, 1)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			src = io.MultiReader(bytes.NewReader(buf[:n]), body)
		}
		staged = tail != nil
		info, err := reg.PutBlob(ctx, src, want)
		if errors.Is(err, blob.ErrMismatch) {
			err = blame(err)
		}
		if err != nil {
			return err
		}
		f.SHA256, f.Size = info.SHA256, info.Size
		return nil
	})
	if err != nil {
		return f, false, err
	}
	s.provided(from.pos, ServedFile)
	return f, true, nil
}

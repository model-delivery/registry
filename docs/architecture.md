# Architecture

The registry is one Go process and one data directory. There is no
database server, queue, or second service to run. The one thing that can
live outside the data directory is the model files themselves, which can
be kept in an S3-compatible bucket instead of on local disk.

```
              huggingface_hub, transformers, hf CLI        modelctl          browser
                             |                                |                 |
                             v                                v                 v
        +------------------------------------------------------------------------------+
        |  internal/server      one HTTP handler                                       |
        |    server.go       the route table, the access gate, how errors are written  |
        |    hf.go           Hugging Face downloads    /api/{models,datasets}/...      |
        |    hfupload.go     Hugging Face uploads      preupload, lfs batch, commit    |
        |    pullthrough.go  fetching from upstream what a client asks for             |
        |    sync.go         keeping followed repositories up to date with upstream    |
        |    stream.go       sending a file to clients while it is fetched             |
        |    api.go          registry REST API         /api/v1/...                     |
        |    backup.go       metadata backups          /api/v1/backups...              |
        |    ui.go           web UI                    /  /ui/...                      |
        |    limits.go       bounds on the size and time of request bodies             |
        |    metrics.go      what all of the above did, counted        /metrics        |
        +------------------------------------------------------------------------------+
                             |                                |
                             v                                v
        +-------------------------------------+   +------------------------------+
        |  internal/registry                  |   |  internal/mirror             |
        |  repositories, revisions, refs,     |<--|  reads upstream hubs, in order|
        |  tokens, backups, verify (SQLite)   |   |  verifies, records a revision|
        +-------------------------------------+   +------------------------------+
                             |
                             v
        +-------------------------------------+
        |  internal/blob                      |
        |  content-addressed file store,      |
        |  on local disk or in an S3 bucket   |
        +-------------------------------------+
```

`internal/cli` is the `modelctl` command line and `internal/client` is the
Go client it uses: each client command is one call on the client. The
server never calls the client; they share only the HTTP API.

Four small packages sit beside these. `internal/datadir` is the one place
that names the files and directories of the data directory. `internal/kit`
holds the few helpers more than one package needs and imports only the
standard library, which is what lets the client use it. `internal/metrics`
keeps counters, gauges and histograms and writes them in the Prometheus
text format; it too is standard library only (see [Metrics](#metrics)).
`internal/regtest` is test helpers.

## Data directory

```
data/
  registry.db              SQLite: repositories, revisions, files, pending files,
                           refs, tokens (and its write-ahead log beside it)
  blobs/sha256/ab/abcd...  one file per unique content, named by its SHA-256
  backups/registry-*.db    metadata backups
  tmp/                     uploads being received, snapshots being taken
```

With S3 storage, `blobs/` and `backups/` are absent: the same
`sha256/ab/abcd...` and `backups/...` names are object keys in the bucket.
`registry.db` and `tmp/` stay local.

The tables of `registry.db` are `repos`, `commits` (revisions), `files`
(one row per file of a revision, pointing at a blob), `pending_files`
(files a revision lists whose content has not been fetched; see
[Pull-through caching](#pull-through-caching)), `refs`, `blobs` (what is
stored, and when it was last written or asked about), `follows` (followed
repositories and how their last checks went) and `tokens`.

### Models and datasets

A repository is a model or a dataset, and its type is part of its
identity: `repos` is unique on `(type, name)`, so a model `acme/x` and a
dataset `acme/x` are two repositories, with their own revisions, refs and
files. Everything below the repository (revisions, refs, files, pending
files, blobs) is the same for both. Blobs are shared: a file that a model
and a dataset both contain is stored once, and deleting either leaves it
for the other.

Inside `internal/registry` a repository is addressed by its *key*, the
path the Hub gives it in URLs: `acme/x` for the model and
`datasets/acme/x` for the dataset (`registry.RepoKey`). A key of two
segments is always a model, so a model whose namespace is literally
`datasets`, recorded before that namespace was reserved, still has its
own key. The type itself is a typed value, `registry.RepoType`, whose
values on the wire and in the database are `model` and `dataset`;
documents leave it out for a model, so model documents read as they
always have.

Every surface serves both types through the same code, with the type
taken from the address. The Hugging Face routes are the Hub's own:
`/api/datasets/...` beside `/api/models/...`, handled by one router
(`hfRepos`), and `/datasets/{id}/resolve/...` beside `/{id}/resolve/...`,
read by one path parser (`parseRootPath`) that both routing and the
metrics use. The registry's API has `/api/v1/datasets` beside
`/api/v1/repos`, registered from one loop over the types; the web UI has
`/ui/dataset/` beside `/ui/repo/`. Mirroring asks the upstream at its
dataset addresses, and pull-through's allow list is matched against the
key, so a pattern written for models never matches a dataset. The Hub's
dataset viewer, a separate service, is not reproduced; see
[compatibility.md](compatibility.md#datasets).

### Schema versions

The database records its layout in SQLite's `user_version`, and opening
it brings an older one up to date before anything reads it. Version 1 is
the original layout, version 2 adds `pending_files`, version 3 adds a
repository's type (SQLite cannot change which columns a table is unique
on, so `repos` is rebuilt, every row copied with its id and made a model),
and version 4 adds `follows`, the list of repositories kept up to date
with their upstream (see [Keeping mirrors up to date](#keeping-mirrors-up-to-date)),
and version 5 adds `commits.upstream`, the upstream each revision's
listing was taken from (see [Several upstreams](#several-upstreams));
revisions recorded before it have none, and their repository's `upstream`
still says where they came from.
All the steps and the new version number are one transaction, run with
foreign keys off on that connection (or dropping the old table would
delete every revision) and checked with `PRAGMA foreign_key_check` before
it commits. An upgrade that is interrupted leaves the database at its old
version, and the next start upgrades it again. A database written by a
newer version is refused.

## Content-addressed storage

Every file's bytes are stored once, under the SHA-256 of the content. A
revision does not contain files; it lists `path -> SHA-256`. So:

- Two revisions that share a 5 GB weights file store it once.
- Two repositories that contain the same file store it once.
- Re-mirroring or re-pushing unchanged content transfers nothing.
- A stored file can always be re-checked against its own name, which is
  what `modelctl verify` does for everything in storage.

Writing a blob (`internal/blob`):

1. Stream the incoming bytes to a file in `tmp/`, hashing as they arrive.
   Nothing is buffered in memory beyond a copy buffer, so file size is
   bounded by disk, not RAM.
2. Compare the result with what the sender declared (SHA-256, size, and for
   mirrored non-LFS files the git blob id). On any mismatch the temporary
   file is deleted and the write fails.
3. Rename the temporary file to its digest path. A rename is atomic, so a
   blob is either fully present under its name or absent; a reader can
   never see a partial file.

Staging can be followed while it runs: a caller that hands `Stage` a
`blob.Tail` gets readers over the temporary file that see the bytes
received so far, and are told when step 2 has passed or that it never
will. Pull-through uses it to send a file while fetching it; it changes
nothing about what is published.

`blob.Store` is a small interface (stage, open, delete, plus the four
methods of `blob.Archive` that keep metadata backups beside the blobs)
with two implementations, and one test suite that both must pass. Opening
a store removes nothing; `modelctl serve` clears what a previous run left
in `tmp/` once, at start (`internal/datadir`, which is also the one place
that names the files and directories of the data directory).

- **`blob.FS`** keeps blobs as files in the data directory, as above.
- **`blob.S3`** keeps them as objects in an S3-compatible bucket, under the
  same `sha256/ab/abcd...` names. An upload is still received and verified
  on local disk first (step 1 and 2), and only then sent to the bucket, as
  a multipart upload when it is large. The object store makes an object
  visible only when the upload completes, which gives the same
  all-or-nothing guarantee as the rename. The cost is local scratch space
  for the largest file being received.

Reading from S3 goes one of two ways. By default the registry opens the
object and streams it, turning client range requests into ranged reads of
the object. With redirects enabled, the registry answers the file request
with a `302` to a signed, time-limited URL for the object, plus the
headers a Hugging Face client needs to identify the file. The client then
downloads straight from the bucket, and the registry carries no file
traffic. The registry still checks the caller's access before it signs.

## Revisions and refs

A **revision** is immutable: an id (40 hex characters), a list of files,
and where it came from. Its id and what it lists (each path, with its size
and digest) never change after it is recorded. The one thing that happens
to a recorded revision is that a file pull-through listed for it, and had
not fetched, gets fetched: its row moves from `pending_files` to `files`
(see [Pull-through caching](#pull-through-caching)). No file of a revision
is ever replaced or removed.

- A mirrored revision keeps the id it has upstream, so pinning a revision
  id works identically against Hugging Face and against the registry.
- A pushed revision gets an id derived from its content, parent, message
  and time.

A **ref** is a name for a revision. Branches move when a new revision is
pushed or mirrored. Tags never move: creating a tag that exists and points
elsewhere is refused.

Recording a revision is one SQLite transaction: the revision, its file
list and its ref updates become visible together or not at all. The
transaction refuses to reference a blob that is not stored, and the
database enforces that with a foreign key.

Pushing content identical to the branch's current revision does not create
a new revision.

## Uploads

A revision is recorded from files that are already stored, so every way of
uploading has the same two steps: store the files, each verified against
its SHA-256, then record a revision that names them. A file the registry
already stores is not sent again.

- **`modelctl push`** uses the registry's own API: `PUT /api/v1/blobs/{sha256}`
  for each file it does not find with `HEAD`, then
  `POST /api/v1/repos/{repo}/commits`.
- **Hugging Face clients** (`hf upload`, `upload_file`, `upload_folder`,
  `create_commit`) drive the steps the Hub defines, in `hfupload.go`. The
  client asks, per file, how to send it (`preupload`). Files up to 10 MiB
  travel inside the commit request, base64-encoded, one JSON line each.
  Larger files use the git-lfs batch protocol: the client names each file
  by its SHA-256 and the registry answers with a signed URL to `PUT` it
  to, or says it is already stored. Then the commit request records the
  revision, merged onto the branch's current files. If the client named
  the revision it started from and the branch has moved since, the commit
  is refused with `412`.

The signed upload URL is the one route that takes model content without a
token in the request, because clients send to it as they would to a hub's
object store. The URL itself is the grant: it is signed with a key made at
server start, names the digest, the size and the token it was issued to,
expires after twelve hours, and stops working when that token is revoked
or loses the write role. It is bound to that one token, not to its name:
a token revoked and then created again under the same name is another
token, and the URLs issued to the first do not work for it. What arrives
is still verified against the digest.

Clients with the `hf_xet` package send large files through the Hub's Xet
protocol, which the registry does not speak; `docs/compatibility.md` says
what that means for users.

## Mirroring

`internal/mirror` copies one upstream revision:

1. Ask the upstream which revision id the requested branch or tag is, and
   list that revision's files. The listing carries a digest for every file:
   a SHA-256 for LFS files, a git blob id for the rest.
2. For each file, skip the download if its content is already stored (see
   below for what counts). Otherwise download it and verify it against
   the digest. A dropped connection is resumed with a range request, up
   to five times per file.
3. Once every file is stored and verified, record the revision under its
   upstream id, with the upstream's model description kept as provenance
   (unless it is over 1 MiB, in which case none is kept). A revision asked
   for by name is recorded under that name as the kind of ref it is
   upstream, which the upstream's refs listing says: a branch as a branch
   and a tag as a tag. (Up to v0.4.1 every name became a branch.) An
   upstream tag that now names another revision than the registry's tag of
   that name is refused before anything is fetched, since tags never move.

A mirror of every ref (`internal/mirror/refs.go`) lists the upstream's
branches and tags and takes each in turn: one the registry already has at
the same revision, with every file stored, is left alone; a new one, or a
branch that has moved, has its revision mirrored as above (or, if that
revision is already stored in full, only the ref recorded); a tag that has
moved upstream and a name that is a branch on one side and a tag on the
other are reported and left; a ref only the registry has stays. Each ref
succeeds or fails on its own.

If any file fails, nothing is recorded. The repository does not appear, or
keeps pointing at its previous revision. Blobs downloaded before the
failure stay, so a retry does not fetch the LFS files again;
`modelctl gc` removes them if the mirror is abandoned. A blob the mirror
reuses is marked as just used, so a `gc` running at the same time leaves
it alone.

**What a file is verified against.** The upstream publishes one digest per
file, and which one depends on how it stores the file:

- A file tracked with LFS (weights, and anything large) has a SHA-256 of
  its content. That is also the name the registry stores it under, so
  "already stored" is a lookup by name.
- A file kept in git itself (configuration, tokenizer files, the model
  card) has only its git blob id, which is a SHA-1 over a short header and
  the content. The registry verifies the download against that, because
  it is the only digest the upstream offers. SHA-1 is no longer collision
  resistant, so this is a weaker check than the one LFS files get: it
  catches corruption and truncation, not someone able to construct two
  files with the same SHA-1 who also controls the upstream copy.

  For the same reason a stored blob stands in for such a file only if a
  mirrored revision already uses it, that is, only if it reached the
  registry from an upstream under this same id. Content that was pushed
  is never matched by git blob id; the file is downloaded instead.

Once stored, every file is named and served by the SHA-256 of what was
actually received, whichever digest it was checked against on arrival.

**Where the upstream can send the registry.** The upstream addresses are
set by the operator when the server starts. They are never taken from a
request, so an API caller cannot make the server fetch from an arbitrary
host. Each upstream's own answers are held to rules as well
(`internal/mirror/guard.go`), and each upstream is held to them on its own,
as if it were the only one:

- An upstream's token is sent to that upstream's scheme, host and port and
  nowhere else: not to wherever a redirect leads, and not to another
  configured upstream.
- The next page of a file listing must be on the host that sent the first.
- How much of what an upstream lists is read is bounded: a revision's file
  listing to 1,000,000 files, 10,000 pages, 16 MiB a page and 512 MiB in
  all, and a description or a list of branches and tags to 32 MiB. The
  largest Hub repositories list a few hundred thousand files. A listing
  past a bound is refused as the upstream's failure, not cut short.
- A redirect to another host is followed, since hubs keep file content on
  separate storage hosts, but not if that host is a loopback, private,
  link-local, unspecified, shared, multicast or reserved address, or an
  IPv6 address that stands for one (NAT64, 6to4); `isLocal` in
  `internal/mirror/guard.go` has the list. The check is made against the
  address the connection is actually opened to, so a host name that
  resolves to a private address is refused too. A configured upstream's
  own address is allowed for that upstream only: to a redirect from
  another upstream it is an address like any other.
- What the upstream writes in the body of an error answer is logged by the
  server and is not included in the error returned to the client.

## Several upstreams

The operator lists the upstreams in order (`mirror.Upstreams`,
`internal/mirror/upstreams.go`), and the server keeps one list for its
lifetime. Every operation that goes upstream takes the list instead of one
hub: `mirror.PrepareFrom` (a revision's description and listing),
`mirror.ListRefsFrom` (a repository's branches and tags),
`mirror.FetchFileFrom` (a pending file) and `mirror.MirrorRefsFrom` (a mirror
of refs, which a sync runs). Each of them takes the upstreams it may ask
about a repository from one place, its route (`internal/mirror/route.go`),
and from nothing else. The functions that take one `Upstream` are the
same code with a list of one, and a list of one behaves as the registry did
with its single upstream: its errors are its own and its breaker never
opens.

**One attempt, three answers.** For each upstream in order, an attempt
either succeeds (and nothing later is asked), is answered "not found" (the
next is asked; the upstream is working), or fails (the failure is recorded
against the upstream, and the next is asked). A failure of the registry's
own, or a request given up on, ends the attempts. When every upstream has
been asked, the error is a `mirror.NoUpstreamError`, whose message names
each upstream by place and host with what it answered, and which `errors.Is`
and `errors.As` see as its most useful answer: "not found" only if every
upstream said so; content that did not match its digest if any sent such;
otherwise the first upstream failure; a refusal of access when that was the
worst. The server's error writers then answer it as they would that one
answer: `404` or `502`.

**Routes.** A route has two lists. *Names* are asked for what decides
what a name means: the branches and tags, what one points at, and a
revision's listing, by name or by id. *Files* may send the content of a
file a recorded listing names. A repository the registry holds from an
upstream is bound to it: the upstream its `repos.upstream` names, as
`Upstreams.Position` finds it. Its names list is that upstream alone, so
no other is asked for its names, before it in the list or after it,
whether it is up or down; a failure of that upstream is a
`mirror.OwnerError`, which says so. Its files list is every upstream.
A repository not held, one created here, and one whose upstream is no
longer configured have every upstream in order on both lists. The server
makes its list with `Upstreams.WithRegistry`, so the route is read from
the registry for every request; `Plan.ExecuteWith`, `Plan.RecordLazy` and
`MirrorRefsFrom` check again, before they record, that the upstream that
gave the listing may answer for the repository the listing names (it can
differ from the one asked for after a rename).

**Scopes.** An upstream's scope (`Upstream.Scope`) is a list of
patterns, matched by `mirror.MatchAny`, the matcher pull-through's allow
list uses too. Before anything else, a route keeps the eligible upstreams
(`Upstreams.eligible`): those whose scope matches the repository when any
does, and otherwise those with no scope. Both lists of the route are cut
to them, so a scope applies to names and to file content alike. A held
repository bound to an upstream that is not eligible has no names list at
all: its operations fail with a `mirror.OwnerError` that says so, which a
sync turns into `held` refs, as for an upstream that is down, and the
server warns at start (`Server.warnOutOfScope`). A route with an empty
list answers before any upstream is asked (`Upstreams.unasked`).

**Binding.** A repository is bound by being recorded: its first revision
sets `repos.upstream`. One whose upstream is no longer configured is
bound again by the next mirror or sync an upstream answers
(`Registry.Rebind`, which changes the field only from the value that was
read, so that it happens once), and `Options.Rebound` is told, for the
server's log. `Upstreams.Rebinding` is the list for a mirror that moves a
repository on purpose (`POST /api/v1/mirror/rebind`, admin): its names
list is every upstream in order, and it binds the repository to whichever
answered. Pull-through never changes `repos.upstream`. With one
upstream configured nothing is bound again this way: the field is written,
as it always was, when a revision is recorded.

**Names.** For a repository not held, the first upstream that has the
repository is authoritative for a branch or tag name: an upstream that has
the repository and not the name (`X-Error-Code: RevisionNotFound`) ends
the search. A revision id is asked of every upstream in turn. The listing
is taken whole from the upstream that answered, and the revision records
it in `commits.upstream` as well as the repository's `upstream` field.

**Files.** A file is fetched from the upstream that gave the listing, then
from the others in order, and verified against the recorded digest
whichever sends it, so a revision's files can come from several upstreams.
A followed fetch (one clients are sent while it arrives) reads the first
bytes from an upstream before it starts staging, so a failure before the
first byte moves to the next upstream; once staging has begun, a failure is
final, and the serve-while-fetching rules below apply unchanged.

**Breakers.** Each upstream has a breaker with an injectable clock (the
server's `Config.Now`) and no goroutine: three failures in a row of the
kind that says it is down open it; an open one is skipped for 30 seconds;
then one request tries it (half-open) and its outcome closes or reopens it.

**Followed branches.** `MirrorRefsFrom` asks each ref's listing of the
upstream that listed the refs, and of no other. When the repository's own
upstream cannot be asked, `ListRefsFrom` fails with a `mirror.OwnerError`;
a sync then fails, and reports each followed ref as `held`
(`mirror.HeldRefs`).

**Visibility.** The list reports every attempt to a `mirror.Observer`, which
the server's metrics implement with the upstream's position as the only
label, and `GET /api/v1/upstreams` shows each upstream's state.

**Registries as each other's upstream.** Two registries can each list the
other, so what one asks an upstream can come back to it as a request.
Left alone, that request would join the fetch in flight for the same
revision, which is itself waiting for the answer. Every request to an
upstream therefore carries `X-Registry-Via` (`mirror.ViaHeader`): the
registries the question has passed through, each named by an id it made
up at start (`Server.instance`), ending with the sender. The chain a
request arrived with travels in its context and is copied to the job it
starts, so the job's upstream requests pass it on. A request that names
this registry, or carries a chain of `mirror.MaxVia` ids, has come back
(`cameBack`, `internal/server/loop.go`): it is answered from what the
registry holds and starts no pull-through, for a listing or a file, so
the asker moves on to its next upstream. The header is sent to the
upstream's own origin only, never to a host it redirects to.

A request that arrived with a chain shares its pull-through jobs only with
requests that carry the same chain (`jobKey`). When both registries are
asked for one model at the same moment, each has a job waiting for the
other, and the question that arrives must not join it. The header is the
caller's to write, so a "not found" reached with a chain is not remembered
either: a made-up chain changes the answer to that request and no other.

## Pull-through caching

Pull-through fetches what is asked for and nothing more, at two levels.

**Revisions.** The three Hugging Face routes and the registry's own
revision lookup all resolve a revision through one function. When that
lookup misses, and pull-through is on and the repository is allowed, the
registry asks the upstream for the revision's file listing and records it:
the revision under its upstream id, with every file's path, size and
digest, and no content. Such files are *pending*.

**Files.** Pending files live in their own table, `pending_files`. The
`files` table keeps its guarantee that every row points at stored,
verified content. A request for a pending file's metadata (`HEAD`) is
answered from the listing. A request for its content fetches it from the
upstream, verifies it against the listed digest (a SHA-256 for LFS files,
a git blob id for the rest) while storing it, and then moves the row from
`pending_files` to `files` in one transaction. While it is being fetched
it is sent to the clients waiting for it, all but its end (see
[Serve while fetching](#serve-while-fetching)). When the last pending file
of a revision arrives, the revision is complete and indistinguishable from
a mirrored one.

A small coordinator keeps one job per thing being fetched, whether a
revision's listing or one file. A request for something already being
fetched joins the existing job. Jobs run on the server's lifetime, not
on the request's, so a client that disconnects does not stop one. What
does stop them is the server stopping: `Server.Shutdown` cancels every job
and returns once the last has ended, and `modelctl serve` waits for that,
and for a scheduled backup in progress, before it closes the registry.

Four file fetches run at a time (`--pull-through-concurrency`), and syncs
take their files from the same slots. Listings have slots of their own,
since a listing is one small request and a file fetch can run for hours: a
first request for another repository is not held up by downloads in
progress. A bounded number of jobs wait for a slot; past that, a request
that would start another is answered `503`. The time a job is allowed
(`--pull-through-timeout`, twelve hours) starts when it gets its slot.

**Who gets a slot.** A job that only anonymous requests asked for may take
every slot but one (`slotPool`). The last is for work someone vouches for:
a sync, which an operator set up, and a job that a request with a token
asked for or joined, which is then let into it even while it waits. So
however many fetches anonymous clients start, a sync or a user with a
token waits at most for other such work. There is no bound per client
address: behind a proxy or a NAT, many people share one, and one address
can spread its requests over many repositories anyway; the allow list,
`REGISTRY_REQUIRE_AUTH` and the queue's bound are the controls.

**A fetch nobody waits for, that has stalled, is stopped.** A fetch
carries on after its client leaves, so a retry joins it. One whose
upstream has stopped sending would then hold its slot for nobody until
its time ran out. `puller.checkStalls` runs every 30 seconds (on
`Config.PullThroughTicks` in tests, by `Config.Now`) and stops a file
fetch that no request is waiting for and that has read nothing from the
upstream for five minutes; it fails as the upstream's (`502`, counted in
`modelregistry_pullthrough_stalled_total`). A fetch a request is waiting
for is left to that client's patience, and one whose upstream has sent
the whole file is not timed by this: what is left is verifying and
storing it, which can take minutes for a large file on S3.

An error from a job is attributed before it is reported. What the upstream
caused (unreachable, an error answer, content that does not match its
digest) is answered `502` with the reason. Anything else, such as a full
disk while storing what was fetched, is the registry's own failure: `500`,
logged in full, and not described to the client.

**Which repositories.** The lookup goes upstream only for a repository the
registry does not hold, or one whose `upstream` field is set, meaning it
was created by mirroring or pull-through. A repository created here by a
push or an upload is never added to on a reader's request, and its
`upstream` field is never set by pull-through. The same check is repeated
inside the transaction that records the revision, against the canonical
name the upstream answered with, so neither a rename upstream nor a push
that lands in between gets around it. For names not held at all, the
operator's allow list is the control.

**Only adding.** Pull-through records with `CommitLazy`, which creates a
revision, a branch the repository lacks and tags, and refuses
(`ErrBranchHeld`, recording nothing) to move a branch that names another
revision; an existing repository keeps its `upstream`. Both are checked
inside the recording transaction, so no caller can forget them. When the
upstream answers under another name and the registry already holds that
name, the request is answered from what it holds if the revision resolves
there, and is "not found" otherwise. Moving a branch is for `modelctl
mirror` and for syncs.

A revision cannot be built on (by an upload that merges into its branch)
while it has pending files, because that would record a new revision
referring to content the registry has never seen.

### Serve while fetching

Fetching a large file takes minutes, and download clients give up after
seconds without a byte (`huggingface_hub` after ten). So a file that is
being fetched is sent to the clients waiting for it while it arrives
(`stream.go`), and the first download takes about as long as the fetch.

The fetch itself is unchanged. The download is staged like any other
write: `blob.Store.Stage` streams it to a file in `tmp/` and hashes it as
it goes. Staging announces its progress on a `blob.Tail`, and each waiting
request follows that: it reads the staging file at its own position, sends
what is there, flushes, and waits for more. One fetch feeds the request
that started it and every request that joins while it runs. A request
that arrives after the file is stored is served from the store.

This is the one place where bytes leave the registry before they are
verified. The rules that keep an unverified file from ever being complete,
on the registry or on a client:

- **The end is held back.** Every response sent from a fetch runs to the
  end of the file, and the last mebibyte is sent only after the digest and
  the size have been checked. If the check fails, or the fetch fails for
  any other reason after bytes were sent, the connection is aborted, not
  closed cleanly: the client was given a `Content-Length` and received
  less. The reason is logged. The amount is `streamHoldBack`; the comment
  there says why it is a mebibyte and not a byte.
- **Small files are not streamed.** A file of a mebibyte or less is all
  end, so nothing of it is sent before it is stored, as before.
- **Storing is untouched.** Nothing is published, recorded in `files` or
  served from the store that did not match its digest. The staging file
  of a failed fetch is deleted.
- **Only what runs to the end of the file is streamed:** a `GET` for the
  whole file, or for the rest of it from some byte (`Range: bytes=N-`),
  with no conditional header. A bounded range, a suffix or a conditional
  request waits for the stored file and is answered by `ServeContent`.
  `HEAD` is answered from the listing and starts no fetch.
- **A failure before the first byte is still a status.** The response
  begins when there is a byte to send. A fetch that fails before that is
  answered `502` or `500` as described above; so is a file over the size
  limit, a full queue, and a registry past its total bound.
- **A file whose streamed fetch failed is distrusted.** A client keeps
  what it received and may ask for the rest. While the same fetch is in
  flight that is safe, and is served from it. After the fetch has failed
  it is not: the rest, from a later and sound fetch, would complete a file
  whose start was never verified, and `huggingface_hub` does not check
  digests. So the registry remembers the file by its ETag, and from then
  until it restarts (a) fetches, verifies and stores that file before
  sending any of it, so a second failure is a status, and (b) answers any
  request for part of it with the whole file, `200` and not `206`, also
  when it would otherwise redirect to the object store. A client resuming
  a download then replaces what it has; `huggingface_hub` truncates its
  temporary file when a ranged request is answered `200`, and `test/e2e`
  runs that case. The memory is bounded; if it ever fills, every ranged
  request is answered with the whole file.

The response headers are those of a stored file (`ETag`, `Content-Length`,
`X-Repo-Commit`, `Accept-Ranges`, and the rest), because the client
decides what to do from them. With redirected downloads the first request
cannot be redirected, since nothing is in the bucket yet: it is streamed
from the registry with the `X-Linked-*` headers, and later requests are
redirected.

What remains open is in
[operations.md](operations.md#pull-through-caching): a client other than
`huggingface_hub` that mishandles a `200` to a ranged request, and a
registry restarted between the failure and the client's retry, since the
distrust is kept in memory.

`--pull-through-stream=false` (`REGISTRY_PULL_THROUGH_STREAM`) turns all
of this off: a file is then handed to a client only after all of it is
stored and verified, and the first download waits for the whole fetch.

A lookup that hits is never sent upstream, so pull-through cannot change
what a recorded branch points at. `modelctl mirror` on a partly fetched
revision fetches whatever is still pending and completes it.

## Keeping mirrors up to date

A repository created by mirroring or pull-through can be followed: the
follow list (`follows`, `registry/follow.go`) says which, and whether each
follows one branch or every branch and tag. A repository created here is
refused, by the check `Registry.Follow` makes in its transaction, for the
reason pull-through never adds to one.

`internal/server/sync.go` checks a followed repository in three steps:
ask the upstreams for its refs (one request, to the first that has the
repository), mirror what has moved (`mirror.MirrorRefsFrom`, described
under [Mirroring](#mirroring) and [Several upstreams](#several-upstreams)), and record
how it went against the repository (`Registry.RecordSync`: when, whether
anything changed, the failure). A check that fails records no revision
and moves no ref; the failure is attributed as everywhere else, the
upstream's reason recorded and shown, a failure of the registry's own
logged in full and recorded as no more than that.

Checks come from two places: the schedule, and a request to sync now.
Both go through one coordinator, which keeps one job per repository (a
request for a repository already being checked joins that check), runs
one check at a time, and runs each on the server's lifetime, so a client
that hangs up does not stop it and `Server.Shutdown` does. The schedule
is a loop over a tick channel, a ticker in production and the test's own
channel in tests, reading the clock `Config.Now`; on each tick it starts
the repositories that are due. A repository is due one interval after its
last check, twice that after each failure in a row (up to a day), and
never before its own place in the first interval after the server
started, a fixed offset derived from its key, which spreads repositories
over the interval and keeps a restart from checking them all at once.

A check fetches one file at a time and holds, for each file and each
listing, one of the upstream slots the pull-through coordinator uses
(`upstreamSlots`). Pull-through jobs and syncs together therefore never
fetch more at once than those slots allow, and a sync holds at most one
file slot of the four.

The web UI's repository page shows whether the repository is followed,
what it follows, when it last synced and changed, and the last failure.

A sync and pull-through do not otherwise meet. Pull-through still never
refreshes a branch it holds; a followed branch moves only when a sync
mirrors the revision the upstream now points it at.

## Serving downloads

`GET /{repo}/resolve/{revision}/{path}` resolves the revision, looks up the
file's digest, opens the blob and hands it to Go's `http.ServeContent`,
which streams it and implements `Range`, `If-Range` and `If-None-Match`.
The `ETag` is the file's digest and `X-Repo-Commit` is the revision id,
which is what Hugging Face clients use to name files in their cache.

Content is verified when it is stored, not each time it is served: a
download compares the stored size with the recorded one and streams.
Hashing a multi-gigabyte file before every download would make serving
cost what storing does. The check on demand is `blob.Check`, which re-reads
a blob through `blob.Store.Open` and so works the same on every backend;
`Registry.Verify` runs it over every recorded blob, a page of the listing
at a time and holding no lock, and `POST /api/v1/verify` streams the
results.

## Metadata backups

The database is the only record of which stored files make up which
revision, so the registry backs it up itself (`registry/backup.go`). Model
files are not copied: they are already stored under their digests and
never change.

A backup is a snapshot taken with SQLite's `VACUUM INTO` while the
registry keeps serving, which gives a consistent copy from one read
transaction. The snapshot is written to `tmp/`, checked (SQLite's
integrity check, and that it is a registry database of a schema this
version reads), and only then stored through `blob.Archive`, the four
methods every storage backend has for keeping named files beside the
blobs: under `backups/` in the data directory, or under `backups/` in the
bucket. With object storage that puts the backup off the server's disk.
Backups are named by time, with a number when several fall in one second,
and are ordered by name; the name of a new one follows every name stored
for its second and is never one that was used before. The oldest beyond
the number to keep are removed after the new one is stored, never before.

Three things take one: the schedule in `modelctl serve` (a loop that takes
a backup on each tick of a ticker), `POST /api/v1/backups`, and
`GET /api/v1/backups/snapshot`, which streams a fresh snapshot to the
caller instead of storing it.

Restoring is done with the registry stopped (`modelctl restore`), or by
`modelctl serve` itself at start when it is told to and finds no database.
The snapshot is verified again before it replaces anything, a database
that is already there is put aside with its write-ahead log rather than
overwritten, and a failed restore puts it back.

## Background work and shutdown

Three things in the server process are not requests: pull-through
fetches, which outlive the request that started them, syncs of followed
repositories with their schedule, and the scheduled-backup loop. Each has
an owner that stops it. `Server.Shutdown` cancels every fetch and every
sync, and the sync schedule, and returns when the last has ended, which
also ends, by an abort, any response that was being sent from a fetch; the
backup loop runs on a context that `modelctl serve` cancels. On a signal, `serve` stops taking
requests, cancels both, and waits for requests in flight, the fetches and
a backup in progress, up to thirty seconds, before it closes the
registry. Nothing is started on a context that nobody cancels.

## Metrics

`GET /metrics` reports what the registry is doing in the Prometheus text
format. It is registered through the access gate with the read role, like
browsing.

The format is written by `internal/metrics`, a small package with no
dependency: a metric is declared with its labels and *every value each
label can take*, and a value that was not declared is not counted. That is
what makes two promises structural, not a matter of care at each call
site: nothing from a request (a repository, a path, a token's name, an
address) can become a label value, and the output cannot grow while the
process runs. Counting is one atomic operation on a handle the caller
looked up once; a handle that was never made counts nothing, so code that
counts does not depend on metrics having been set up.

`internal/server/metrics.go` declares every metric and is the only place
that knows their names. There are three ways a value gets there:

- **Counted where it happens.** A handler or the pull-through coordinator
  adds to a counter at the point it already logs: a file stored from an
  upload, a fetch started and how it ended, a response sent from a fetch
  in flight. Bytes are counted once per write of up to 256 KiB, never per
  byte.
- **Counted around every request.** The outermost handler notes each
  request's class of route (decided from the method and the shape of the
  path), its method and the class of its status, and times the routes that
  are not transfers. The writer it hands down passes everything through to
  the server's own, including `ReadFrom`, so a file is still sent the way
  it was; `http.MaxBytesReader` is given the server's own writer
  (`baseWriter`), because it tells the server to close the connection
  through a method no wrapper can forward.
- **Read when asked.** What the registry holds is one query over the
  database (`Registry.Totals`), made at most every fifteen seconds
  however often the endpoint is read. How backups and verify runs have
  gone is kept by the registry itself, in memory (`Registry.Activity`),
  so that scheduled backups, which the server's handlers never see, are
  counted with the ones asked for over the API. The newest stored backup
  is looked up once, so the age of the last backup is right after a
  restart. A scrape never lists or reads stored files.

## Request limits

Model files are large and their transfers long, so a file transfer has no
time limit and, unless the operator sets one, no size limit. Every other
request body is small and is held to that: `limits.go` bounds the size of
JSON bodies and forms and gives the client thirty seconds to send them,
and a request that announces a body to a route that reads none is not
waited on for longer than that. The list of routes that count as file
transfers is one function, `isFileTransfer`. Their body starts with the
deadline like any other, and it is lifted (`admitTransfer`) only once the
request has been let through: by the gate, to a route that needs the
write role, or by the signed upload URL's own checks. A refused upload is
answered within the deadline and its connection closed, so it cannot be
used to hold a connection without a token. A download carries no body,
so no deadline is set for it, whether it is served from the store or sent
while the file is fetched.

## Deleting and garbage collection

Deleting a repository removes its revisions and then removes the blobs that
no other repository references. `modelctl gc` removes blobs that nothing
references at all, skipping any younger than an hour, since those may
belong to a push that has uploaded files but not yet recorded its revision.
Deleting a repository makes the same allowance more narrowly: it leaves a
blob alone if, within the last hour, a push or mirror stored it again or
was told it is already stored and has not yet recorded a revision naming
it. Such a blob goes at a later `gc` if nothing came to use it. Everything
else the repository alone held is removed at once, which is what makes
"delete and mirror again" a repair for a damaged file.

Publishing a blob and removing it take turns on a lock held per digest, so
a blob cannot be deleted between being written and being recorded, and a
long upload of one file never holds up work on another. Removal re-checks,
in the same statement that deletes the record, that the blob is still
unreferenced and has not been re-sent or asked about since it was picked.
The record goes before the bytes, so that nothing can come to reference
bytes that are about to go. If storage then refuses to remove them, the
record is put back as it was, still under the lock: the blob is again
what it was, stored and unreferenced, and the next garbage collection
tries it again. Only what storage really removed is counted as freed.

## Access control

A token is a random secret shown once; only its SHA-256 is stored. Each
token has one role:

| Role | Allows |
|---|---|
| `read` | Download and browse |
| `write` | The above, plus push, upload and mirror |
| `admin` | The above, plus delete, garbage-collect, verify, back up and manage tokens |

Reading is open to anyone unless the server runs with `--require-auth`.
Writing always needs a token. The web UI signs in with the same tokens,
held in an `HttpOnly`, `SameSite=Strict` cookie, and state-changing
requests from other origins are refused.

The token a request carries is looked up once, before any handler runs.
Every route is registered with the role it needs, through one gate that
compares roles and answers a refusal in the style of the surface it guards
(the registry API's JSON, a Hugging Face client's headers, or the sign-in
page). The few routes that ask for no role say why where they are
registered: the health check, whoami, signing in, and the signed upload
URL described under [Uploads](#uploads).

## Extension points

These are the seams where larger deployments would plug in. None is a
plugin system; each is a small interface or a single function.

- **Storage backend**: `blob.Store`.
- **Authentication**: `Server.identify` maps a request to a token, once,
  before any handler runs. A different identity source replaces that one
  function.
- **Authorization**: every route is registered through `Server.gate` with
  the role it needs, and the gate is the only place a role is compared.
  Finer-grained rules replace that one check.
- **Audit**: there is no audit trail beyond the server's log. The handlers
  that change what the registry records each log one line saying what
  changed: a revision recorded (`api.go`, `hfupload.go`), a repository
  created (`hfupload.go`) or deleted (`api.go`, `ui.go`), a mirror
  completed, garbage collected, a token created or revoked (`api.go`), a
  backup stored or a snapshot downloaded (`backup.go`). Pull-through logs
  each revision it records and each file it fetches (`pullthrough.go`),
  and the scheduled-backup loop logs each backup (`internal/cli/serve.go`).
  Two changes are not logged: storing a file that no revision names yet,
  and creating a branch through the Hugging Face route. An audit log would
  start from these lines.

## What assumes one process

One process owns a data directory, and a good deal relies on it. This is
the list to work through before two processes ever share a database or a
bucket; nothing here is a plan to do so.

Kept in the process's memory, and so unknown to a second process:

- **The order of storing and removing a blob.** The per-digest locks
  (`Registry.locks`) keep garbage collection from removing a blob between
  its being stored and its being recorded, and the blobs a writer has
  uploaded and not yet named in a revision are remembered in memory
  (`awaiting`). A second process collecting garbage would know of neither.
- **Pull-through's bookkeeping** (`puller`): the one fetch per file and
  per listing that every waiting request shares, the fetch slots, the
  bytes reserved against `--pull-through-max-total-bytes`, the names
  recently not found upstream, and the files distrusted after a failed
  verification. Two processes would each fetch the same file, and the
  total bound would be counted twice over.
- **Syncs** (`syncer`): one check per repository at a time, and the
  schedule itself. Two processes would both run the schedule.
- **What is known about each upstream**: the breakers and the last
  success and failure (`mirror.Upstreams`).
- **The key that signs upload URLs** (`Server.uploadKey`), made at start.
  An upload URL is honoured only by the process that issued it.
- **Backups**: one is taken at a time, and each one's name follows the
  last this process stored (`Registry.backupMu`, `lastBackup`); the
  scheduled loop and its pruning run in every process that is told to.
- **Metrics.** Every counter is this process's own.
- **The id in `X-Registry-Via`** (`Server.instance`). Two processes with
  one database would be two registries to each other.

On disk, and owned by the process:

- **`tmp/` is cleared when the server starts** (`internal/datadir`): the
  staging files of another process would go with it.
- **Garbage collection trusts its own database.** A blob no revision in
  this database names is removed from the store, which is why two
  registries on one bucket and prefix remove each other's files.
- **The database is SQLite**, opened by the one process, in WAL mode on a
  local disk.

What already does not depend on it: tokens and every other record are in
the database, a signed-in browser carries its token and the server keeps
no session, blobs are named by their content so storing one twice is
harmless, and a revision never changes once recorded. All SQL is in
`internal/registry`.

Two whole registries, each with its own data directory and bucket prefix
and each listing the other as an upstream, are supported today; see
[Several upstreams](#several-upstreams).

## What it deliberately is not

No microservices, no message broker, no Kubernetes dependency, no separate
database. One process against one data directory. Running two processes
against the same directory is not supported, and neither is pointing two
registries at one bucket and prefix: each would remove files the other
still refers to.

Metadata is SQLite on purpose. It is small (one row per file per revision)
and SQLite serves it comfortably on one node, with nothing to operate. What
SQLite rules out is several registry instances sharing one database, which
is what high availability needs. All SQL is confined to
`internal/registry`, so a second metadata backend is a contained change
when that is wanted.

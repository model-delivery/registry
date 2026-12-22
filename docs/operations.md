# Operations

## Settings

`modelctl serve` takes each setting as a flag or as an environment
variable, and `modelctl serve --help` lists them with their defaults. The
[configuration reference](configuration.md) has the table. Three things hold for
all of them:

- **A flag wins over its variable.** This document mostly shows the
  variables, since that is how a container or a service unit is configured;
  the flag of the same name does the same (`REGISTRY_BACKUP_INTERVAL` is
  `--backup-interval`, `REGISTRY_S3_BUCKET` is `--s3-bucket`).
- **Secrets have no flag.** The admin token, the upstream tokens and the
  S3 keys are read from the environment only, because a command line shows
  in the process list and in shell history.
- **A value the server cannot read stops it.** It exits with an error that
  names the setting, instead of starting with something other than what
  you wrote. That includes the on/off settings: `true`, `false`, `1`, `0`,
  `yes`, `no`, `on` and `off` are accepted, in any case, and anything else
  is an error. Before v0.3.1 any other value, `yes` and `on` among them,
  was read as off without a word: `REGISTRY_REQUIRE_AUTH=yes` started a
  registry open to everyone. If you upgrade and the server now refuses to
  start over one of these, the setting was not in effect before.

## Sizing

The registry itself is small: one process, tens of megabytes of memory,
and it streams files rather than loading them. What you need is disk.
Plan for the total size of the models you keep, once each: identical
files are stored a single time however many revisions or repositories
contain them.

Free space equal to the largest single file is needed on the same volume
while that file is being received, because uploads are written to
`data/tmp/` and then moved into place.

**Datasets can be far larger than models.** A dataset repository on the
Hub can hold terabytes in thousands of files, and `modelctl mirror
--repo-type dataset` copies a whole revision. Check a dataset's size
upstream before mirroring it; with pull-through, set
`REGISTRY_PULL_THROUGH_MAX_FILE_BYTES`, `REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES`
and an allow list (below) so a request cannot start a fetch you did not
plan for. Models and datasets
share the store: a file both contain is kept once.

## S3 storage

To keep model files in an object store instead of on the server's disk:

```bash
export REGISTRY_STORAGE=s3
export REGISTRY_S3_BUCKET=my-models
export REGISTRY_S3_ENDPOINT=https://s3.us-east-1.amazonaws.com   # or your provider's URL
export REGISTRY_S3_REGION=us-east-1
export REGISTRY_S3_ACCESS_KEY=...
export REGISTRY_S3_SECRET_KEY=...
modelctl serve
```

For Cloudflare R2, the endpoint is `https://<account id>.r2.cloudflarestorage.com` and the region
is `auto`. R2 does not charge for downloads, which makes it a good fit for redirected downloads
(below).

Everything here but the two keys can also be given as a flag:
`--storage s3 --s3-bucket my-models --s3-endpoint ... --s3-region us-east-1`.

The bucket must exist; the registry does not create it. It checks the
bucket at start and exits with a clear message if it cannot reach it.

Credentials: `REGISTRY_S3_ACCESS_KEY` and `REGISTRY_S3_SECRET_KEY`, else
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` (with `AWS_SESSION_TOKEN`
if set), else the role of the instance or pod the registry runs on.

The registry needs these permissions on the bucket, and nothing more:
`s3:ListBucket` on the bucket, and `s3:GetObject`, `s3:PutObject`,
`s3:DeleteObject` and `s3:AbortMultipartUpload` on its objects (or on
`<prefix>/*` if you set `REGISTRY_S3_PREFIX`).

**What still lives on the server.** Two things, both in the data directory:

- `registry.db`, the metadata. It is small, but it is the only record of
  which objects make up which revision. Put the data directory on a
  persistent disk and back it up (see below). A bucket without its
  database is a pile of unnamed files.
- `tmp/`, scratch space. Each upload or mirrored file is received and
  verified locally before it is sent to the bucket, so you need free space
  for the largest file being received, times the number received at once
  (a mirror fetches four files in parallel).

**Redirected downloads.** By default the registry streams files from the
bucket to the client. Set `REGISTRY_S3_REDIRECT=true` (or pass
`--s3-redirect`) to have it answer
with a redirect to a signed bucket URL instead, valid for one hour, so
clients download directly from the object store and the registry carries
no file traffic. Use this when:

- clients can reach the bucket endpoint (it is not on a private network
  they cannot see), and
- you are comfortable that anyone holding a signed URL can download that
  one file until it expires, without a registry token. The registry only
  issues a URL after checking the caller's access.

If the registry reaches the bucket by an internal address that clients
cannot use, leave redirects off.

**Bucket settings worth having.** A lifecycle rule that aborts incomplete
multipart uploads after a day or two cleans up after a crash mid-upload.
Do not add a rule that expires or deletes objects: the registry decides
what is unreferenced, with `modelctl gc`.

A file received for a digest the bucket already holds is uploaded again
and replaces the object, so that a copy changed in the bucket is never
kept in place of verified content. This is rare: uploads and mirrors skip
content the registry has a record of. With versioning on, the copy it
replaces stays as a noncurrent version; a rule that expires noncurrent
versions frees it.

**Moving existing data into S3.** There is no migration command yet. To
move, copy `data/blobs/` into the bucket keeping the layout
(`blobs/sha256/ab/abcd...` becomes `<prefix>/sha256/ab/abcd...`), then
restart with S3 storage against the same `registry.db`.

## The first admin token

On its first start against an empty data directory the server creates an
admin token and prints it once, to standard error. With Docker, read it
from `docker logs`.

To choose the token yourself, set `REGISTRY_ADMIN_TOKEN`. It is applied at
every start, so changing the variable and restarting rotates it. Generate
it; do not type one:

```bash
openssl rand -hex 24
```

The registry stores a SHA-256 of each token, not the token, and that hash
is in the database and in every backup. For the tokens the registry
generates, which are 192 random bits, the hash gives nothing away. A token
you choose is only as strong as it is hard to guess: someone who can read a
backup or the bucket can try candidates against the hash at their leisure.
The server refuses to start with a supplied token shorter than 16
characters, and logs a warning (at level `WARN`, in either log format) at
every start while it is shorter than 32.

If you lose every admin token, start the server once with
`REGISTRY_ADMIN_TOKEN` set.

### Where tokens end up

- **In the database**, as hashes. The registry keeps `registry.db`, its
  write-ahead log, snapshots and restored databases readable by the
  account it runs as and no other (mode `0600`). Stored blobs and backups
  have always been written that way.
- **In your saved sign-ins, after `modelctl login`.** As plain text, in a
  file in your configuration directory; see
  [using a registry from another machine](#using-a-registry-from-another-machine).
- **On the command line, if you put them there.** `--token` works, but
  command-line arguments are visible to every account on the machine
  through the process list, and are kept in shell history. Use the
  `MODELCTL_TOKEN` environment variable instead; the same goes for
  `--upstream-token` and `MODELCTL_UPSTREAM_TOKEN`.
- **In the browser, after signing in to the web UI.** The sign-in cookie
  (`md_token`) holds the access token itself and lasts 30 days. Scripts
  cannot read it (`HttpOnly`) and it is not sent on requests from other
  sites (`SameSite=Strict`). It is marked `Secure`, so that it is never
  sent over plain HTTP, when the sign-in arrived over HTTPS; see
  [HTTPS](#https). Signing out removes the cookie but does not revoke the
  token: to end a browser session for good, revoke the token with
  `modelctl token revoke`. Sign in with a token made for the purpose, not
  with the admin token, on a machine you share.
- **Never in the log**, apart from the one generated at first start, which
  is printed once so that you can read it.

### On Kubernetes, or anywhere logs are collected

Do not let the registry print a token there: the first-start message would
put an admin credential in your log store. Supply the token and forbid
generating one:

- `REGISTRY_ADMIN_TOKEN_FILE=/path/to/file` reads the token from a file,
  which is how a mounted secret arrives. A trailing newline is ignored.
  `REGISTRY_ADMIN_TOKEN` does the same from an environment variable; set
  one or the other, not both.
- `REGISTRY_REQUIRE_ADMIN_TOKEN=true` makes the server exit with an error
  if it has no tokens and none was supplied, instead of creating one and
  printing it. With it set, a deployment that forgot the secret fails to
  start rather than leaking a credential.

```yaml
env:
  - name: REGISTRY_REQUIRE_ADMIN_TOKEN
    value: "true"
  - name: REGISTRY_ADMIN_TOKEN_FILE
    value: /run/secrets/registry/admin-token
volumeMounts:
  - name: registry-admin
    mountPath: /run/secrets/registry
    readOnly: true
```

The supplied token is applied at every start, so changing the secret and
restarting the pod rotates it. The log records that a token was applied
and where it came from, never its value.

If a registry was ever started on such a platform without these, the
token it printed is in your logs: treat it as exposed, supply a new one
as above and restart, which replaces it.

Create narrower tokens for day-to-day use:

```bash
modelctl token create laptop --role read
modelctl token create ci --role write
```

## Using a registry from another machine

Every `modelctl` command but `serve` and `restore` talks to a registry over
HTTP, so it works the same from another machine. Sign in once:

```bash
modelctl login https://models.example.com
modelctl login https://models.example.com --with-token < token.txt   # nothing to type
```

`login` checks that the address is a registry before it sends the token,
and saves the two only if the registry accepts the token. An address
without a scheme is taken as `https`, or as `http` on this machine.

```bash
modelctl status                      # the registries you are signed in to; * marks the active one
modelctl switch staging.example.com  # use another
modelctl logout staging.example.com  # forget one; the token itself keeps working until it is revoked
```

**Which registry a command uses.** `--endpoint` and `--token` come first,
then `MODELCTL_ENDPOINT` and `MODELCTL_TOKEN`, then the active sign-in, then
`http://localhost:8080`. A token is sent only where it was meant for:

- An address given without a token uses the token saved for that address,
  and none if there is none.
- A token given without an address goes to `http://localhost:8080`, not to
  the active registry.
- If the registry redirects to another address, as downloads are with
  `--s3-redirect`, the token is not sent on to it.

`delete`, `gc` and `token revoke` print the registry's address first when a
sign-in chose it. Signing out of the active registry leaves none active; it
does not move you to another.

**The Hugging Face tools.** `modelctl env` prints `HF_ENDPOINT`, `HF_TOKEN`
and `HF_HUB_DISABLE_XET=1` (which uploads of large files need) for the
registry in use:

```bash
eval "$(modelctl env)"                               # sh, bash, zsh
modelctl env --shell fish | source                    # fish
modelctl env --shell powershell | Out-String | Invoke-Expression
```

The output holds your token, so run it rather than print it. It lasts for
that shell only. Without a token for the registry it removes `HF_TOKEN` and
sets `HF_HUB_DISABLE_IMPLICIT_TOKEN=1`, so that the tools do not send your
Hugging Face token to the registry. `modelctl mirror` reads `HF_TOKEN` as the upstream hub's
token, but never passes on one that is a registry's: set
`MODELCTL_UPSTREAM_TOKEN` for a gated repository in such a shell.

**Where it is saved.** In `modelctl/logins.json` under `$XDG_CONFIG_HOME` or
`~/.config`, or under `%AppData%` on Windows; `MODELCTL_CONFIG` names another
file. Tokens are in it as plain text, not in the system's keychain. On Linux
and macOS only your account can read the file (mode `0600`). On Windows it is
as private as the folder it is in: do not point `MODELCTL_CONFIG` at a shared
one. Use a token of your own
with the least role you need, so that it can be revoked alone.

## Open or private

By default, anyone who can reach the registry can download and browse,
and nobody can write without a token. That is a sensible default on a home
or lab network.

Start with `--require-auth` (or `REGISTRY_REQUIRE_AUTH=true`) to require a
token for downloads and the web UI as well. Do this before putting the
registry anywhere reachable from the internet.

## HTTPS

The registry serves plain HTTP. Tokens travel in request headers, so use
HTTPS for anything beyond a trusted network. Put a reverse proxy in front.

Caddy, which obtains certificates automatically:

```
models.example.com {
    reverse_proxy localhost:8080
}
```

nginx: model files are large, so lift the body limit and turn off
buffering:

```nginx
server {
    listen 443 ssl;
    server_name models.example.com;
    # ssl_certificate ...; ssl_certificate_key ...;

    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;
    proxy_read_timeout 1h;
    proxy_send_timeout 1h;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

The proxy must pass `X-Forwarded-Proto` so the sign-in cookie is marked
secure, and must not buffer responses, or `modelctl mirror` shows no
progress until it finishes.

## Mirroring private and gated models

Pass a Hugging Face token that has access to the model:

```bash
modelctl mirror meta-llama/Llama-3.2-1B --upstream-token hf_...
```

`modelctl mirror` also picks the token up from `MODELCTL_UPSTREAM_TOKEN`
or `HF_TOKEN`. The token is sent with that one request and is not stored.
Alternatively set `REGISTRY_UPSTREAM_TOKEN` on the server to use one token
for every mirror. With [several upstreams](#several-upstreams), each has a
token of its own, and a token passed to `modelctl mirror` goes to the first
upstream only.

Once mirrored, the model is governed by your registry's access settings.
Honour the model's licence and access terms.

## Mirroring datasets

A dataset repository is mirrored the same way, with the hf CLI's
`--repo-type dataset`:

```bash
modelctl mirror --repo-type dataset acme/reviews --revision main
```

The registry asks the upstream for the dataset at its dataset addresses
(`/api/datasets/...`, `/datasets/.../resolve/...`), verifies every file
against its digest, and records it as a dataset under the upstream's
revision id. A model and a dataset of the same name are separate
repositories: mirroring one never touches the other. `push`, `pull`,
`inspect`, `list` and `delete` take `--repo-type dataset` too, and
clients reach the dataset with `repo_type="dataset"` (see
[compatibility.md](compatibility.md#datasets)).

**The `datasets-server.` name.** The `datasets` library's `load_dataset`
also asks the Hub's dataset viewer for a description of the dataset. It
does not send that request to `HF_ENDPOINT`: it sends it to
`datasets-server.` followed by `HF_ENDPOINT`'s host name (for a registry
at `https://models.example.com`, to
`https://datasets-server.models.example.com/info?dataset=...`), and it
sends the user's token with it. The registry does not implement the
viewer. When that name does not resolve, or whatever answers says `404`,
the library reads the dataset's own files from the registry instead, and
loading works (tested). There is no client setting to stop the request.
If you control DNS for the registry's domain, make sure
`datasets-server.<registry host>` resolves to nothing, or to the registry
itself (which answers `404`), and never to a host you do not run: that
host would be handed the tokens of everyone who loads a dataset. A
wildcard record for the domain covers that name too.

## Keeping mirrors up to date

A mirror is a copy of the revisions it fetched. To keep a repository in
step with its upstream, *follow* it: the registry then asks the upstream,
on a schedule or when told to, what the followed refs point at, and
mirrors whatever has moved.

```bash
REGISTRY_SYNC_INTERVAL=1h   # off unless set; at least 5m (--sync-interval)
```

```bash
modelctl mirror acme/tiny --follow                       # mirror main and follow it
modelctl mirror --repo-type dataset acme/reviews --all-refs --follow   # every branch and tag
modelctl follow list                                     # what is followed, and how it went
modelctl follow stop acme/tiny
```

The same through the API:

```bash
# Follow the branch that was mirrored (main), or every branch and tag.
curl -X POST -H "Authorization: Bearer $T" $R/api/v1/repos/acme/tiny/follow -d '{}'
curl -X POST -H "Authorization: Bearer $T" $R/api/v1/datasets/acme/reviews/follow -d '{"all_refs": true}'
curl $R/api/v1/follows                                        # what is followed, and how it went
curl -X DELETE -H "Authorization: Bearer $T" $R/api/v1/repos/acme/tiny/follow
```

Following needs a token with the `write` role; the list is open to anyone
who may read. The follow list is kept in the metadata database, so it
survives a restart and is in every backup.

`modelctl mirror --all-refs` without `--follow` mirrors every branch and
tag once, with the same rules as a sync (below). It prints each ref's
outcome and exits non-zero if any ref failed; the refs that succeeded are
kept, and running it again retries the rest.

**What can be followed.** A repository created by mirroring or by
pull-through, model or dataset. A repository created here by a push or an
upload is refused: the registry never adds upstream content to a
repository that was not created from the upstream, the rule pull-through
follows too. A followed repository follows one branch (by default the one
it has, or `main`) or every branch and tag the upstream has.

**What a check does.** It asks the upstream for the repository's branches
and tags, one small request. With [several upstreams](#several-upstreams)
it asks the one the repository came from, and no other. A followed ref that the registry already has
at the same revision is left alone. One that is new, or a branch that has
moved, has its revision mirrored in full: every file is verified, the
files the registry already stores are not fetched again, and only when the
whole revision is stored does the branch move. A sync is a mirror, not a
listing: after it, the new revision is available offline.

**The schedule.** Every `REGISTRY_SYNC_INTERVAL` each followed repository
is checked. Each one has its own place within the interval, so
repositories followed together are not all checked at once, and they are
checked one at a time. A check fetches one file at a time, and takes the
same upstream slots as pull-through fetches, so a sync never holds more
than one of the four and never starves the downloads clients are waiting
on. Leave the variable unset to sync only when asked.

**Sync now, from CI or a webhook.** When you know the upstream has moved,
for example from a job that runs after you publish a model upstream, ask
for a check instead of waiting for the schedule:

```bash
modelctl sync acme/tiny          # waits; exits non-zero if the check failed
modelctl sync --all              # starts a check of every followed repository
curl -X POST -H "Authorization: Bearer $T" $R/api/v1/repos/acme/tiny/sync     # waits, answers with what it did
curl -X POST -H "Authorization: Bearer $T" $R/api/v1/sync                     # every followed repository; answers at once
```

The first answers when the check is over: `200` with each ref's outcome,
or `502` (the upstream's doing) or `500` (the registry's) when it failed,
so `curl -f` fails the job. It needs a token with the `write` role.

**What a sync never does.**

- It never removes or changes an earlier revision. A revision id that was
  valid stays valid, and serves the same files: anything pinned to a
  revision id is unaffected by a sync.
- It never deletes anything. A branch or tag deleted upstream stays in the
  registry, at the revision it had; the check reports it as
  `deleted_upstream`. Delete the repository if you want it gone.
- It never moves a tag. A tag that the upstream has moved to another
  revision is reported (`tag_moved`, naming both revisions, and a warning
  in the log) and the registry's tag stays where it was. Follow a branch if
  you want to track something that moves.

**What failures look like.** A check that fails is recorded against the
repository: the follow list shows `last_error`, `last_error_at` and how
many checks in a row have failed, and the log has a `sync failed` line. If
the upstream caused it (unreachable, an error answer, a file that did not
match its digest, a followed branch the upstream no longer has), the
reason is shown; a failure of the registry's own (a full disk) is shown as
no more than that, and logged in full. A failed check records no revision
and moves no branch: a file that does not verify leaves the branch where
it was. A repository whose checks keep failing is checked less often,
twice the wait after each failure, up to a day, while the others go on as
usual; the first check that succeeds puts it back on the interval. The
metrics `modelregistry_sync_failures_total` and
`modelregistry_sync_oldest_success_age_seconds` are what to alert on (see
[Monitoring](#monitoring)).

**Private and gated repositories** are checked with the server's
`REGISTRY_UPSTREAM_TOKEN`. A token passed to one mirror request is not
stored, so a scheduled sync cannot use it.

**Pull-through and followed repositories.** Pull-through still never
refreshes a branch on its own: a request for a branch the registry holds
is answered with what it holds. A followed branch is refreshed by its sync
and by nothing else. Following a repository that pull-through created
works the same as following a mirror; each revision a sync brings in is
stored in full, while the revisions pull-through listed keep fetching
their files on demand.

## Pull-through caching

With `--pull-through` (or `REGISTRY_PULL_THROUGH=true`) the registry fills
itself with what clients actually ask for.

```bash
REGISTRY_PULL_THROUGH=true modelctl serve
export HF_ENDPOINT=http://localhost:8080
hf download hf-internal-testing/tiny-random-bert config.json    # fetches that one file
```

It works at two levels:

1. **The first request for a revision** the registry has never seen makes
   it ask the upstream hub for that revision's file listing: every path,
   size and digest. That is one small request. From then on the registry
   answers listings and file metadata for that revision itself.
2. **The first download of a file** makes it fetch that file's content,
   check it against the digest from the listing, and store it. Later
   downloads of that file never reach the upstream.

So a client that wants one quantization out of a repository of twenty
costs you one file, not twenty. The web UI and `modelctl inspect` show
which files of a revision have been fetched.

What to expect:

- **The first download of a file takes as long as fetching it, and starts
  at once.** The registry sends a file to the client while it is still
  arriving from the upstream, so the first download of a 20 GB file takes
  about as long as fetching 20 GB and the client sees bytes from the
  start. See [the first download](#the-first-download-of-a-file) below
  for what that changes and how to turn it off.
- **Downloads of the same file share one fetch.** Twenty workers starting
  at once cause one download from upstream, not twenty, and each is sent
  the file from that one fetch as it arrives.
- **It fills gaps; it does not refresh.** A branch the registry already
  holds is served as recorded, even if it has moved upstream. Clients that
  pin a revision id always get exactly that revision. To pick up a newer
  `main`, run `modelctl mirror`, or follow the repository (see
  [Keeping mirrors up to date](#keeping-mirrors-up-to-date)). Pull-through
  adds revisions and branches the registry does not have; it never moves
  a branch it holds and never changes where a repository comes from.
- **Another name for a held repository changes nothing.** When the
  upstream answers a request under the name it now gives the repository
  (after a rename, say), and the registry already holds the repository
  under that name, the request is answered from what the registry holds if
  the revision is there (a branch at the registry's revision, a tag, a
  revision id), and is "not found" otherwise; the server's log says why.
  Up to v0.6.1 such a request could record the upstream's revision and
  move the held branch.
- **A file that was never downloaded still depends on the upstream.** If
  the upstream is unreachable, files already fetched are served and the
  others fail with an error saying so. To make a whole revision available
  offline, run `modelctl mirror <repo>`: it fetches everything still
  missing and reuses what pull-through already stored.
- **Private and gated models** use the server's `REGISTRY_UPSTREAM_TOKEN`.
  Without one, such a request fails with an error saying so.
- **A model the upstream does not have** is an ordinary "not found". That
  answer is remembered for a minute, so a client retrying a wrong name does
  not become a stream of upstream requests.
- **A partly fetched revision cannot be uploaded onto.** An upload adds to
  the branch's current files, and the registry will not build a revision on
  content it has not verified. Run `modelctl mirror <repo>` first.

### The first download of a file

A file the registry already stores was verified before it was stored, and
is served as it is. The first download of a file is different, because
the file is not there yet.

**What the first client gets.** The registry starts fetching the file and
passes it on as it arrives. The client receives the first bytes as soon as
the upstream sends them, and the download finishes when the fetch does.
Clients that arrive while the fetch is running get the file from the same
fetch, from its beginning. Clients that arrive after it are served from
storage.

**What is guaranteed, in plain words.** For every other download, no byte
leaves the registry that has not been checked against its digest. For
this first one, bytes are sent before the check, because the check needs
the whole file. What still holds:

- The last mebibyte of the file is not sent until the whole file has
  arrived and matched its digest and size. A client can therefore never
  receive a complete file that failed the check.
- If the check fails, the registry cuts the connection. The client sees a
  download that ended short of the length it was told, which every HTTP
  client reports as an error. The server logs `aborted a download` with
  the reason. The same happens if the upstream fails part-way, or the
  registry is stopped.
- Nothing that failed the check is stored, recorded or served again.
- A client that was cut off holds the start of a file that was never
  verified, and will usually ask for the rest. The registry does not send
  it the rest: until it restarts, it answers a request for part of that
  file with the whole file, and it fetches and verifies the file
  completely before sending any of it. `huggingface_hub` then discards
  what it had and takes the whole file; while the upstream's content is
  still wrong it gets an error (`502`) and keeps nothing.
- Files of a mebibyte or less (configuration, tokenizer files) are never
  sent before they are verified.

**What is not guaranteed.** Two cases remain, both needing the upstream to
send bytes that do not match its own listing:

- *A client that is not `huggingface_hub`.* The rule above relies on the
  client replacing its partial file when a request for a range is
  answered with the whole file (`200`). `huggingface_hub` does, and
  `test/e2e` runs it; so does `modelctl pull`, which drops its `.part`
  file and takes the whole answer (before v0.4.0 it stopped with "registry
  did not honour the resume request" until the `.part` file was deleted
  by hand). A download tool that appends the answer to what it
  has regardless would end up with a damaged file. A tool that ignores
  the announced length and keeps a cut-off download as if it were whole
  has a file missing its last mebibyte, of unverified content.
- *A restart in between.* Which files are distrusted is kept in memory.
  If the registry restarts after cutting a download and before the client
  asks for the rest, and the upstream then sends correct content, the
  client is sent the rest and ends with a file whose start is unverified.
  `huggingface_hub` asks about a second after being cut off and fails if
  the registry is down then, so the registry would have to be back within
  that second.

If either matters to you more than the first download's speed, turn it
off.

**A slow or stalled upstream.** The registry passes on what it has and
sends nothing else, so a client waits exactly as long as the upstream
makes the registry wait. If the upstream sends nothing for longer than the
client's timeout (ten seconds for `huggingface_hub`), the client gives up
on that request; the fetch carries on. The same applies at the end of
the file: the last mebibyte is sent once the file is complete and checked,
so an upstream slower than about 100 kB/s keeps the client waiting more
than ten seconds for it. A client that then asks for the rest is served
it, from the same fetch or from storage.

**Turning it off.** `--pull-through-stream=false` (or
`REGISTRY_PULL_THROUGH_STREAM=false`) restores the strict behaviour: the
registry hands a file to a client only once all of it is stored and
verified, without exception. The first download of a large file then
sends nothing until the fetch is complete, so a client's first request
times out. Older clients then give up and report an error
(`huggingface_hub` 1.24.0 raises a read timeout); recent ones
(`huggingface_hub` 2.4.0) retry a few times and succeed if the fetch
finishes meanwhile. The fetch carries on regardless, and a retry once it
has finished is served at once.

**Your own repositories are never filled from upstream.** Pull-through
looks upstream for two kinds of repository only: one the registry does not
hold at all, and one that itself came from the upstream (by `modelctl
mirror` or by pull-through). A repository created here, by `modelctl
push`, `hf upload` or `create_repo`, is served as it is: a branch or
revision id it does not have is "not found", whatever a repository of the
same name on the hub contains, and the web UI keeps showing it as pushed
here. To bring upstream revisions into such a repository on purpose, run
`modelctl mirror`, which needs a token with the write role.

That rule protects names the registry already holds. For a name it does
not hold yet, **the allow list is the control**: without one, the first
client to ask for `my-team/model` before you have pushed it gets whatever
the hub has under that name, stored under your internal name. If you push
your own models to a registry that also has pull-through on, set
`REGISTRY_PULL_THROUGH_ALLOW` to the upstream namespaces you use and leave
your own namespaces out of it. The list is checked against the name in the
request and against the name the upstream reports after a rename.

**Who can trigger a fetch.** Anyone who is allowed to download. On a
private network that is what you want. Anywhere else, an open registry
with pull-through lets any visitor make it download and store any public
file, which fills your disk and uses your bandwidth. Each revision id a
visitor asks about is also recorded with its full file listing, so the
metadata database grows with every upstream commit that is asked for,
whether or not a file is ever downloaded. Close that with either or both
of:

- `--require-auth`, so only token holders can read, and therefore fetch;
- `--pull-through-allow` (or `REGISTRY_PULL_THROUGH_ALLOW`), a
  comma-separated list of patterns over the repository id, such as
  `meta-llama/*,google/*,*/*-GGUF`. Repositories that match nothing are
  served only if already stored.

  A pattern is matched against a repository's address on the Hub without
  the host: `namespace/name` for a model, `datasets/namespace/name` for a
  dataset. A `*` never matches a `/`, so `meta-llama/*` and `*/*-GGUF`
  name models only, as they did before the registry held datasets, and
  datasets are named with the `datasets/` prefix: `datasets/acme/*` for
  one namespace's datasets, `datasets/*/*` for all of them. With no allow
  list at all, both models and datasets are fetched.

The server logs a warning at start if pull-through is on with neither.

An allow list limits which repositories can be fetched, not how much of
them. Three further bounds:

- `REGISTRY_PULL_THROUGH_MAX_FILE_BYTES` (or
  `--pull-through-max-file-bytes`) is the largest file fetched on demand,
  in bytes; unset or `0` means no limit. A download of a larger
  file is refused with an error that names this setting and the
  `modelctl mirror` command that fetches the file deliberately. Listings
  and file metadata for such a file still answer.
- At most four fetches run at a time (`REGISTRY_PULL_THROUGH_CONCURRENCY`
  or `--pull-through-concurrency`; syncs of followed repositories take
  their files from the same slots) and at most 64 more wait their turn.
  A fetch carries on after the client that started it has gone, so this
  queue is what stops a client from stacking up fetches by asking and
  hanging up. When it is full, a request that would start another fetch
  is answered `503` with `Retry-After`, saying the registry is busy
  fetching; requests for files already stored, or already being fetched,
  are not affected.

  Requests without a token may start fetches in every slot but one. The
  last is kept for syncs and for requests with a token, of any role,
  and a request with a token that asks for a file already waiting for a
  slot lets that fetch take it. So anonymous downloads cannot hold up
  syncs or users with tokens; at worst those wait for each other. With
  `REGISTRY_REQUIRE_AUTH` every request has a token, and the slots are
  shared as before. With one slot, none is kept back. There is no bound
  per client address: many people can share one behind a proxy.

  A fetch that no client is waiting for and whose upstream has sent
  nothing for five minutes is stopped, and its slot given back
  (`modelregistry_pullthrough_stalled_total`); a client that asks again
  starts a new one. A fetch that a client is waiting for, or whose
  upstream is still sending, however slowly, is not stopped this way.
  Every fetch is stopped once it has run for
  `REGISTRY_PULL_THROUGH_TIMEOUT` (`--pull-through-timeout`, default
  `12h`), which a very large file on a slow link may need raised.
- `REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES` (or
  `--pull-through-max-total-bytes`) bounds what the registry stores, as
  far as pull-through goes; unset or `0` means no bound, as before. It is
  measured as the bytes of every stored file, however it came (pushed,
  uploaded, mirrored or pulled through), each counted once: what
  `modelregistry_storage_bytes` reports. A download that would start a
  fetch past it is refused with `507 Insufficient Storage` and a message
  that begins "registry full" and says what to do: free space with
  `modelctl delete` and `modelctl gc`, or raise the setting.
  `modelregistry_pullthrough_refused_full_total` counts the refusals.

  Only new fetches are refused. Files already stored are served, a
  download that joins a fetch already under way is not refused, listings
  and file metadata still answer, and uploads, `modelctl mirror` and
  syncs of followed repositories are not limited by it (use
  `REGISTRY_MAX_BLOB_BYTES` and the write role for those). So the bound
  can be passed by them, and then pull-through stops until space is
  freed.

  The check costs no scan per request. The stored bytes are counted from
  the database at most once every 15 seconds; in between, the registry
  adds what pull-through has fetched since and the sizes of the fetches
  under way. So space freed by a delete or `gc`, and bytes added by an
  upload, are seen up to 15 seconds later. It is not a quota on the disk:
  staging files, the database and backups are not counted, so leave
  room beside it. `507` rather than `503` is deliberate: a `503` clears by
  itself and clients retry it, while this waits for an operator, and
  `huggingface_hub` does not retry it.

Revision listings that pull-through records are not bounded by any of
these: each is a few rows in the database per file listed, and the allow
list and `REGISTRY_REQUIRE_AUTH` are what limit who can make the registry
record them. Watch free disk space, and see [Limits](#limits).

If you turn pull-through off later, revisions it recorded stay listed.
Their fetched files are served; a request for one that was never fetched
gets an error naming the `modelctl mirror` command that would fetch it.

## Mirroring from somewhere other than Hugging Face

`--upstream` (or `REGISTRY_UPSTREAM`) sets the hub to mirror from. Any
server that implements the same download API works, including another
Model Delivery registry, which is how you copy models between registries.

The upstream may be on a private network or on the same machine. What it
may not do is redirect the registry to a *different* host on a loopback,
private, link-local, shared (`100.64.0.0/10`), multicast or reserved
address, or an IPv6 address that stands for one of those (NAT64, 6to4):
such a redirect is refused, so that a hub
which is compromised or impersonated cannot make the registry fetch from
services only your network can reach. Redirects to public hosts, which is
how hubs hand out file content, are followed, without the upstream token.
A redirect to a host name that is not plain ASCII is refused too: hubs
name their hosts in ASCII, and other forms can stand for a local address.

**With an outbound proxy** (`HTTPS_PROXY` or `HTTP_PROXY` set in the
registry's environment; the upstreams themselves are reached through it
too) the check is weaker, because the registry no
longer knows where a host name leads: the proxy resolves it. What the
registry still does on a redirect to another host:

- refuses a host written as an IP address in the ranges above, before
  anything is sent;
- refuses a host name that is not plain ASCII;
- sends no upstream token to it.

What it does not do is resolve the host name and refuse it for leading to
a local address. A redirect to `internal.example.com` that resolves to
`10.0.0.5` is fetched by the proxy, and its answer reaches the registry
like any other. (A host the proxy is skipped for, through `NO_PROXY`, and
`localhost` and loopback addresses, which Go never sends through a
proxy, are connected to directly and checked as without one.) So when you
set a proxy, the proxy must enforce what the registry cannot: refuse
connections to loopback, private, link-local (`169.254.0.0/16`, where
cloud metadata services live), shared (`100.64.0.0/10`) and reserved
addresses, judged after it has resolved the name. Better still, let it
reach only your upstreams and the hosts they send file downloads to (for
Hugging Face, its own domain and its content delivery hosts).

One setup runs into this: mirroring from another registry that has
`REGISTRY_S3_REDIRECT=true` and a bucket on a private address. Its
downloads are redirects to that bucket, and the mirror fails with "the
upstream pointed at an address the registry does not follow". Turn
redirects off on the source registry while you copy from it, so that it
streams the files itself.

Use an `https://` upstream unless the network between the two is yours.

## Several upstreams

`--upstream` (or `REGISTRY_UPSTREAM`) can list more than one hub,
separated by commas, in the order you prefer them:

```bash
REGISTRY_UPSTREAM=https://huggingface.co,https://models.example.com
```

Every operation that goes upstream (`modelctl mirror`, with or without
`--all-refs` and with a branch, tag or revision id; pull-through listings
and file fetches; and the checks of followed repositories) asks them in
that order, for models and datasets alike, with two exceptions: a
repository the registry already holds is asked of its own upstream only
(below), and an upstream with a [scope](#scopes) is asked only about the
repositories its scope covers. When Hugging Face cannot be reached, the registry carries on from
the second; when that one is another Model Delivery registry, the two back
each other up. A single address, with no comma, means exactly what it
always has, and with one upstream nothing in this section changes how the
registry behaves.

**A repository belongs to the upstream it came from.** Once the registry
holds a repository from an upstream, by a mirror or by pull-through, its
branches, tags and file listings are asked of that upstream and of no
other. Another upstream in the list, before it or after it, cannot change
what the repository's names point at: not when someone creates the same
name there, and not while the repository's own upstream is down. Its
files can still come from any upstream that has the revision, because
each file is checked against the digest in the listing its own upstream
gave. This matters when a public hub is listed beside a private one:
otherwise whoever registers a private name on the public hub could have a
sync, or a request made while the private hub is down, record their
revision under that name. Up to v0.6.1 that could happen.

**A name the registry does not hold yet belongs to no upstream.** The
first upstream in order that has it answers, and the repository then
comes from that one. So until a private repository is recorded, a public
hub can still answer for its name: listed first, as soon as someone
creates the name there; listed second, while the private hub is down.
What you can do:

- Give the private hub a [scope](#scopes) that covers its namespaces.
  Those names are then asked of it alone, held or not, and the public hub
  is never asked about them.
- Mirror private repositories explicitly, with `modelctl mirror`, while
  the private hub is up, and keep their namespaces out of pull-through with
  `REGISTRY_PULL_THROUGH_ALLOW`.
- Require a token for downloads too (`REGISTRY_REQUIRE_AUTH`), so that
  only people you know can make the registry fetch on their request.
- Check where a repository comes from: `modelctl inspect` shows it
  (`Mirror of:` and `Names from:`), and `modelctl follow list` shows each
  followed repository's upstream by its place in the list.

**After upgrading from v0.6.1,** check the repositories that matter with
`modelctl inspect`: up to v0.6.1 a sync or a mirror answered by another
upstream recorded that upstream as where the repository comes from, and
the registry now keeps to what is recorded.

### Tokens

A token is a secret, so it comes from the environment only, and it is
tied to its upstream by its place in the list:

| Environment | Sent to |
|---|---|
| `REGISTRY_UPSTREAM_TOKEN` | the first upstream, as it always was |
| `REGISTRY_UPSTREAM_TOKEN_2` | the second |
| `REGISTRY_UPSTREAM_TOKEN_3` ... | the third, and so on |

Each token is sent to the scheme, host and port of its own upstream and
nowhere else: not to another upstream in the list, not along a redirect,
and not along a link to the next page of a listing. A numbered token for a
place the list does not have stops the server at start, with an error
naming the variable, and so does `REGISTRY_UPSTREAM_TOKEN_1` (the first
upstream's token has one name). **Tokens follow places, not addresses:
when you reorder the list, reorder the tokens with it.** The start-up log
lists the upstreams in order, each with whether it has a token, so a
mismatch shows there; `modelctl upstreams` shows the same.

A token passed to `modelctl mirror --upstream-token` (the API's
`upstream_token`) stands in for the first upstream's token for that one
request, and is sent to the first upstream only. The others are asked
with their own tokens, if they have one.

An upstream behind basic authentication can carry the user and password
in its address (`https://svc:password@models.internal`). They are sent to
that upstream, and the address is recorded with each repository and
revision with the password masked (`https://svc:xxxxx@models.internal`),
so readers of the registry never see it. Versions before this masking
recorded the password as written; it is masked wherever it is shown, but
it is still in those older records in the database and in its backups,
so change that password if such a registry's readers or backups are not
all trusted.

### How fallback works

For a revision of a repository the registry does not hold yet, step by
step (one it holds is asked of its own upstream only; see
[When upstreams disagree](#when-upstreams-disagree)):

1. The upstreams are asked in order. An upstream whose breaker is open
   (below) is skipped.
2. An upstream that has the revision answers with its listing, and the
   listing is taken whole from it. Listings are never merged.
3. One that does not have it ("not found") is not a failure: the next is
   asked.
4. One that fails (it cannot be reached, answers with a server error or
   `429`, refuses access, sends the registry to an address it does not
   follow, or sends an answer that cannot be used) has the failure
   recorded against it, and the next is asked.
5. Only when every upstream has been asked is the request answered with a
   failure, and with the most useful one: `404` if every upstream said
   "not found"; otherwise `502`, with a message that names each upstream
   by its place and host and what it answered (never a token, never an
   upstream's error page). When the worst of it was a refusal of access,
   the message says so.

A failure of the registry's own (a full disk) ends the attempts at once,
and is a `500` as always.

Once a revision's listing is recorded, each of its files can come from
any upstream that has that revision: a revision id names the same content
everywhere, and every file is verified against the digest in the
recorded listing, whichever upstream sends it. A file is asked of the
upstream that gave the listing first, then of the others in order. An
upstream that sends other bytes under the same revision id fails
verification, and nothing is stored from it.

A file that pull-through is sending to clients while it arrives (see
[the first download](#the-first-download-of-a-file)) moves to the next
upstream only if the first fails before sending a byte. Once bytes have
been sent, a failure is handled as it always was: the response is cut
off, the file is distrusted, and no other upstream is asked for the rest.

Each upstream keeps the existing time limits (30 seconds to connect, 15
for TLS, a minute for an answer to begin), so a request waits on each
upstream at most that long before it asks the next. So that a burst of
requests does not each wait to find the same upstream down, each upstream
has a **breaker**: after three failures in a row of the kind that says it
is down (it could not be reached, or it answered `5xx` or `429`), it is
*open* and skipped for 30 seconds; then the next request tries it alone
(*half-open*), and its answer closes the breaker or opens it again. With
one upstream the breaker never opens.

### When upstreams disagree

A revision id is the same everywhere. A branch or tag name is not: two
upstreams can point `main` at different revisions, and which is right
cannot be told from here. So:

- **For a repository the registry does not hold yet, the first upstream
  that has the repository decides its names.** A later upstream is asked
  for a branch or tag only when the earlier ones do not have the
  repository, or cannot be reached. An upstream that has the repository
  but not the name settles it: the answer is "not found", and later
  upstreams are not asked. (An upstream says which of the two it lacks
  with the `X-Error-Code` header Hugging Face and this registry send; one
  that does not say is taken not to have the repository.)
- **For a repository the registry holds, its own upstream decides, and
  no other.** That is the upstream its `upstream` field names: the one it
  was first recorded from. A sync asks only that upstream for the
  repository's branches and tags, `modelctl mirror` asks only that one for
  a branch, a tag or a revision id, and so does pull-through for one the
  registry lacks. A revision id is no exception: the registry cannot
  check a listing against its id, so a listing another hub gives under the
  same id is that hub's word, not the repository's own upstream's.
- **When that upstream cannot be reached, nothing about the repository's
  names changes.** A sync fails, with an error that names the upstream
  and says no other is asked, and reports each followed ref as `held`: it
  stays where it is. The follow list shows the failure (`last_error`,
  `failures`), and the check is retried with the usual back-off. A
  mirror, and a pull-through request for something the registry lacks,
  answer `502` and name the upstream. What the registry holds is served as
  always, and the files of a revision it has listed can still come from
  any upstream that has the revision.
- **A repository whose upstream is no longer configured** (you removed or
  changed that address) belongs to none: its names are asked of the
  upstreams in order, and the first mirror or sync that one answers binds
  it to that one. The server logs that once, at `INFO`, as `repository now
  comes from another upstream`, with both addresses. Pull-through does not
  bind it. With one upstream configured there is nothing to choose
  between, and the address is updated, as it always was, when a revision
  is recorded.

**Moving a repository to another upstream** is done on purpose, with an
admin token:

```bash
modelctl mirror acme/tiny --rebind              # or --all-refs --rebind
```

That asks the upstreams in order, as for a name the registry does not
hold, mirrors from the first that has the revision, and from then on the
repository comes from that one. The server logs it, as above. Use it when
a repository has really moved, or to take it from one hub to another while
the first is down for good. It needs an admin token because it changes
what every later sync asks. On a repository created here it is a plain
mirror.

Two things that v0.6.1 did are gone on purpose: a later upstream, asked
while an earlier one was down, no longer adds branches and tags to a
repository that came from the earlier one; and an earlier upstream,
once back, no longer takes over a repository recorded from a later one.

Tags never move, whichever upstream answers.

### Scopes

An upstream can be given a scope: the repositories it is asked about, in
the patterns of `REGISTRY_PULL_THROUGH_ALLOW`. For a private hub listed
beside a public one:

```bash
REGISTRY_UPSTREAM=https://huggingface.co,https://models.example.com
REGISTRY_UPSTREAM_SCOPE_2=acme/*,datasets/acme/*
# or: modelctl serve --upstream-scope 2=acme/*,datasets/acme/*
```

- **An upstream with a scope is asked only about what its scope
  matches.** Here the private hub is never asked about `meta-llama/...`.
- **A repository a scope matches is asked only of the upstreams whose
  scope matches it.** Here `acme/secret` is asked of the private hub
  alone, whether the registry holds it or not, and whether the private
  hub is up or not. Without the scope, the public hub would answer for a
  name the registry does not hold yet, as described above.
- **Unscoped upstreams are asked about everything no scope matches,** in
  order, as before.

Scopes apply to names and to file content alike. Two upstreams may claim
the same pattern: the repositories it matches are then asked of both, in
order. A pattern is matched over the whole key, so `acme/*` names models
and `datasets/acme/*` datasets. A pattern that cannot match any
repository (one with no slash, or three parts that do not start with
`datasets`) stops the server at start, and so does a scope for a place
the list does not have, or `REGISTRY_UPSTREAM_SCOPE_1` (the first
upstream's is `REGISTRY_UPSTREAM_SCOPE`). With one upstream, a scope
limits what it is asked about, and anything else is not found.

**A repository its own upstream's scope no longer covers** (after the
scope was changed) is left as it is: the server starts and logs a warning
naming up to five such repositories and how many there are, and nothing
about their branches, tags and listings changes until each is moved, as
if its upstream were down. A sync of one fails and reports its refs as
`held`, with an error that says to move it; `modelctl inspect` shows
`Names from: none`, and `modelctl follow list` shows `out of scope`. Move
it with `modelctl mirror --rebind`, which asks the upstreams whose scope
covers it, or change the scope back.

### Chaining registries

Two registries can each list the other ahead of Hugging Face, or a site
registry can list a regional one and then the hub:

```bash
# registry B: ask A first, then the hub itself
REGISTRY_UPSTREAM=https://registry-a.example,https://huggingface.co
REGISTRY_UPSTREAM_TOKEN=md_...        # a read token issued by registry A
REGISTRY_UPSTREAM_TOKEN_2=hf_...      # a Hugging Face token
```

With A down, B serves what the hub has; with the hub down, B serves what
A has. That is for repositories B does not hold yet: one B holds keeps
taking its branches, tags and listings from the upstream it came from,
while its files can come from either. Every copy is verified against the
digests in the listing, so a registry in the chain cannot hand on bytes
other than the ones the listing names.

Registries that list each other do not ask in circles. Every request a
registry sends to an upstream names the registries the question has
passed through, in an `X-Registry-Via` header, each by an id it makes up
when it starts. A registry that finds itself there answers from what it
holds and asks no upstream, so the one that asked goes on to its next
upstream: with A and B each listing the other and then Hugging Face, a
model neither holds is fetched from Hugging Face on the first request. A
hub that is not a registry ignores the header. If a proxy between two
registries removes it, a model neither holds waits for the upstream
timeout, a minute, before the next upstream is asked; let the header
through.

### What it does not do

- It does not merge listings, or pick the newer of two branches.
- It does not ask another upstream for the names of a repository it
  holds, even while that repository's own upstream is down.
- It does not move a repository to another upstream by itself, except
  one whose upstream is no longer configured. `modelctl mirror --rebind`
  does it on purpose.
- It does not move to another upstream in the middle of a file already
  being sent to a client.
- It does not apply a scope to what the registry already holds: a
  repository is served from here whatever the scopes say.
- It does not spread load: the first upstream that answers takes every
  request, and the others are asked only when it does not have what is
  asked for, or fails.
- It does not remember which upstream has which repository, beyond where
  each repository and revision was recorded from, and its breakers, which
  last until a restart.

### Seeing how they are doing

`modelctl upstreams` (the `admin` role; `GET /api/v1/upstreams`) lists the
upstreams in order, each with its scope when any upstream has one,
whether it has a token, its breaker, and when it last answered and last
failed, with the cause:

```text
#  UPSTREAM                    TOKEN  BREAKER  LAST SUCCESS      LAST FAILURE
1  https://huggingface.co      yes    open     2026-11-20 09:12  2026-11-20 09:40: it answered 503 (unavailable)
2  https://models.example.com  no     closed   2026-11-20 09:41  -
```

With a scope, a `SCOPE` column follows the address, and an upstream
without one shows `the rest`.

`modelctl inspect` shows which upstream a repository's names are asked
of (`Names from:`), and `modelctl follow list` shows each followed
repository's upstream by its place in the list, `not configured`, or
`out of scope`; the API has the same as `upstream_position` and `binding`.

With several upstreams the metrics count each by its place in the list
(the `upstream` metrics, under [Monitoring](#monitoring)), and the
alerts there include one for an upstream failing for ten minutes.
A revision's `upstream` field in the API says which upstream it came
from.

## Backup and restore

There are two things to protect:

- **Model files** (`blobs/`, or the bucket). They are named by their
  SHA-256 and never change once written.
- **The metadata database** (`registry.db`). It is small, and it is the
  only record of which files make up which revision, plus the tokens.
  Without it the files are a pile of digests.

The registry backs up the database itself. It does not copy model files.

### Scheduled backups

```bash
REGISTRY_BACKUP_INTERVAL=1h   # off unless set; at least 1m (--backup-interval)
REGISTRY_BACKUP_KEEP=48       # how many to keep (default 48; 0 keeps all) (--backup-keep)
```

Every interval the server takes a consistent snapshot while it keeps
serving, runs SQLite's integrity check on it, and stores it next to the
model files:

- with S3 storage, in the same bucket under `backups/` (inside
  `REGISTRY_S3_PREFIX` if one is set), which puts it off the server;
- with filesystem storage, in `backups/` in the data directory. That
  protects against a damaged database, not a lost disk: copy the directory
  elsewhere, or use `modelctl backup download` from another machine.

Backups are named by time, `registry-20261118T140000Z.db`, and the oldest
beyond the keep count are removed, so that exactly that many are left. A
second backup taken in the same second is named
`registry-20261118T140000Z_2.db`; it does not replace the first, and a
name is not used again once its backup has been removed. From the tenth
of one second on, the number is preceded by a letter that says how many
digits it has (`_9`, `_a10`, ... `_a99`, `_b100`), which keeps the names
in the order the backups were taken wherever they are sorted as text.
Versions before v0.4.0 wrote `_10` there, and a later backup in a second
whose first had been removed took the plain name again, was listed as the
oldest, and left one backup more than the keep count. Backups with the
older names are listed, restored and removed like any other, in the order
they were taken.

A failed backup is logged as an error and the schedule carries on; alert
on the age of the last backup (see [Monitoring](#monitoring)), or on the
log line `scheduled metadata backup failed`. A backup that was stored but
could not be followed by the removal of old ones is not a failure: it is
logged as a warning (`old backups beyond the number to keep could not be
removed`), and `modelctl backup now` prints the warning.

A stored backup contains token hashes (not the tokens) and the full
catalogue. Anyone who can read the bucket can read it.

Protect write access to `backups/` as you protect the admin token. A
restore installs the tokens a backup holds, admin tokens included, so
whoever can put a file there can put their own token into the next
restore, and `REGISTRY_RESTORE_IF_EMPTY` restores without anyone looking.
Restore checks what it can: the file must be intact, of a schema version
this registry knows, and hold exactly the tables and indexes the registry
writes at that version, with no trigger or view added. It cannot tell a
token the registry recorded from one written into a copy by hand.

"Newest" means the last name in the order above, not the time a file was
stored. That order is not a defence either way: whoever can write a name
far in the future can as well overwrite the newest backup under its own
name. If you find a backup you did not expect, restore by `--name`, and
remove it.

### On demand

```bash
modelctl backup now                 # take one and store it, as above
modelctl backup list
modelctl backup download snap.db    # a fresh snapshot to a local file, verified on arrival
```

These need an admin token. `download` is the way to keep copies somewhere
of your own choosing, for example from a scheduled job.

### Restore

Stop the registry, then:

```bash
modelctl restore --latest               # newest stored backup
modelctl restore --name registry-20261118T140000Z.db
modelctl restore snap.db                # a downloaded snapshot
```

`restore` takes `--data` and the same storage settings as `serve`
(`--storage` and the `--s3-*` flags, or `REGISTRY_STORAGE` and the
`REGISTRY_S3_*` variables), so it finds the stored backups. It
verifies the snapshot first, and refuses a file that is damaged, is not a
registry database, was written by a newer version, or has a schema other
than the one the registry writes at its version (a table, index, trigger
or view added, removed or changed). It will not
overwrite an existing database unless you pass `--replace`, and then the
old one is kept beside it as `registry.db.before-restore-<time>`, together
with its write-ahead log (`...-wal`, `...-shm`) if the registry did not
stop cleanly, so nothing it had committed is lost from the kept copy. If
the restore fails, the old database is put back where it was.

### A server whose disk does not outlive it

With S3 storage the server's disk holds only the database. Set

```bash
REGISTRY_RESTORE_IF_EMPTY=true   # or pass --restore-if-empty
```

and a server that starts with no database restores the newest stored
backup before serving; with no backup either, it starts as a new registry.
A data directory that already has a database is never touched. In
Kubernetes this means a replaced volume recovers by itself:

```yaml
env:
  - name: REGISTRY_STORAGE
    value: s3
  - name: REGISTRY_BACKUP_INTERVAL
    value: 1h
  - name: REGISTRY_RESTORE_IF_EMPTY
    value: "true"
```

Run one replica. Two servers restoring the same backup would each record
revisions the other cannot see.

### What a restore loses

A backup is a point in time. Revisions, tokens and deletions recorded
after it are not in it: at most one interval of changes with scheduled
backups. The files of lost revisions are still stored, but the registry no
longer knows them; push or mirror those revisions again. With pull-through
caching, lost entries are fetched again on the next request.

If you ran `modelctl gc` or `modelctl delete` after the backup you are
restoring, some restored revisions may list files that were removed.
Downloads of those files fail until the revision is pushed or mirrored
again.

### What a restore brings back

**Tokens you revoked after the backup was taken work again.** A backup
holds the tokens as they were at that moment, so restoring it undoes every
revocation made since, and that includes the automatic restore of
`REGISTRY_RESTORE_IF_EMPTY`. After any restore, run `modelctl token list`
and revoke again whatever should not be there. If a token was revoked
because it leaked, do this before the registry is reachable again.

An admin token supplied with `REGISTRY_ADMIN_TOKEN` or
`REGISTRY_ADMIN_TOKEN_FILE` is not affected: it is applied at every start
and replaces the restored one.

### Copying everything by hand

Stop the server, copy the data directory, start the server. Without
stopping, copy `blobs/` first and take the database second with
`modelctl backup download`, so every file the database mentions is in the
copy.

## Freeing space

```bash
modelctl delete acme/old-model --yes   # removes its files unless another repository uses them
modelctl gc                            # removes files nothing references (failed mirrors, abandoned pushes)
```

`gc` leaves files newer than one hour alone, in case a push is still in
progress. `delete` leaves a file alone for the same hour only if a push or
mirror has just stored it again or asked about it; a later `gc` removes it
if nothing came to use it.

If storage refuses to remove some of the files, the command has still done
what it was asked (the repository is deleted, the rest is freed): it exits
`0` and prints a warning on standard error, and the server's log has the
reason, one line for each file that could not be removed, naming it by
its digest. The counts the command prints are the files that were really
removed. What was left behind is wasted space and nothing more, and the
registry still has its record of those files: once the storage is put
right, run `modelctl gc` and it removes them. Nothing has to be removed
by hand. (Before v0.4.0 the registry dropped its record of such a file
even though the file stayed, counted it as freed, and no later `gc` found
it; files left behind by an earlier version still have to be removed from
storage by hand.)

Two rare cases are different. If storage reported a failure and the file
turns out to be gone, it is counted as removed. If the record itself
cannot be put back, because the database fails at that moment, the log
line says so, and that one file is not found by a later `gc`.

## Checking stored files

Every file is checked against its digest when it is stored. After that the
registry trusts its storage: a download compares the stored size with the
recorded one and nothing more. `modelctl verify` asks the question again
of everything the registry holds:

```bash
modelctl verify
```

```
Checking 1204 stored files, 86.3 GiB. This reads every one of them in full.
damaged     9f2c...e41a  4.2 GiB
            blob verification failed: its content now has sha256 77ab...
            used by meta-llama/Llama-3.2-1B
modelctl verify: 1 of 1204 stored files failed the check. ...
```

It needs an admin token. It exits `0` when every file is present and
matches its digest and `1` otherwise, so it can run from a scheduled job
that alerts on failure; `--json` gives the totals and the list of problems.

Each file is reported as one of:

| | |
|---|---|
| `missing` | The registry has a record of the file and storage holds nothing under its name. |
| `damaged` | The stored bytes are the wrong size, or no longer hash to the file's digest: a failing disk, an interrupted copy, or something other than the registry writing to the bucket or to `blobs/`. |
| `unreadable` | The file could not be read, so nothing is known about its content. An unreachable bucket looks like this. Fix the storage and run the check again. |

What to expect:

- **It reads everything.** On local disk that is I/O for the whole store.
  With S3 storage every object is downloaded through the registry, which
  your provider may charge for. Run it when the cost is acceptable, not on
  every deploy.
- **The registry keeps serving.** The check takes no lock, reads one file
  at a time, and uses a fixed amount of memory whatever the file sizes.
- **Stopping the command stops the check.** It can simply be run again.
- **It changes nothing.** Damaged files are reported and left in place.
- **It checks what the registry has a record of.** Objects in the bucket
  that the registry does not know are not looked at, and files that
  pull-through has listed but never fetched have nothing stored to check.

To put a file right you need its correct content again, from wherever it
came from.

1. Upload the correct content under the same digest. It is accepted only
   if it hashes to that digest, and it then replaces whatever is stored
   under that digest, damaged or not:

   ```bash
   curl -X PUT -H "Authorization: Bearer $MODELCTL_TOKEN" --data-binary @model.safetensors \
     http://localhost:8080/api/v1/blobs/<digest>
   ```

   On Windows, with filesystem storage, a copy that is being downloaded
   cannot be replaced; the upload then fails with a message saying so, and
   can be sent again.
2. Run `modelctl verify` again.

`modelctl push` and `modelctl mirror` do not repair a file: both skip
content the registry already has a record of. For a file that belongs to
mirrored repositories only, the other way is to `modelctl delete` each
repository that uses it, which removes the stored copy, and mirror them
again.

## Monitoring

`GET /metrics` answers in the Prometheus text format: what the cache is
doing, how the upstream is behaving, how much is stored, and whether
backups are being taken. Nothing has to be turned on.

**Access.** The endpoint follows read access, like browsing: it is open
when downloads are open, and with `--require-auth` it needs a token with
at least the `read` role, sent as a bearer token. Make one for the
scraper:

```bash
modelctl token create prometheus --role read
```

```yaml
scrape_configs:
  - job_name: model-registry
    scrape_interval: 30s
    static_configs:
      - targets: ["models.example.com:8080"]
    # Only with --require-auth:
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/model-registry.token
```

**What the metrics never say.** No label is taken from a request: there
is no repository, revision, file path, token name or client address
anywhere in the output. Labels have a few fixed values each (a class of
route, a method, a class of status, an outcome, the storage backend, an
upstream's place in the list, never its address), so
the output tells a reader how much the registry holds and how busy it is,
not what it holds, and it does not grow with the number of models.

**How to read them.**

- Counters count since the server started, and start again from zero at a
  restart, as Prometheus expects.
- The counts of what the registry holds (`modelregistry_repositories`,
  `modelregistry_revisions`, `modelregistry_storage_blobs`,
  `modelregistry_storage_bytes`, `modelregistry_pending_files`,
  `modelregistry_pending_bytes`) come from one query over the metadata
  database, made at most every 15 seconds however often the endpoint is
  read. Storage is never listed or read for a scrape, so a scrape costs the
  same with a bucket of any size.
- `modelregistry_backup_last_success_timestamp_seconds` is right from the
  first scrape after a restart: until this process has taken a backup, it
  is the time of the newest backup in storage. It is `0` when there is no
  backup at all.
- The verify metrics describe runs since the server started and are `0`
  until one has finished; they are not kept across a restart.

| Metric | Type | Labels | What it is |
|---|---|---|---|
| `modelregistry_build_info` | gauge | `version` | Always `1`; the label is the running version. |
| `modelregistry_process_start_time_seconds` | gauge | | When the server started (Unix time). |
| `modelregistry_http_requests_total` | counter | `route`, `method`, `code` | Requests answered. `route` is one of `download` (a file of a revision), `upload` (a request whose body is model content), `api` (`/api/v1`), `task` (the API requests that last as long as their job: mirror, verify, snapshot download, syncing one repository), `hf` (Hugging Face metadata and upload steps), `ui`, `probe` (`/healthz` and `/metrics`), `other`. `method` is `GET`, `HEAD`, `POST`, `PUT`, `DELETE` or `other`. `code` is `1xx` to `5xx`. A series appears once a request of its kind has been answered. |
| `modelregistry_http_requests_in_flight` | gauge | | Requests being answered now, the scrape among them. |
| `modelregistry_http_request_duration_seconds` | histogram | `route` | How long requests took, for the routes `api`, `hf`, `ui`, `probe` and `other`. Transfers (`download`, `upload`) and `task` requests are not timed: they last as long as the file or the job. |
| `modelregistry_download_requests_total` | counter | `cache` | `GET` requests for a file: `hit` when its content was already stored, `miss` when it had to be fetched from the upstream first (whether or not the fetch then succeeded). `HEAD` requests are not counted. |
| `modelregistry_download_redirects_total` | counter | | `GET` requests answered with a redirect to the object store (`--s3-redirect`). They are hits too. |
| `modelregistry_download_bytes_total` | counter | `source` | File content the registry itself sent: `store` from storage, `fetch` from a pull-through fetch still in flight. Redirected downloads send none. |
| `modelregistry_pullthrough_listings_started_total` | counter | | Lookups of a revision's file listing upstream, started. |
| `modelregistry_pullthrough_listings_total` | counter | `outcome` | Listing lookups finished: `succeeded`, `not_found` (the upstream does not have it, or it belongs in a repository created here), `upstream` (the upstream failed, or listed something the registry does not accept), `local` (the registry failed), `cancelled` (the server was stopping). |
| `modelregistry_pullthrough_fetches_started_total` | counter | | File fetches started. Requests for a file already being fetched join that fetch and start none. |
| `modelregistry_pullthrough_fetches_total` | counter | `outcome` | File fetches finished: `succeeded`, `upstream` (unreachable, an error answer, a file it no longer has), `verification` (the content did not match its digest or size), `local` (the registry failed, for example a full disk), `cancelled` (the server was stopping). |
| `modelregistry_pullthrough_fetched_bytes_total` | counter | | Bytes downloaded from the upstream by fetches that succeeded. |
| `modelregistry_pullthrough_fetches_in_flight` | gauge | | Pull-through jobs running now (file fetches and listing lookups). At most `REGISTRY_PULL_THROUGH_CONCURRENCY` (four) file fetches run at once. |
| `modelregistry_pullthrough_fetches_waiting` | gauge | | Jobs waiting for a slot; at most 64. |
| `modelregistry_pullthrough_queue_full_total` | counter | | Requests answered `503` because that queue was full. |
| `modelregistry_pullthrough_stalled_total` | counter | | File fetches stopped because no client was waiting for them and the upstream had sent nothing for five minutes. They are also counted in `modelregistry_pullthrough_fetches_total` as `upstream`. |
| `modelregistry_pullthrough_refused_full_total` | counter | | File fetches refused with `507` because they would take what the registry stores past `REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES`. Always `0` without that setting. |
| `modelregistry_pullthrough_streams_started_total` | counter | | Responses that began sending a file while it was still being fetched. |
| `modelregistry_pullthrough_streams_aborted_total` | counter | | Such responses cut off because the fetch failed, the content did not verify, or the server stopped. |
| `modelregistry_pullthrough_distrusted_files` | gauge | | Files whose streamed fetch failed after bytes were sent; see [the first download](#the-first-download-of-a-file). Back to `0` at a restart. |
| `modelregistry_upload_blobs_total` | counter | | Files received from uploads (`modelctl push`, Hugging Face clients) and stored. |
| `modelregistry_upload_bytes_total` | counter | | Their bytes. |
| `modelregistry_commits_total` | counter | `source` | Requests that recorded a revision: `push` (the registry API and Hugging Face uploads), `mirror`, `pull_through` (a listing recorded on demand). |
| `modelregistry_mirrors_started_total` | counter | | Mirror requests that began copying a revision. |
| `modelregistry_mirrors_total` | counter | `outcome` | Mirrors finished: `succeeded` or `failed`. |
| `modelregistry_mirror_fetched_bytes_total` | counter | | Bytes downloaded from the upstream by mirrors that succeeded. |
| `modelregistry_sync_checks_total` | counter | | Checks of a followed repository that finished, scheduled and asked for, whatever came of them. A check cut short by the server stopping is not counted. |
| `modelregistry_sync_changes_total` | counter | | Checks that added or moved a ref. |
| `modelregistry_sync_failures_total` | counter | `outcome` | Checks that failed: `upstream` (unreachable, or an error answer), `verification` (content did not match its digest), `not_found` (the upstream does not have the repository or the followed branch), `local` (the registry failed). When several refs failed, the gravest is counted: `local`, then `verification`, then `upstream`, then `not_found`. |
| `modelregistry_sync_fetched_bytes_total` | counter | | Bytes downloaded from the upstream by checks. |
| `modelregistry_followed_repositories` | gauge | | Repositories on the follow list. |
| `modelregistry_sync_oldest_success_age_seconds` | gauge | | Seconds since the followed repository that has gone longest without a successful check last had one (or was followed, if it never has); `0` when none is followed. |
| `modelregistry_upstream_requests_total` | counter | `upstream` | Attempts at each upstream: a revision's listing, a repository's refs or a file asked of it (redirects and the pages of one listing are one attempt). `upstream` is the upstream's place in the list, `1` to `8`, never its address. The upstream metrics have series only when [several upstreams](#several-upstreams) are configured. |
| `modelregistry_upstream_skipped_total` | counter | `upstream` | Attempts not made because the upstream's breaker was open: the next upstream was asked instead. |
| `modelregistry_upstream_failures_total` | counter | `upstream`, `cause` | Attempts that failed: `unavailable` (unreachable, or it answered `5xx` or `429`; only this opens the breaker), `auth` (it refused access), `unsafe` (it pointed at an address the registry does not follow), `invalid` (an answer that could not be used), `verification` (content that did not match its digest). "Not found" is an answer, not a failure. |
| `modelregistry_upstream_served_total` | counter | `upstream`, `what` | What each upstream provided: `listing` (a revision's listing or a repository's refs) or `file`. |
| `modelregistry_upstream_breaker_state` | gauge | `upstream` | Each upstream's breaker: `0` closed, `1` half-open (the next request tries it), `2` open (skipped). |
| `modelregistry_upstream_last_success_timestamp_seconds` | gauge | `upstream` | When the upstream last answered, with what was asked for or "not found" (Unix time); `0` if it has not since the server started. |
| `modelregistry_upstream_last_failure_timestamp_seconds` | gauge | `upstream` | When an attempt at it last failed (Unix time); `0` if none has. |
| `modelregistry_repositories` | gauge | | Repositories held. |
| `modelregistry_revisions` | gauge | | Revisions recorded, over all repositories. |
| `modelregistry_storage_blobs` | gauge | `backend` | Stored files, each distinct content once. `backend` is `filesystem` or `s3` (`other` is never seen outside tests). |
| `modelregistry_storage_bytes` | gauge | `backend` | Their total size: what the registry takes up in storage. |
| `modelregistry_pending_files` | gauge | | Files that revisions list and that have not been fetched from the upstream. |
| `modelregistry_pending_bytes` | gauge | | Their total size: what fetching everything listed would add. |
| `modelregistry_backup_last_success_timestamp_seconds` | gauge | | When the newest metadata backup was stored (Unix time); `0` with none. |
| `modelregistry_backup_last_size_bytes` | gauge | | Its size. |
| `modelregistry_backups_total` | counter | `outcome` | Backups attempted, scheduled and on demand: `succeeded` or `failed`. |
| `modelregistry_backup_prune_failures_total` | counter | | Backups that were stored and could not be followed by the removal of old ones. |
| `modelregistry_verify_last_run_timestamp_seconds` | gauge | | When the last `modelctl verify` run that checked every file finished (Unix time). |
| `modelregistry_verify_last_run_blobs` | gauge | `status` | What that run found: files that were `ok`, `missing`, `damaged`, `unreadable`. |
| `modelregistry_verify_runs_total` | counter | `outcome` | Verify runs: `succeeded` (every file was checked, whatever was found) or `failed` (the run stopped early). |

**The cache hit ratio** is the share of downloads that did not need the
upstream:

```promql
sum(rate(modelregistry_download_requests_total{cache="hit"}[1h]))
  / sum(rate(modelregistry_download_requests_total[1h]))
```

A registry that only serves what was pushed or mirrored to it sits at 1.
With pull-through it starts low and rises as the models your clients use
are fetched; `modelregistry_pending_bytes` falling to a floor says the
same thing from the other side.

**Alerts worth having.**

```yaml
groups:
  - name: model-registry
    rules:
      # No backup for two intervals (here, hourly backups). It also fires
      # when there is no backup at all, since the timestamp is then 0.
      - alert: RegistryBackupTooOld
        expr: time() - modelregistry_backup_last_success_timestamp_seconds > 2 * 3600
        for: 10m
      # More than one fetch in ten is failing because of the upstream.
      - alert: RegistryUpstreamFailing
        expr: |
          sum(rate(modelregistry_pullthrough_fetches_total{outcome=~"upstream|verification"}[15m]))
            / sum(rate(modelregistry_pullthrough_fetches_total[15m])) > 0.1
        for: 15m
      # Clients are being turned away because fetches are queued up.
      - alert: RegistryFetchQueueFull
        expr: increase(modelregistry_pullthrough_queue_full_total[10m]) > 0
      # A followed repository has not synced for three intervals (here,
      # REGISTRY_SYNC_INTERVAL=1h). The log line "sync failed" names it.
      - alert: RegistryMirrorNotSyncing
        expr: modelregistry_sync_oldest_success_age_seconds > 3 * 3600
        for: 10m
      # With several upstreams: one of them has been failing for ten
      # minutes. It has failed since it last answered, and has not answered
      # for 10m. The upstream label is its place in the list. The
      # repositories recorded from it are not checked until it answers.
      - alert: RegistryUpstreamDown
        expr: |
          modelregistry_upstream_last_failure_timestamp_seconds
            > modelregistry_upstream_last_success_timestamp_seconds
          and time() - modelregistry_upstream_last_success_timestamp_seconds > 600
        for: 5m
```

The upstream alert stays quiet while nothing asks the upstream at all;
`modelregistry_upstream_breaker_state == 2` held for ten minutes says the
same thing while requests are arriving.

**One page for one outage.** A followed repository is checked only at the
upstream it was recorded from, so while that upstream is down its checks
fail (`modelregistry_sync_failures_total{outcome="upstream"}`), and after
three intervals `RegistryMirrorNotSyncing` fires as well. That is two
alerts with one cause. The registry does not hide either: silence the
second one where alerts are routed. In Alertmanager:

```yaml
inhibit_rules:
  - source_matchers: [alertname="RegistryUpstreamDown"]
    target_matchers: [alertname="RegistryMirrorNotSyncing"]
    equal: [instance]
```

`equal` names the label that tells one registry from another in your
setup. The sync alert is then quiet for that registry while any of its
upstreams is down, also for a repository recorded from an upstream that is
up, and returns if checks still fail once the upstream answers. With one
upstream there are no upstream series, and `RegistryMirrorNotSyncing` is
the alert for the upstream being down.

Three more that cost nothing to add: `modelregistry_verify_last_run_blobs{status!="ok"} > 0`
(a verify run found damage), `increase(modelregistry_pullthrough_fetches_total{outcome="local"}[15m]) > 0`
(the registry itself cannot store what it fetches, usually a full disk),
and `increase(modelregistry_backups_total{outcome="failed"}[1h]) > 0`.

The metrics do not replace the log. A failure is counted by kind; which
repository and file it was, and the upstream's reason, are in the log
line of that failure.

## Logs

The server writes its log to standard error, one line per event. With no
setting it is text, `key=value` pairs after the time, level and message.
`--log-format json` (`REGISTRY_LOG_FORMAT=json`) writes the same lines as
one JSON object each, with the keys `time`, `level` and `msg` followed by
the line's own. `--log-level` (`REGISTRY_LOG_LEVEL`) sets the least severe
line written: `debug`, `info` (the default), `warn` or `error`.

Keys an operator can rely on, in both formats:

- `error`: why something failed.
- `repo`, `sha`, `path`: the repository (`namespace/name`, or
  `datasets/namespace/name`), the revision id and the file a line is about.
- `took`: how long something took. Text shows it as `1.5s`; JSON as a
  number of milliseconds (`1500`, or `0.25` for a quarter of one).
- `request_id`, `trace_id`, `span_id`: on every line written while a
  request is served. See below.

No token, upstream password or `Authorization` header is ever logged. The
one exception is the admin token generated at first start, which is
printed once (see [the first admin token](#the-first-admin-token)).

### Joining a request's lines

Every request gets three ids, and every line written while it is served
carries them, after the line's own keys:

- `request_id` is the one to search for. The answer carries it in its
  `X-Request-Id` header, so a user can quote it. It is the `X-Request-Id`
  a proxy in front sent, when that is 1 to 64 letters, digits, `-`, `_`
  or `.`, so proxy and registry lines join on it; otherwise it is the
  registry's `span_id`.
- `trace_id` is the trace of a caller that sent a valid W3C `traceparent`
  header, and otherwise one the registry makes for the request. A client
  that traces its calls finds the registry's lines under its own trace.
- `span_id` is the registry's own handling of the request, new for each.

Work a request starts and that outlives it, a pull-through fetch or a
sync asked for through the API, logs with that request's `request_id` and
`trace_id`, and no `span_id`. Another request that waits on the same fetch
finds it under the first one's ids. Scheduled syncs and backups belong to
no request and carry no ids; their lines name the repository (`repo`) or
the backup.

`trace_id` and `span_id` are the names OpenTelemetry log pipelines read,
so a Collector links these lines to traces without mapping.

### The access log

With `--access-log` (`REGISTRY_ACCESS_LOG=true`) the server writes one
line for each request once it has been answered, at `info`, with the
message `request`:

| Key | |
|---|---|
| `method` | The request's method |
| `route` | Its class of route, as the metrics count it: `download`, `upload`, `api`, `task`, `hf`, `ui`, `probe` or `other` |
| `path` | The path. The query string is never logged: a signed upload URL carries its grant there |
| `status` | The status answered |
| `bytes` | The bytes of the body sent |
| `took` | How long the request took |
| `token_name` | The name of the token the request was authenticated with, when it was. Never the token |
| `parent_span_id` | The caller's span, when it sent a valid `traceparent`. Only this line has it |

and the ids, as on every line of the request. Health checks and metrics
scrapes that succeed are left out; one that fails is logged.

It is off by default. A client downloading a large file sends many range
requests for it, and a busy registry would write a line for each, where
it writes none today. It is its own setting rather than part of
`--log-level debug`, so that it can be on without the debug lines, and off
without losing them.

### Sending the log to OpenTelemetry

Run the registry with `--log-format json` and let an OpenTelemetry
Collector read its standard error: the `filelog` receiver over the
container's log files, with its `json_parser` operator, is the usual way.
Parse `time` as the timestamp, `level` as the severity, and `trace_id` and
`span_id` with its `trace_parser`, and each record carries the request's
trace context. The metrics reach the same Collector through its
`prometheus` receiver, scraping `/metrics` as above. Traces from the
registry itself are not there yet; see the [roadmap](roadmap.md).

## Stopping the server

`modelctl serve` stops on an interrupt or `SIGTERM`. It stops accepting
requests, cancels the pull-through fetches in progress, a sync of a
followed repository and a scheduled backup if one is running, and waits up
to 30 seconds for those and for transfers in flight before it exits. A
sync that was cut short records nothing and moves no ref; the next check
starts it again. A client that was waiting on a fetch
is answered `503` with `Retry-After`; the fetch starts again on its next
request. A client that was being sent a file while it was fetched has its
download cut short, as it would be by a failed fetch (see
[the first download](#the-first-download-of-a-file)). A backup that was
cut short stores nothing.

A request still running after 30 seconds is cut off: its connection is
closed and the work it started (a mirror, a verify run, an upload) is
cancelled. The server then waits up to 10 seconds more for that work to
stop before it closes its database, and logs an error if some of it has
not. Uploads cut off this way leave nothing visible: the part received is
cleared from `tmp/` at the next start. Give the process at least 40
seconds before it is killed (on Kubernetes, raise
`terminationGracePeriodSeconds` from its default of 30 to 45 or so).

## Upgrading

Replace the binary or the image and restart. The database schema is
versioned; a newer server upgrades it at start, in one transaction, so a
start that is interrupted, by a crash or by stopping the server while it
upgrades, leaves the old version to be upgraded again. A
server refuses to open a data directory written by a newer version than
itself, so take a backup before upgrading if you might need to go back.

A backup taken by an older version can be restored by a newer one, and is
upgraded when the server opens it.

The version that added datasets (schema version 3) rebuilds the table of
repositories and makes every existing repository a model. It also
reserves the namespace `datasets`: a model already in it, say
`datasets/old`, stays readable at its usual addresses and can be deleted,
but takes no new revisions; push its content to another name to keep
working on it.

The version that added several upstreams (schema version 5) adds a
column to the table of revisions, so that each one records the upstream
it came from. Nothing else changes, and revisions already stored read as
before. As with every schema change, the previous version refuses to open
the upgraded data directory, so take a backup before upgrading if you
might go back.

## Limits

- Run one server per data directory. Two processes against the same
  directory are not supported.
- Keep the data directory on a local filesystem. SQLite over a network
  filesystem (NFS, SMB) is unreliable. This applies with S3 storage too,
  since the database stays in the data directory.
- There is no built-in rate limiting and no cap on connections. Use the
  reverse proxy for both if the registry is public.
- There is no storage quota. The settings under
  [Limits on what a request may send](#limits-on-what-a-request-may-send)
  bound single files and requests, not the total.

## Limits on what a request may send

File transfers have no time limit, because model files are large. By
default they have no size limit either. That applies to a transfer once
the registry has let it through: a token with the write role on an upload
route, or a signed upload URL that holds. Until then, and for a transfer
that is refused, the body is held to the 30 seconds below like any other,
and a refused client cannot keep its connection by sending its body
slowly. Everything else a client sends is small, and is held to that:

| What | Limit |
|---|---|
| One uploaded file | `REGISTRY_MAX_BLOB_BYTES` (`--max-blob-bytes`), in bytes. Unset or `0`: no limit. |
| One file fetched by pull-through | `REGISTRY_PULL_THROUGH_MAX_FILE_BYTES` (`--pull-through-max-file-bytes`). Unset or `0`: no limit. See [pull-through caching](#pull-through-caching). |
| All that pull-through may fill | `REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES` (`--pull-through-max-total-bytes`): no new fetch once every stored file together would pass it. Unset or `0`: no bound. See [pull-through caching](#pull-through-caching). |
| A commit from a Hugging Face client (`hf upload`, `create_commit`) | 4 GiB for the whole request, which carries only the files of 10 MiB or less; larger files travel separately and are not counted. |
| A JSON request to the API | 64 MiB, and the body must arrive within 30 seconds. |
| A web UI form | 64 KiB, and the body must arrive within 30 seconds. |
| Any other request that announces a body (one to a route that reads none, or that is refused, an upload among them) | The server reads at most 256 KiB of it, for at most 30 seconds, then answers and closes the connection. |

`REGISTRY_MAX_BLOB_BYTES` applies to every way of uploading: `modelctl
push`, `PUT /api/v1/blobs`, and both the small-file and large-file paths of
a Hugging Face client. An upload over it is refused with `413` and a
message naming the setting, and nothing of it is kept. It does not apply
to `modelctl mirror`, which stores what the upstream holds.

A token with the write role can still fill the disk with many files under
the limit. Give write tokens to people and jobs you would trust with the
disk.

# Model Delivery Registry

[![Checks](https://github.com/model-delivery/registry/actions/workflows/merge.yaml/badge.svg)](https://github.com/model-delivery/registry/actions/workflows/merge.yaml)
[![Latest release](https://img.shields.io/github/v/release/model-delivery/registry)](https://github.com/model-delivery/registry/releases/latest)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-blue)](LICENSE)

**A self-hosted registry and Hugging Face mirror for AI models and datasets. Existing Hugging Face tools download from it and upload to it.**

Your models. Your infrastructure. Your rules. · [model.delivery](https://model.delivery)

Think of a Docker registry or Artifactory, built for model files. Mirror
repositories from Hugging Face, or push your own, and serve them from a
machine you control. Tools built on `huggingface_hub` (`transformers`,
`diffusers`, the `hf` CLI and others) download from it, and upload to it,
after changing one environment variable:

```bash
export HF_ENDPOINT=http://localhost:8080
```

It is one binary. Out of the box it needs nothing else: metadata in SQLite,
model files on disk. For larger deployments the model files can live in
any S3-compatible bucket instead. It runs the same on a Raspberry Pi, a
homelab box or a server.

Why run your own:

- **It keeps working.** Once a model is mirrored, an outage, a rate limit
  or a removed repository upstream does not stop your builds, training
  jobs or servers.
- **The same bytes every time.** Every file is checked against its SHA-256
  before it is stored, and a revision never changes once recorded.
- **It works offline.** A mirrored model is served with no connection to
  huggingface.co, so the registry also runs on a private or air-gapped
  network.

> **Status: early release.** Downloading, uploading, mirroring, pull-through
> caching, backups, the CLI and the web UI work, for models and for
> datasets. The Hugging Face compatible routes are tested against the real
> `huggingface_hub` and `datasets` libraries.
> Read [what is not supported yet](#what-is-not-supported-yet) and the
> [compatibility table](#hugging-face-compatibility) before relying on it.

**Contents:** [Quick start](#quick-start) ·
[What it does](#what-it-does) ·
[Guides](#guides) ·
[Install](#install) ·
[Command line](#command-line) ·
[Configuration](#configuration) ·
[Hugging Face compatibility](#hugging-face-compatibility) ·
[What is not supported yet](#what-is-not-supported-yet) ·
[How it works](#how-it-works)

## Quick start

Mirror a model, cut the connection to Hugging Face, and download it with a
standard Hugging Face client.

**1. Start the registry.** With Docker:

```bash
docker run -d --name registry -p 8080:8080 -v registry-data:/data ghcr.io/model-delivery/registry
docker logs registry        # the admin token is printed here on first start
```

Or without Docker: download `modelctl` from the
[releases page](https://github.com/model-delivery/registry/releases) and run
`modelctl serve`. It is one file with nothing to install.

Either way, the first start prints an admin token. Copy it:

```bash
export MODELCTL_TOKEN=md_...
```

**2. Mirror a model from Hugging Face.**

```bash
modelctl mirror hf-internal-testing/tiny-random-bert
```

```
Mirroring hf-internal-testing/tiny-random-bert at revision f171d7baecaf...: 10 files, 26.9 MiB
  downloaded    25.4 MiB  tf_model.h5
  ...
Mirrored hf-internal-testing/tiny-random-bert at revision f171d7baecaf37b5da5a3616d8833b9969753535
10 files verified: 26.9 MiB downloaded, 0 B already stored
```

Every file is checked against the digest Hugging Face publishes for it, and
the revision keeps its upstream id.

**3. Disconnect from Hugging Face** (unplug, or block `huggingface.co`).

**4. Download with a standard client**, pointed at your registry:

```bash
export HF_ENDPOINT=http://localhost:8080
python -c "from huggingface_hub import snapshot_download; print(snapshot_download('hf-internal-testing/tiny-random-bert'))"
```

The files arrive from your registry, under the same revision id they had
upstream.

This exact flow runs as an automated test (`task test:e2e:network`).

### With Docker and nothing else

The image contains the same `modelctl`, so step 2 needs no download:

```bash
docker exec -e MODELCTL_TOKEN registry /modelctl mirror hf-internal-testing/tiny-random-bert
```

`docker compose up -d` with the [`compose.yaml`](compose.yaml) in this
repository does the same as the `docker run` line in step 1. That file
publishes the port on `127.0.0.1` only; a comment in it says how to serve
other machines.

### The web UI

Open <http://localhost:8080> to browse what the registry holds:
repositories, revisions, files with their digests, storage use, and whether
a mirror is kept up to date. It is part of the same binary and the same
image, with nothing to enable.

![The web UI's list of repositories, with their source, revisions and size](docs/images/web-ui-repositories.png)

![A repository's page: the command to download it, and its files with sizes and digests](docs/images/web-ui-repository.png)

## What it does

**Get models in**

- **Mirror** a repository from Hugging Face, or any compatible hub, at a
  branch, tag or revision id, or every branch and tag in one command.
  Private and gated repositories work with your Hugging Face token.
- **Cache on demand.** Optionally, the registry fetches what it does not
  have: each file the first time someone downloads it.
- **Keep up to date.** Follow a mirrored repository and the registry
  mirrors what moves upstream, on a schedule or when CI asks. Earlier
  revisions stay, tags never move and nothing is deleted.
- **Several upstreams.** List more than one, in order. When Hugging Face
  is down the registry carries on from the next, which can be another
  Model Delivery registry. A repository it holds keeps taking its
  branches and tags from the upstream it came from, and an upstream can be
  limited to namespaces (`--upstream-scope`), so that a private hub's
  names are never asked of a public one.
- **Push and upload your own**, with `modelctl push` or with Hugging Face
  tools: `hf upload`, `upload_folder`, `create_commit`. See
  [the note on large files](#hugging-face-compatibility).

**Serve them**

- **To existing clients**, through the Hugging Face compatible API,
  including range requests.
- **Models and datasets.** Everything here works for dataset repositories
  too, including `load_dataset`. A model and a dataset of the same name
  are two repositories.
- **Immutable revisions.** Every revision is addressed by id and never
  changes. Branches move, tags never do.
- **Verified content.** Every file is checked against its SHA-256 on the
  way in and stored once, however many revisions share it.
  `modelctl verify` re-checks everything later, to find damage.

**Run it**

- **Storage** on local disk, or in an S3-compatible bucket. Verified
  against Cloudflare R2 and SeaweedFS; AWS S3, Backblaze B2, Ceph and
  MinIO are expected to work but have not been tested. Downloads can be
  redirected to signed bucket URLs.
- **Access control.** Tokens with read, write and admin roles. Downloads
  can be open or require a token.
- **Backups.** The metadata database is snapshotted on a schedule or on
  demand, verified, and stored beside the model files.
- **Monitoring.** `GET /metrics` is a Prometheus endpoint. No metric
  names a repository or a file.
- **Web UI.** Browse repositories, revisions, files and storage use.

## Guides

Each of these walks through one use, with the commands and the limits:

- [Run your own Hugging Face mirror](https://model.delivery/hugging-face-mirror/):
  copy models and datasets once and serve them to existing clients with
  `HF_ENDPOINT`.
- [Keep a mirror up to date](https://model.delivery/keep-mirrors-in-sync/):
  follow a repository so the registry mirrors what moves upstream, on a
  schedule or from CI.
- [Pull-through cache](https://model.delivery/pull-through-cache/): a
  caching proxy in front of Hugging Face for CI and clusters, and how to
  limit it.
- [Offline and air-gapped networks](https://model.delivery/offline-models/):
  serve models where there is no route to huggingface.co.
- [S3 and Cloudflare R2 storage](https://model.delivery/s3-storage/): keep
  model files in a bucket, with redirected downloads and metadata backups.

## Install

The server and the command line are the same program, `modelctl`.

| | |
|---|---|
| **Container image** | `ghcr.io/model-delivery/registry`, for `linux/amd64`, `linux/arm64` and `linux/arm/v7`. Tags: `latest`, and each version such as `0.6.0`. |
| **Binary** | Archives for Linux, macOS and Windows on the [releases page](https://github.com/model-delivery/registry/releases), with a `checksums.txt` and a signed statement of where they were built ([verifying a release](SECURITY.md#verifying-a-release)). Unpack and run; there is nothing else to install. |
| **Homebrew** (macOS, Linux) | `brew install model-delivery/tap/modelctl` |
| **Scoop** (Windows) | `scoop bucket add model-delivery https://github.com/model-delivery/scoop-bucket`, then `scoop install modelctl` |
| **Unraid** | A template for the container, in [model-delivery/unraid-templates](https://github.com/model-delivery/unraid-templates#install). It is not in Community Applications yet, so it is added by hand. |
| **Kubernetes** | `helm install registry oci://ghcr.io/model-delivery/charts/registry`; the values are in [model-delivery/helm-charts](https://github.com/model-delivery/helm-charts). |
| **With Go** | `go install github.com/model-delivery/registry/cmd/modelctl@latest` |
| **From source** | `task build`; see [building from source](#building-from-source). |

The Homebrew and Scoop packages install the same release binaries. They
and the Helm chart are updated on a schedule, so they can take up to about
a day to follow a release.
The Unraid template runs the `latest` image. More package managers and NAS app catalogues are
[on the roadmap](docs/roadmap.md#packaging).

## Command line

```
modelctl serve                      run the registry
modelctl mirror <repo>              copy a repository from the upstream hub
modelctl follow list|stop           show or stop what the registry keeps up to date
modelctl sync <repo>|--all          check followed repositories against the upstream now
modelctl upstreams                  show the upstreams, in the order they are tried, and how each is doing
modelctl push <dir> <repo>          upload a directory as a new revision
modelctl pull <repo>                download a revision and verify it
modelctl list                       list repositories
modelctl inspect <repo>             show revisions, refs and files
modelctl delete <repo> --yes        delete a repository and free its storage
modelctl token create|list|revoke   manage access tokens
modelctl gc                         remove stored files nothing references
modelctl verify                     re-read every stored file and check it against its digest
modelctl backup now|list|download   back up the registry's metadata
modelctl restore <file>|--latest    put a backup back (registry stopped)
modelctl login <address>            save a registry and your access token for it
modelctl status                     show the registries you are signed in to, and the one in use
modelctl switch <address>           use another of them
modelctl logout [address]           forget one
modelctl env                        print what points the hf tools at the registry in use
```

To use a registry on another machine, sign in to it once. `modelctl env`
then points the Hugging Face tools at it too:

```bash
modelctl login https://models.example.com   # asks for a token, checks it, saves it
modelctl list
eval "$(modelctl env)"                      # HF_ENDPOINT and HF_TOKEN, for this shell
hf download my-team/my-model
```

In scripts and CI, set `MODELCTL_ENDPOINT` (default `http://localhost:8080`)
and `MODELCTL_TOKEN` instead; they come before a saved sign-in. See
[using a registry from another machine](docs/operations.md#using-a-registry-from-another-machine).

Every client command but `login`,
`switch` and `logout` accepts `--json` for scripts, and then
prints the registry's answer as it was sent (see [docs/api.md](docs/api.md);
for `mirror`, the stream's last line; for `inspect --revision`, both answers, as
`repository` and `revision`). Up to v0.6.1, `mirror --json` also printed
keys that are always empty on its last line (`path`, `status`, `size`,
`error`, `kind`, `outcome`, `previous`, `detail`, and `refs` as `null`;
with `--all-refs`, also `sha`, `ref`, a `files` of `0`, and a ref's empty
`sha`, `previous` or `detail`); they are no longer printed, and every
other key still is. `pull`, `token revoke`, `follow stop`,
`backup download` and `verify` print a document of their own. The
registry sends a listing of more than 1,000 repositories in pages; `list
--json` then prints them as one document of the same shape, every
repository as it was sent (an older `modelctl list` shows only the first
page). `mirror`,
`push`, `pull`, `list`, `inspect`, `delete`, `follow stop` and `sync` work
on models unless given `--repo-type dataset`, the same flag `hf download`
and `hf upload` take.

```bash
modelctl mirror meta-llama/Llama-3.2-1B --upstream-token "$HF_TOKEN"   # gated repository
modelctl mirror openai-community/gpt2 --revision <branch, tag or 40-character revision id>
modelctl mirror --repo-type dataset stanfordnlp/imdb                    # a dataset
modelctl mirror openai-community/gpt2 --all-refs --follow               # every branch and tag, kept up to date
modelctl sync openai-community/gpt2                                     # check it now, from CI
modelctl push ./my-model my-team/my-model --tag v1.0 --message "first release"
modelctl push ./my-data my-team/my-data --repo-type dataset
modelctl pull my-team/my-model --revision v1.0 --dir ./out
modelctl inspect my-team/my-model --revision main
modelctl list --repo-type dataset
modelctl token create ci --role write
```

The REST API behind these commands is described in [docs/api.md](docs/api.md).

## Configuration

`modelctl serve` is configured by flags or environment variables; a flag
wins over its variable. These are the settings most people change.
[docs/configuration.md](docs/configuration.md) has every setting, and
`modelctl serve --help` prints them.

| Flag | Environment | Default | |
|---|---|---|---|
| `--addr` | `REGISTRY_ADDR` | `:8080` | Listen address |
| `--data` | `REGISTRY_DATA` | `./data` | Database and stored files |
| `--require-auth` | `REGISTRY_REQUIRE_AUTH` | `false` | Require a token for downloads and browsing too |
| `--pull-through` | `REGISTRY_PULL_THROUGH` | `false` | Fetch from upstream what a client asks for and the registry does not hold |
| `--upstream` | `REGISTRY_UPSTREAM` | `https://huggingface.co` | Hub to mirror from; several, separated by commas, are tried in order |
| `--storage` | `REGISTRY_STORAGE` | `filesystem` | Where model files are kept: `filesystem` or `s3` |
| `--sync-interval` | `REGISTRY_SYNC_INTERVAL` | `0` (off) | How often to check followed repositories against the upstream |
| `--backup-interval` | `REGISTRY_BACKUP_INTERVAL` | `0` (off) | How often to store a metadata backup |

Secrets (the admin token, the upstream tokens, the S3 keys) are read from
the environment only and have no flag. They are listed under
[secrets](docs/configuration.md#secrets).

Two defaults to know before other people can reach the registry:

- **Downloads are open.** Writing always needs a token, but anyone who can
  reach the registry can download until you set `--require-auth`.
- **It speaks plain HTTP.** Put it behind a reverse proxy (Caddy, nginx,
  Traefik) for HTTPS before exposing it beyond a network you trust.
- **Logs and metrics for the tools you have.** Text or JSON logs
  (`--log-format json`), with a request id on every line of a request and
  in the `X-Request-Id` response header, and the trace id of a caller that
  sends W3C `traceparent`. Prometheus metrics on `/metrics`.
- **Bounds on what one client can use.** Requests without a token cannot
  take every fetch slot, a stalled fetch is stopped, and
  `--pull-through-max-total-bytes` bounds what pull-through may store.
  There is no rate limiting: see
  [limiting pull-through](docs/operations.md#pull-through-caching).

The rest, by topic:

| | |
|---|---|
| Tokens and private registries | [The first admin token](docs/operations.md#the-first-admin-token), [open or private](docs/operations.md#open-or-private) |
| HTTPS | [Behind a reverse proxy](docs/operations.md#https) |
| S3 and Cloudflare R2 | [The settings](docs/configuration.md#s3-storage), [running on a bucket](docs/operations.md#s3-storage) |
| Pull-through caching | [What it does](docs/configuration.md#pull-through-caching), [limiting it](docs/operations.md#pull-through-caching) |
| Keeping mirrors up to date | [Following and syncing](docs/operations.md#keeping-mirrors-up-to-date) |
| Several upstreams | [Order, tokens and fallback](docs/operations.md#several-upstreams), [scopes](docs/operations.md#scopes) |
| Offline and air-gapped networks | [What the server connects to](docs/configuration.md#offline-and-air-gapped-networks) |
| Backups | [Backup and restore](docs/operations.md#backup-and-restore) |
| Monitoring | [Metrics, scraping and alerts](docs/operations.md#monitoring) |
| Logs | [Formats, request ids and the access log](docs/operations.md#logs) |
| Upgrading | [Upgrading](docs/operations.md#upgrading) |

## Hugging Face compatibility

The rows marked "Supported" are run against the real `huggingface_hub`
and `datasets` Python libraries in CI (`test/e2e`).
[docs/compatibility.md](docs/compatibility.md) has the detail behind each
row, and the exact routes.

| Capability | Status |
|---|---|
| Downloads: `snapshot_download`, `hf_hub_download`, `hf download` | Supported |
| Repository information: `model_info`, `list_repo_tree`, `list_repo_files`, `list_repo_refs`, `get_paths_info` | Supported |
| Branches, tags and pinned revision ids | Supported |
| Private access with `HF_TOKEN` | Supported |
| Datasets: the calls above with `repo_type="dataset"`, `dataset_info`, uploads, mirroring and pull-through | Supported |
| `load_dataset("org/name")` | Supported for repositories of csv, jsonl or parquet files. Other layouts are expected to work but are not tested. See [datasets](docs/compatibility.md#datasets) |
| Uploads: `hf upload`, `create_repo`, `upload_file`, `upload_folder`, `create_commit` | Supported. Files over 10 MiB need `HF_HUB_DISABLE_XET=1`; see [uploading](docs/compatibility.md#uploading) |
| Range requests, which clients use to resume a download | Served and tested at the HTTP level; a resumed `huggingface_hub` download is not part of the client tests |
| Libraries that download through `huggingface_hub` (`transformers`, `diffusers`, ...) | Expected to work; not individually tested yet |
| Xet transfer | Not implemented. Downloads need nothing; large uploads need the setting above |
| Spaces | Not supported |
| The dataset viewer (parquet conversion, row previews, croissant) | Not implemented, and `load_dataset` does not need it |
| Search and listing (`list_models`, `list_datasets`) | Not supported |
| `git clone` and git-lfs access | Not supported |
| Hub-only features (discussions, likes, inference, gating workflows) | Out of scope |

## What is not supported yet

**Missing today**

- **High availability.** Metadata is a SQLite file on the server's disk,
  so you run one instance, even with the model files in S3. There is no
  replication.
- **Per-repository permissions.** A token's role applies to the whole
  registry.
- **Resumable uploads.** An interrupted `modelctl push` re-sends the file
  it was in the middle of; files that finished are skipped.
- **Xet.** Downloads are not affected. Uploading files over 10 MiB from
  Hugging Face tools needs `HF_HUB_DISABLE_XET=1`.
- **Spaces, search, the dataset viewer and `git clone`.** See the
  [compatibility table](#hugging-face-compatibility).

**Behaviour that may surprise you**

- **A mirror does not update itself.** It is a copy of what it fetched
  until you follow it (`modelctl mirror --follow`) and set
  `REGISTRY_SYNC_INTERVAL`, or ask for a sync. See
  [keeping mirrors up to date](docs/operations.md#keeping-mirrors-up-to-date).
- **A sync only adds.** A branch or tag deleted upstream stays in the
  registry, and a tag moved upstream is reported, not moved.
- **Pull-through caching never refreshes a branch it already holds.** It
  fetches what the registry lacks, under whatever name it is asked for;
  following is what keeps a branch current.
- **`modelctl mirror` copies whole revisions.** To fetch only some files
  of a repository, use pull-through caching.
- **Several upstreams are tried in order, not combined.** A revision's
  listing comes whole from one upstream. A repository's branches and tags
  come from the upstream it was first recorded from, and for one not held
  yet from the first upstream that has it, among those whose scope covers
  it. See
  [several upstreams](docs/operations.md#several-upstreams).
- **Repository ids are `namespace/name`**, and are case-sensitive.

The [roadmap](docs/roadmap.md) says what is planned and in what order.
[Alternatives](docs/alternatives.md) describes other open-source projects
in this space and when one of them is the better choice.

## How it works

One process serves three things: the Hugging Face compatible routes, its
own REST API, and the web UI. Metadata is a SQLite database; file content
is stored once per unique SHA-256, on disk or in a bucket. A revision is a list of
`path -> digest` entries, so revisions that share files share storage. See
[docs/architecture.md](docs/architecture.md).

## Building from source

Needs Go 1.27 or newer. [Task](https://taskfile.dev) runs the common
commands:

```bash
task build        # bin/modelctl
task check        # format, vet, lint, unit tests
task test:e2e     # the huggingface_hub compatibility tests (needs Python)
task test:s3      # storage and compatibility tests against a real S3 server (needs Docker)
task docker       # container image
```

## Contributing

Bug reports and pull requests are welcome. See
[CONTRIBUTING.md](CONTRIBUTING.md). To report a security problem, see
[SECURITY.md](SECURITY.md).

## Open models

This project depends on people being free to publish, download and keep open
model weights. We support protecting that freedom in law.
[Models Are Speech](https://modelsarespeech.ai/) makes the case and explains
how to contact your representatives.

## License

Copyright 2026 [Spectrum Labs LLC](https://spectrumlabs.tech). Licensed under the
[Apache License 2.0](LICENSE); see [NOTICE](NOTICE).

Model Delivery is a Spectrum Labs project. It is not affiliated with or
endorsed by Hugging Face. "Hugging Face" is a trademark of Hugging Face, Inc.

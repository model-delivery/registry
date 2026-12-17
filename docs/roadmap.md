# Roadmap

What exists today is listed in the [README](../README.md). This is what
comes next, roughly in order. It is a statement of intent, not a promise
of dates. The order follows what people ask for: if an item matters to
you, an issue saying how you would use it moves it up. Pull requests that
move an item forward are welcome.

## Next

Keeping independent copies of models, and the data they were trained
on, that do not depend on one host was the theme of the items that used
to head this list: dataset repositories, keeping mirrors up to date, and
several upstreams tried in order. They are in the registry now: see the
[README](../README.md#what-it-does),
[keeping mirrors up to date](operations.md#keeping-mirrors-up-to-date) and
[several upstreams](operations.md#several-upstreams).

- **Traces, exported over OTLP.** The registry already writes the ids
  OpenTelemetry expects on its log lines and reads W3C `traceparent` (see
  [logs](operations.md#logs)). Next is a span for each request and for
  each upstream fetch, sent to a Collector over OTLP, and `traceparent`
  sent on to the upstream. It will be off unless
  `OTEL_EXPORTER_OTLP_ENDPOINT` is set. The open question is how: the
  OpenTelemetry Go SDK, which is several new dependencies, or a small
  exporter of OTLP over HTTP written here, in keeping with the standard
  library first.
- **Mirror selected files.** `modelctl mirror --include "*.gguf"` to fetch
  chosen files of a large repository ahead of time. Pull-through caching
  already fetches only the files that are downloaded; this is the same for
  the explicit command.

## After that

- **Xet uploads.** Uploads from Hugging Face clients work today, but a
  stock client needs `HF_HUB_DISABLE_XET=1` for large files. Speaking the
  Xet protocol would remove that step.
- **Send a repository to another registry.** Mirroring pulls. The other
  direction, copying a repository with its revision ids intact from one
  registry to another you can write to, needs `modelctl pull` and
  `modelctl push` today and gives the copy new revision ids.
- **Resumable uploads** for `modelctl push`.
- **A migration command** to move stored files between local disk and S3.
- **A second metadata backend (PostgreSQL)**, so several registry instances
  can share one database. SQLite is enough for a single node; this is what
  running more than one needs.
- **OIDC sign-in** for the web UI.
- **Per-repository permissions.**
- **More in the web UI:** rendered model cards, mirror from the browser,
  token management.

## Packaging

Today the registry is installed from the container image, a release
archive, Homebrew, Scoop, `go install`, the Helm chart or the Unraid
template ([README](../README.md#install)).
These are the other places people have asked for it or are likely to
look, in the order they are being worked on, which is roughly least work
first. Each one has to be kept at the current version automatically, not
by hand, or it is not added: a stale package is worse than none.

- **Unraid Community Applications**: the template exists and is added by
  hand today; listing it in the store is next.
- **Docker Hub**: the same image as on `ghcr.io`, for people who search
  there.
- **TrueNAS**: an entry in the community apps catalogue.
- **winget** (Windows).

Distributions' own repositories (Debian, Fedora, nixpkgs, the AUR,
homebrew-core) are better maintained by someone who uses that
distribution. If that is you, open an issue: the release archives, the
checksums and the build statement are there to make it easy.

## Not planned

Model Delivery is a registry: it stores, versions and distributes model
files. It is not trying to be a community hub. These are out of scope:

- Discussions, likes, profiles and other social features.
- Hosted inference or model serving.
- Training, evaluation or experiment tracking.

## Open source and commercial

The registry in this repository is licensed under Apache 2.0 and is meant
to be complete and production-capable by itself: storage, the Hugging Face
compatible API, mirroring, the CLI, the REST API, the web UI, and token
authentication. It has no limits on models, storage or use, and none will
be added.

A separate commercial edition is planned for needs that come with large
organisations, such as SAML single sign-on, SCIM provisioning, fine-grained
roles, audit reporting, policy enforcement, quotas and replication. It
will build on this registry rather than replace it.

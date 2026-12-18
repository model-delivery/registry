# Configuration

Every setting of `modelctl serve`. Each one that is not a secret is a flag
and an environment variable; a flag wins over its variable.
`modelctl serve --help` prints the same list. How to run the registry with
these settings is in [operations.md](operations.md).

- [Settings](#settings)
- [Secrets](#secrets)
- [S3 storage](#s3-storage)
- [Pull-through caching](#pull-through-caching)
- [Access](#access)
- [HTTPS](#https)
- [Offline and air-gapped networks](#offline-and-air-gapped-networks)
- [Backups](#backups)
- [Monitoring](#monitoring)

## Settings

| Flag | Environment | Default | |
|---|---|---|---|
| `--addr` | `REGISTRY_ADDR` | `:8080` | Listen address |
| `--data` | `REGISTRY_DATA` | `./data` | Database and stored files |
| `--upstream` | `REGISTRY_UPSTREAM` | `https://huggingface.co` | Hub to mirror from. Several, separated by commas, are tried in that order, for example `https://huggingface.co,https://models.example.com`; one address means exactly what it always has. See [several upstreams](operations.md#several-upstreams) |
| `--upstream-scope` | `REGISTRY_UPSTREAM_SCOPE`, `REGISTRY_UPSTREAM_SCOPE_2`, ... | none | The repositories an upstream is asked about, in the patterns of `--pull-through-allow`. The flag is `N=patterns`, with N the upstream's place in the list, for example `--upstream-scope 2=acme/*,datasets/acme/*`, once per upstream; any flag replaces every variable. `REGISTRY_UPSTREAM_SCOPE` is the first upstream's and `REGISTRY_UPSTREAM_SCOPE_2` the second's. A scope for a place the list does not have, `REGISTRY_UPSTREAM_SCOPE_1`, and a pattern that cannot match a repository stop the server at start. See [scopes](operations.md#scopes) |
| `--require-auth` | `REGISTRY_REQUIRE_AUTH` | `false` | Require a token for downloads and browsing too |
| `--require-admin-token` | `REGISTRY_REQUIRE_ADMIN_TOKEN` | `false` | Refuse to start without a supplied admin token instead of generating one and printing it. Use on Kubernetes and anywhere logs are collected |
| `--pull-through` | `REGISTRY_PULL_THROUGH` | `false` | Fetch a model from the upstream hub the first time a client asks for one the registry does not hold |
| `--pull-through-allow` | `REGISTRY_PULL_THROUGH_ALLOW` | all | Comma-separated patterns limiting which repositories pull-through may fetch, for example `meta-llama/*,google/*`. A dataset is matched as `datasets/namespace/name`, so `datasets/acme/*` names datasets and `acme/*` models only |
| `--pull-through-max-file-bytes` | `REGISTRY_PULL_THROUGH_MAX_FILE_BYTES` | `0` (no limit) | Largest file, in bytes, that pull-through fetches on demand. Larger files are refused with an error naming `modelctl mirror` |
| `--pull-through-concurrency` | `REGISTRY_PULL_THROUGH_CONCURRENCY` | `4` | How many files pull-through and syncs together fetch from the upstream at once. Requests without a token may start fetches in all but one; the last is kept for syncs and requests with a token. See [operations](operations.md#pull-through-caching) |
| `--pull-through-timeout` | `REGISTRY_PULL_THROUGH_TIMEOUT` | `12h` | The most time one pull-through fetch may take once it has a slot. At least a minute |
| `--pull-through-max-total-bytes` | `REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES` | `0` (no bound) | Bound, in bytes, on every stored file together, as far as pull-through goes: a fetch that would pass it is refused with `507` "registry full". Stored files are still served; uploads and mirrors are not refused. See [operations](operations.md#pull-through-caching) |
| `--pull-through-stream` | `REGISTRY_PULL_THROUGH_STREAM` | `true` | Send a file to the clients waiting for it while pull-through is still fetching it, holding back its end until it is verified. `false` sends nothing until the file is stored. See [the first download](operations.md#the-first-download-of-a-file) |
| `--max-blob-bytes` | `REGISTRY_MAX_BLOB_BYTES` | `0` (no limit) | Largest single file, in bytes, that an upload may store. Larger uploads are refused with `413` |
| `--storage` | `REGISTRY_STORAGE` | `filesystem` | Where model files are kept: `filesystem` or `s3` |
| `--backup-interval` | `REGISTRY_BACKUP_INTERVAL` | `0` (off) | Store a metadata backup this often, for example `1h`; at least a minute |
| `--backup-keep` | `REGISTRY_BACKUP_KEEP` | `48` | How many stored backups to keep; `0` keeps all |
| `--sync-interval` | `REGISTRY_SYNC_INTERVAL` | `0` (off) | Check each followed repository against the upstream this often and mirror what has moved, for example `1h`; at least five minutes. See [keeping mirrors up to date](operations.md#keeping-mirrors-up-to-date) |
| `--restore-if-empty` | `REGISTRY_RESTORE_IF_EMPTY` | `false` | At start, if there is no database, restore the newest stored backup |
| `--log-format` | `REGISTRY_LOG_FORMAT` | `text` | How log lines are written: `text` (`key=value`) or `json` (one object per line). See [logs](operations.md#logs) |
| `--log-level` | `REGISTRY_LOG_LEVEL` | `info` | The least severe log lines written: `debug`, `info`, `warn` or `error` |
| `--access-log` | `REGISTRY_ACCESS_LOG` | `false` | Log one line for each request once it has been answered. See [the access log](operations.md#the-access-log) |

An on/off variable accepts `true` and `false`, and also `1`, `0`, `yes`,
`no`, `on` and `off`. Any other value stops the server at start with an
error naming the variable; before v0.3.1 it was read as off.

## Secrets

Secrets are read from the environment only. They have no flag, because a
command line shows in the process list and in shell history.

| Environment | |
|---|---|
| `REGISTRY_ADMIN_TOKEN` | Use this admin token instead of generating one |
| `REGISTRY_ADMIN_TOKEN_FILE` | Read the admin token from this file (a mounted secret) |
| `REGISTRY_UPSTREAM_TOKEN` | Default token for the upstream hub; with several upstreams, the first one's |
| `REGISTRY_UPSTREAM_TOKEN_2`, `REGISTRY_UPSTREAM_TOKEN_3`, ... | With several upstreams, the token of the second, third, ... in the list. Each token is sent to its own upstream and nowhere else, and one numbered for a place the list does not have stops the server at start |
| `REGISTRY_S3_ACCESS_KEY`, `REGISTRY_S3_SECRET_KEY` | Credentials for S3 storage. `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` (with `AWS_SESSION_TOKEN`) are used if these are unset; with neither, the instance or pod role is used. |

## S3 storage

Set `--storage s3` (or `REGISTRY_STORAGE=s3`), the credentials above, and:

| Flag | Environment | |
|---|---|---|
| `--s3-bucket` | `REGISTRY_S3_BUCKET` | Required. The bucket must already exist. |
| `--s3-endpoint` | `REGISTRY_S3_ENDPOINT` | Service URL. Default `https://s3.amazonaws.com`. For other services, for example `https://<account>.r2.cloudflarestorage.com` or `http://seaweedfs:8333`. |
| `--s3-region` | `REGISTRY_S3_REGION` | Region, when the service needs one. `AWS_REGION` is used if this is unset. |
| `--s3-prefix` | `REGISTRY_S3_PREFIX` | Key prefix, to share a bucket. |
| `--s3-redirect` | `REGISTRY_S3_REDIRECT` | Send downloads to signed bucket URLs instead of streaming them through the registry. Clients must be able to reach the bucket. |

Metadata stays in SQLite in the data directory, so keep that directory on a
persistent disk and back it up. See
[S3 storage](operations.md#s3-storage) in the operations guide.

## Pull-through caching

With `--pull-through`, the registry fetches what it is asked for and does
not have.

- **The first request for a model** records its file listing from the
  upstream hub, which takes a moment.
- **Each file is fetched the first time someone downloads it**, checked
  against its digest, and stored. Asking for one file of a large
  repository fetches one file.
- **That first download is sent while the file is still arriving**, so it
  starts at once and takes about as long as the fetch. The end of the
  file is held back until the whole of it has matched its digest, and a
  mismatch cuts the download short.
- **`--pull-through-stream=false`** sends nothing before the file is
  verified and stored, at the price of the first download of a large file
  timing out.
- **Anyone allowed to download can trigger a fetch.** On a registry others
  can reach, combine pull-through with `--require-auth` or an allow list.
- **A repository you pushed is never added to from upstream.** If you push
  your own models as well, use an allow list that leaves your own
  namespaces out.

To have a whole model available offline, run `modelctl mirror`. See
[pull-through caching](operations.md#pull-through-caching).

## Access

Writing (push, mirror) always needs a token with the `write` role;
deleting and managing tokens needs `admin`. By default anyone who can
reach the registry can download, which suits a home network. Set
`--require-auth` to require a `read` token for downloads too; clients then
send it the usual way:

```bash
export HF_ENDPOINT=https://models.example.com
export HF_TOKEN=md_...
```

See [the first admin token](operations.md#the-first-admin-token) and
[open or private](operations.md#open-or-private).

## HTTPS

The registry speaks plain HTTP. Put it behind a reverse proxy (Caddy,
nginx, Traefik) for HTTPS, and do that before exposing it beyond a network
you trust. See [HTTPS](operations.md#https).

## Offline and air-gapped networks

The server contacts the upstream hubs only when you run `modelctl mirror`,
follow a repository or turn on pull-through, and its storage bucket if you
configured one. It makes no other outbound connection: no telemetry and no
update check, and the web interface loads nothing from elsewhere.

To serve models where there is no route to Hugging Face, mirror them on a
connected machine and carry the data directory across, or `modelctl pull`
there and `modelctl push` inside.

### Outbound proxy

The registry reaches its upstreams through the proxy named by the standard
`HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` variables, when they are set.
With a proxy, the registry cannot check where a redirect's host name
leads, since the proxy resolves it: it still refuses a redirect to a local
or reserved IP address written as such, and to a host name that is not
plain ASCII, but a name that resolves to an internal address is fetched.
Make the proxy refuse internal destinations, or allow only your upstreams
and their download hosts. See
[mirroring from somewhere other than Hugging Face](operations.md#mirroring-from-somewhere-other-than-hugging-face).

## Backups

Set `--backup-interval 1h` and the registry stores a verified snapshot of
its metadata next to the model files on that schedule; `modelctl backup`
takes one on demand and `modelctl restore` puts one back. See
[backup and restore](operations.md#backup-and-restore).

## Monitoring

`GET /metrics` is a Prometheus endpoint; nothing has to be turned on. It
follows read access: open when downloads are open, and with
`--require-auth` it needs a token with the `read` role, which Prometheus
sends as a bearer token. The metrics, a scrape configuration and alerts
for a backup that is too old, a failing upstream and a full fetch queue
are in [monitoring](operations.md#monitoring).

The server writes its log to standard error, as text unless
`--log-format json` is set. What a line carries, and how to collect the
lines, is in [logs](operations.md#logs).

Namespaces called `metrics` and `datasets` cannot be used for
repositories, like `api`, `ui`, `static` and `healthz`.

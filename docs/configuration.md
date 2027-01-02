# Configuration

The proxy can be configured via command line flags, environment variables, or a configuration file. Command line flags take precedence over environment variables, which take precedence over the configuration file.

Boolean environment variables accept `true`, `t`, `1`, `yes` or `on`, and `false`, `f`, `0`, `no` or `off`, in any case. Any other value, such as a typo, is ignored: the setting keeps its value from the configuration file or default, and the proxy logs a warning at startup.

In sizes such as `10GB`, `KB`, `MB`, `GB` and `TB` are powers of 1024, so `10GB` is 10 x 1024^3 bytes. `KiB`, `MiB`, `GiB` and `TiB` mean the same and are the units the UI, `proxy stats` and `GET /stats` display.

## Configuration File

Create a YAML or JSON file and pass it with `-config`:

```bash
proxy serve -config config.yaml
```

Try the commands below with `config.example.yaml` in the repository root.
Both accept the same configuration flags as `serve` and apply the same environment overrides.

```bash
proxy config test -c config.example.yaml
proxy config dump -c config.example.yaml --listen :9000
```

`proxy config test` (also `proxy config validate` or `proxy -t`) runs startup validation
and rejects unknown keys. For example, `cooldwon` produces a suggestion to use
`cooldown`. Use `-q` to print only errors in CI. A failed check exits with a nonzero
status. The check runs offline without opening the database or creating cache files.

`proxy config dump` (or `proxy -T`) runs the same checks and writes the resulting
settings as JSON to stdout. Warnings go to stderr. The output masks credentials,
scanner headers and the database connection string, and strips URL user information,
queries and fragments. Check paths and internal hostnames before sharing a dump.
Without `-c` or `--config`, both commands use defaults plus environment variables and flags.

## Comparing and reloading configuration

On Unix, start the proxy with a control socket in a private directory owned by
the account running the proxy. The socket is disabled by default. Anyone who
can connect to it can reload the configuration or shut down the server.

```bash
mkdir -m 700 "$HOME/.proxy-run"
proxy serve -c config.yaml --control-socket "$HOME/.proxy-run/control.sock"
```

After editing `config.yaml`, run these commands in another terminal under the
same account. You can also pass `--control-socket` to each command.

```bash
export PROXY_CONTROL_SOCKET="$HOME/.proxy-run/control.sock"
proxy status
proxy config diff
proxy reload
```

`proxy config diff` compares the file on disk with the running settings without
applying changes. The server reads its own file with its original environment
and flags. Both commands reject unknown keys.

`proxy reload` applies the denylist, cooldown rules and changes to
[upstream credentials](#authentication). You can change durations and package
overrides in the default policy and in existing profiles. Adding or removing
a profile requires a restart. Until then, a profile removed from the file
keeps its previous rules. If the server rejects the configuration, the current
settings stay in effect and the command exits with a nonzero status.

`proxy status` reports the running process ID, listen address, uptime and
entry counts for the denylist and cooldown exemptions. It works even if
the file on disk contains errors.

After rotating the JSONL access log, run `proxy reopen` to write to the
original path again. If opening the new file fails, the proxy continues
writing to the old file. To stop accepting requests and let active downloads
finish before shutdown, run `proxy quit`.

## Server Settings

| Config | Environment | Flag | Default | Description |
|--------|-------------|------|---------|-------------|
| `listen` | `PROXY_LISTEN` | `-listen` | `:8080` | Address to listen on, or `unix:/path/to/proxy.sock` for a [Unix socket](#unix-socket) |
| `listen_mode` | `PROXY_LISTEN_MODE` | - | `0660` | Octal permissions of the Unix socket named by `listen` |
| `base_url` | `PROXY_BASE_URL` | `-base-url` | `http://localhost:8080` | Public URL package managers use to reach this proxy |
| `ui_base_url` | `PROXY_UI_URL` | - | (defaults to `base_url`) | Public URL where the web UI is reached. Set separately when the UI lives behind a different hostname than package endpoints (e.g. public domain vs Docker network alias). Used for canonical/og:url tags and the install guide banner. The proxy still serves package endpoints on the same listener, so any reverse proxy fronting the UI publicly should restrict the public route to `PathPrefix(/ui)` to avoid exposing package endpoints. |
| `trust_forwarded_for` | `PROXY_TRUST_FORWARDED_FOR` | - | `false` | Attribute requests to the leftmost `X-Forwarded-For` entry instead of the TCP peer address, in the structured log, the access log and the request-source table on `/ui/analytics`. |
| `ui_request_sources` | `PROXY_UI_REQUEST_SOURCES` | - | `false` | Show the request-source table on `/ui/analytics`, which reports caller addresses, the tool each ran and how much each pulled. |
| `ui_failure_details` | `PROXY_UI_FAILURE_DETAILS` | - | `false` | List the latest failures behind each failure count on `/ui/analytics`: the package, its upstream URL or storage path, and the error. URLs are shown without credentials or query strings. |
| `http_timeout` | `PROXY_HTTP_TIMEOUT` | - | `30s` | Timeout for upstream metadata and pass-through requests. |
| `write_timeout` | `PROXY_WRITE_TIMEOUT` | - | `5m` | Response write deadline, including download and scanning time before the response starts. |
| `artifact_timeout` | `PROXY_ARTIFACT_TIMEOUT` | - | `5m` | Timeout for each upstream artifact download while serving requests; excludes subsequent scanning. Does not limit `proxy mirror`. |

These timeouts accept Go durations such as `30s`, `5m`, or `1h`. An omitted value uses the default; `"0"` disables that timeout. Invalid or negative values are rejected at startup. Environment variables override file values.

For long scans, increase `write_timeout` to cover the download, scan, and response transfer. `scanning.timeout` controls the scan separately; changing it alone does not extend the response deadline. `artifact_timeout` is independent of both. For example:

```yaml
write_timeout: "18m"
artifact_timeout: "10m"
scanning:
  timeout: "16m"
```

These are independent limits, not reserved time slices: a download approaching 10 minutes followed by a 16-minute scan would still exceed an 18-minute response deadline. Any reverse proxy in front of the server also needs sufficient timeout allowance. The upstream transport's existing response-header timeout remains unchanged.

### Unix socket

When the proxy runs behind nginx, Caddy or another reverse proxy on the same host, it can listen on a Unix socket instead of a TCP port:

```yaml
listen: "unix:/run/proxy/proxy.sock"
listen_mode: "0660"
base_url: "https://proxy.example.com"
```

The proxy creates the socket at startup and removes it on shutdown. A socket file left behind by a proxy that has exited is replaced; if another proxy is still serving on the path, startup fails. The directory must exist and be writable by the proxy's user.

`listen_mode` sets the socket's permissions and defaults to `0660`, which admits the proxy's user and group. When the reverse proxy runs as another user, put it in the proxy's group, or set `listen_mode: "0666"` when the directory already limits who can reach the socket. Quote the value in YAML.

`base_url` must be set: its default, `http://localhost:8080`, does not reach a proxy that listens on a socket alone. Set it to the URL the reverse proxy serves. Requests over the socket have no client address, so set `trust_forwarded_for: true` to attribute them by the reverse proxy's `X-Forwarded-For` header. Unix sockets are not supported on Windows.

nginx:

```nginx
upstream proxy {
    server unix:/run/proxy/proxy.sock;
}
```

Caddy:

```
proxy.example.com {
    reverse_proxy unix//run/proxy/proxy.sock
}
```

`proxy status` and the startup log show the socket path as the listen address.

### Memory limit

On Linux, when the process runs under a cgroup memory limit, such as a container's `--memory` or a Kubernetes memory limit, `proxy serve` sets Go's soft memory limit to 80% of it and log the value at startup (`set Go memory limit from cgroup`). The garbage collector then runs more often as memory use approaches the limit, rather than letting the heap grow until the container is killed. The remaining 20% is left for memory Go doesn't manage, such as `git` processes the proxy runs. Set the `GOMEMLIMIT` environment variable to choose the value yourself, or `GOMEMLIMIT=off` to disable it.

## Storage

The proxy stores cached artifacts using gocloud.dev/blob, supporting local filesystem and S3-compatible storage.

### Local Filesystem

```yaml
storage:
  url: "file:///var/cache/proxy"
```

Or using the legacy path option:

```yaml
storage:
  path: "./cache/artifacts"
```

| Config | Environment | Flag | Description |
|--------|-------------|------|-------------|
| `storage.url` | `PROXY_STORAGE_URL` | `-storage-url` | Storage URL (file:// or s3://) |
| `storage.path` | `PROXY_STORAGE_PATH` | `-storage-path` | Local path (deprecated, use url) |
| `storage.max_size` | `PROXY_STORAGE_MAX_SIZE` | - | Max cache size (e.g., "10GB"). Negative or out-of-range sizes are rejected at startup |
| `storage.cache_artifacts` | `PROXY_STORAGE_CACHE_ARTIFACTS` | - | Store fetched artifacts (default: true); `false` streams them from upstream |
| `storage.retention.default` | `PROXY_STORAGE_RETENTION_DEFAULT` | - | Evict artifacts not served for this long (e.g. "30d"); see [Retention](#retention) |
| `storage.retention.sweep_interval` | `PROXY_STORAGE_RETENTION_SWEEP_INTERVAL` | - | How often expired artifacts are looked for (default: "10m", at least "1m") |
| `storage.retention.keep_latest` | - | - | Keep this many of the newest cached versions of each package, or images of each repository, from eviction by age (default: 0); see [Retention](#retention) |
| `storage.retention.metadata` | `PROXY_STORAGE_RETENTION_METADATA` | - | Delete the records of versions whose files were all evicted and that were not requested for this long (e.g. "90d"; default: off); see [Pruning metadata](#pruning-metadata) |

`storage.max_size` counts cached artifacts and cached metadata documents (`cache_metadata`). When the total goes over the limit, the least recently served entries of either kind are evicted first; an evicted metadata document is fetched from upstream again on the next request for it. Pushed artifacts are not counted or evicted. An artifact replaced by a refetch stays in storage for at least an hour, or `storage.direct_serve_ttl` if longer, so requests already reading it can finish, and storage use can exceed the limit by what was replaced in that time.

### Cache misses

On a cache miss the proxy sends the artifact to the client while it stores it, so the client gets its first bytes as soon as the upstream sends them, rather than after the whole artifact is stored. Clients that give up after a while without data, such as git-lfs (30 seconds) or pacman (10 seconds), no longer time out on large artifacts. The response carries the `Content-Length` the upstream declares; without one it goes out chunked. Once stored, the artifact is served with its size.

The bytes are checked against the digest the upstream declares, where it declares one, as they are sent. On a mismatch the connection is aborted before the response completes, so the client never receives a tampered artifact as a good one, and nothing is cached. The upstream is read at its own speed whatever the client's: a client more than 8 MB behind continues from the stored copy once it is stored, so a slow client doesn't hold back the download, other requests waiting for it, or `artifact_timeout`. If the client goes away, the artifact is still stored. If storing it fails, for example because the disk is full, the client still gets the whole artifact; the failure is logged at error level and counted in `proxy_artifacts_served_uncached_total`, so a cache that has stopped filling doesn't go unnoticed while every request succeeds.

Requests for the same artifact that arrive while it is being stored wait for the stored copy, as do `HEAD` requests and requests with a `Range` header, which are answered from it with its size. With a `block`-mode scanner configured for the ecosystem, a miss is stored and scanned before anything is sent, as before (see [Artifact Scanning](#artifact-scanning)).

### Serving artifacts without storing them

With `storage.cache_artifacts: false` the proxy streams every artifact download from upstream to the client and stores no artifacts. Metadata is still filtered and cached, so cooldown and the denylist apply as usual, and the database still holds the publish times cooldown needs. Use it when another caching layer, such as an Artifactory remote repository, sits in front of the proxy and caching artifacts twice only costs storage.

```yaml
storage:
  cache_artifacts: false
```

Every download is a fresh upstream fetch, and concurrent requests for the same artifact are not combined. Artifacts with a digest known up front (OCI blobs, Swift archives, Helm charts, PyPI files the JSON API lists, Cargo crates with a `cksum` in the index) are verified while streaming: the response is sent chunked, and on a mismatch the connection is aborted before the response completes so the client never receives a tampered artifact as a good one. The same happens when the upstream connection fails mid-download.

`cache_artifacts: false` cannot be combined with `scanning.enabled`, `storage.direct_serve`, `mirror_api`, `mirror.schedules` or `mirror.refresh`, which all need stored artifacts, and the `mirror` command refuses to run with it.

### Retention

Retention evicts cached artifacts that nobody has downloaded for a while. It works alongside `storage.max_size`: retention removes what has gone unused, and the size limit still applies to whatever is left.

The `ecosystems` and `packages` entries below only pass validation once the ecosystems they name support retention; see the table further down.

```yaml
storage:
  retention:
    default: "30d"
    ecosystems:
      npm: "14d"
      maven: "0"
    packages:
      "pkg:npm/lodash": "0"
    sweep_interval: "10m"
```

Each cached file ages on its own, counted from the last time the proxy served it, or from when it was fetched if it has not been served since. The blobs of an image that `mirror.schedules` keeps current also count from the last run that found them cached, so the schedule keeps them; for `max_size` eviction such a run doesn't count as use. A newer release of the same package does not shorten the life of older versions. Durations take a `d` suffix for days, and `"0"` or an empty value means never evict by age. With no retention configured, artifacts stay until `max_size` evicts them. `sweep_interval` must be at least `1m`.

A package rule wins over an ecosystem rule, which wins over `default`. Package rules are keyed by package PURL without a version, written in one of the forms the table below lists for the ecosystem. The ecosystems and package rules can only name ecosystems that support retention in the running version; anything else, including a typo, stops the proxy at startup with an error naming the setting. `default` applies only to supported ecosystems, except `generic`, which requires an explicit rule. Support is added one ecosystem at a time, so a later release can make an existing `default` cover more ecosystems. On startup the proxy logs which ecosystems retention supports (`covered`) and which ones `default` does not reach (`default_not_applied`), including `generic`. The web UI's dashboard shows the retention settings next to `storage.max_size`, with package rules only counted since the UI has no authentication, and the upstreams page shows the retention that applies to each ecosystem's files without a package rule.

`keep_latest` keeps the newest versions of each package, however long ago they were served:

```yaml
storage:
  retention:
    default: "30d"
    keep_latest: 2
```

With this, the files of the two highest cached versions of a package are never evicted by age, and older versions expire by their rule as before. Versions are ordered by the ecosystem's version rules, not by when they were fetched, and a prerelease counts like any other version. Only versions in the cache count, not those upstream, so the kept ones need not be the latest releases. `keep_latest` applies to `cargo`, `golang`, `npm`, `pypi` and, by image, `oci`; the other ecosystems ignore it, since many of them cache files under a digest or a build rather than a version. On startup the proxy logs the ecosystems it reaches (`keep_latest_covered`). `storage.max_size` can still evict a kept version.

For `oci` there are no versions to order, so `keep_latest` counts images instead: it keeps the blobs of the images of a repository that a tag most recently pointed at. With `keep_latest: 2` and one tag such as `beta` in use, that is the image `beta` points at now and the one it pointed at before. The count is per repository, not per tag, so with several tags in use set it at least that high. A blob that a kept image shares with an older one stays.

To know which blobs an image needs, the proxy records what each manifest it serves references, in the `image_manifests` table. This has a few consequences:

- An image only counts once its tag was pulled or mirrored, and its blobs are known once its platform manifest was pulled too. Until then they expire by their rule as before. The records are pruned hourly, also without a retention rule: while `keep_latest` is off, those of images that no tag points at any more go, so they don't count when it is turned on, and so do tags not pulled for 90 days.
- An image pulled only by digest is not counted and not kept.
- A multi-platform tag counts as one image, also when a client that accepts no image index was served one platform's manifest for it.
- Homebrew bottles and Helm charts pulled over OCI are images here: the newest versions of a bottle or chart are those whose tags were last asked for.

Generic retention is opt-in because release assets may disappear upstream and cannot then be downloaded again after eviction. An existing `default` never starts evicting generic downloads. Set `ecosystems.generic: "30d"` to cover all generic artifacts, or configure only selected GitHub repositories:

```yaml
storage:
  retention:
    default: "30d"  # Other supported ecosystems; never generic.
    packages:
      "pkg:generic/jqlang%2Fjq": "30d"
```

The package rule covers every release and asset in that repository, but each cached file ages separately. Other generic repositories remain exempt from age-based eviction. A package rule of `"0"` also exempts that repository when `ecosystems.generic` is enabled. The independent `storage.max_size` limit still applies.

| Ecosystem key | Retention supported | Package rule form |
|---------------|---------------------|-------------------|
| `alpine` | yes | `pkg:apk/curl` or `pkg:apk/alpine/curl`; case doesn't matter. A rule covers the package in every configured APK repository. Alpine mirrors keep only the current build of each package per release, so an evicted older one can't be fetched again. |
| `cargo` | yes | `pkg:cargo/serde`, the crate name as published; case, `-` and `_` have to match, so `pkg:cargo/inflector` doesn't cover `Inflector`. |
| `composer` | yes | `pkg:composer/symfony/console`; case doesn't matter. A key without a vendor is refused. |
| `conan` | yes | `pkg:conan/zlib`, the recipe name; a rule covers every version, revision and user/channel of it. |
| `conda` | yes | `pkg:conda/conda-forge/numpy`, with the channel as the namespace; the package name's case doesn't matter. A key without a channel is refused. |
| `cran` | yes | `pkg:cran/ggplot2`, the package name as published, case included (`pkg:cran/Rcpp`). A rule covers source and binary builds alike. |
| `deb` | yes | `pkg:deb/curl`; case doesn't matter. A vendor namespace such as `pkg:deb/debian/curl` is accepted and dropped, so a rule covers the package from every configured archive. Debian and Ubuntu archives only keep the current version per suite, so an evicted older one can't be fetched again. |
| `freebsd` | yes | `pkg:bsd/freebsd/zsh`, the package name as published, case included (`pkg:bsd/freebsd/FreeBSD-acct`). A rule covers the package in every configured repository and ABI. Only packages under `Hashed/` are cached, and mirrors keep only the current build, so an evicted older one can't be fetched again. |
| `gem` | yes | `pkg:gem/rails`, the gem name as published, case included. |
| `generic` | yes, explicit rules only | `pkg:generic/owner%2Frepo` for a GitHub Release repository such as `jqlang/jq`. The ecosystem rule covers all cached version-pinned generic downloads, including GitHub Release assets and configured `generic_artifacts`. The global `default` never applies; metadata/API responses are not artifact retention candidates. |
| `golang` | yes | `pkg:golang/github.com/stretchr/testify`, the module path as in `go.mod`; case doesn't matter. A major version like `/v2` (or `.v3` on gopkg.in) is a module of its own and needs its own rule. The `!`-escaped form from proxy URLs and the module cache (`github.com/!azure/...`) is refused. |
| `helm` | yes | No package rules: charts are cached per repository and digest, not under the chart name. The `helm` rule and `default` cover charts from HTTP repositories; charts pulled over OCI fall under `oci`. |
| `hex` | yes | `pkg:hex/phoenix`, the package name as published. |
| `julia` | yes | No package rules: a julia PURL needs a `uuid` qualifier, which the cache doesn't store. The `julia` rule and `default` cover package tarballs, artifacts and registry snapshots alike. |
| `maven` | yes | `pkg:maven/com.google.guava/guava`, group and artifact as published, case included. Gradle build cache entries are not covered; they use `gradle.build_cache.max_age`. |
| `npm` | yes | `pkg:npm/lodash`, `pkg:npm/@babel/core`; the name has to match exactly, case included, so `pkg:npm/jsonstream` doesn't cover `JSONStream`. |
| `nuget` | yes | `pkg:nuget/Newtonsoft.Json`; case doesn't matter. |
| `oci` | yes | `pkg:oci/library/nginx`, the repository name of the pull. A named upstream keeps its prefix, also when containerd reaches it through `ns`: `ghcr.io/owner/app` pulled that way is `pkg:oci/upstream/ghcr/owner/app`. Homebrew bottles use Homebrew's image name, with `@` written as `/` and `+` as `x` (`openssl@3` is `pkg:oci/homebrew/core/openssl/3`). Helm charts pulled over OCI are stored like images. Only blobs are evicted; manifests stay in the metadata cache. |
| `pub` | yes | `pkg:pub/http`, the package name as published. |
| `pypi` | yes | `pkg:pypi/requests`; case doesn't matter, and a run of `-`, `_` and `.` folds to one `-`, so one rule covers every spelling of `zope.interface`. |
| `rpm` | yes | `pkg:rpm/curl`, the name as packaged, case included (`pkg:rpm/NetworkManager`). A vendor namespace such as `pkg:rpm/fedora/curl` is accepted and dropped. Fedora and EPEL update repositories keep only the latest build of a package, so an evicted older one may not be fetchable again. |
| `swift` | yes | `pkg:swift/apple/swift-nio`, with the registry scope as the namespace, or the stored form `pkg:generic/swift-registry/apple.swift-nio`; case doesn't matter. A source repository key like `pkg:swift/github.com/apple/swift-nio` is looked up through `upstream.swift`'s `/identifiers` before each sweep and applies to every identity listed for it; until every such key resolves, Swift artifacts aren't swept, so a rule that keeps a package is never skipped. |

An evicted artifact is fetched again from upstream on the next request. Packages preloaded with `proxy mirror` age from the time they were mirrored, so an unused mirrored package is evicted like any other. Running `proxy mirror` again over a package that is still cached counts as a download and restarts its clock, so packages a scheduled mirror job keeps listing never age out. A registry that removes old releases (Linux distribution archives in particular) cannot serve an evicted version again, so set those ecosystems' rules with that in mind.

Expired artifacts are not deleted right away. Their records are cleared and the files wait in the same queue a replaced artifact goes through, for at least an hour (or `storage.direct_serve_ttl` if longer), so downloads already in progress can finish. `storage.max_size` counts the space as free from the moment the record is cleared. Once that wait is over, each minute the queue is worked through for up to 30 seconds, pausing until the next minute after a delete fails. One sweep clears at most 10,000 artifacts, so the first sweep over a large, old cache spreads its evictions, and the downloads that bring popular artifacts back, over several intervals.

With several proxies sharing one database and `database.hit_flush_interval` set, a proxy's sweep cannot see downloads another proxy has not written yet. Keep retention durations well above the flush interval.

#### Pruning metadata

Eviction, by retention or by `storage.max_size`, removes a file but keeps the records of its package and version, so the package and version counts on the dashboard and in `/stats` keep growing. Set `metadata` to delete those records once nobody has asked for the version for that long:

```yaml
storage:
  retention:
    metadata: "90d"
```

With each sweep, a version is deleted together with its artifact records when every one of its files has been evicted and none was requested within the period, counted from the eviction for a file that was never requested. A package goes once it has no versions left. The proxy keeps:

- versions with a pushed (`local`) file,
- versions a project's SBOM lists, and the packages such projects list,
- container image repositories, which have tag or manifest records,
- versions with no artifact record at all, such as those only cooldown or enrichment looked up.

A pruned version is recorded again like a new one when it is next requested. What the proxy had stored for it is lost: its `published_at`, `license` and `integrity`, and the download count and last access time of its files. The publish time is looked up from upstream again where cooldown needs it. Stored vulnerability data is kept per package name and is not touched.

`metadata` is off by default, as is `"0"` or an empty value. It runs with the retention sweep every `sweep_interval`, also when no retention rule is set, and deletes at most 10,000 versions per sweep.

### Amazon S3

```yaml
storage:
  url: "s3://my-bucket"
```

Configure credentials via environment variables:

```bash
export AWS_ACCESS_KEY_ID=your-key
export AWS_SECRET_ACCESS_KEY=your-secret
export AWS_REGION=us-east-1
```

Objects up to 16 MiB are buffered in memory and sent in one request. Larger ones are uploaded in 5 MiB parts, two at a time, so a large artifact being cached holds about 30 MiB of upload buffers. Azure Blob Storage uploads use the same part size and concurrency.

### S3-Compatible (MinIO, etc.)

```yaml
storage:
  url: "s3://my-bucket?endpoint=http://localhost:9000&disableSSL=true&s3ForcePathStyle=true"
```

## Database

The proxy supports SQLite (default) and PostgreSQL for storing package metadata.

### SQLite

```yaml
database:
  driver: "sqlite"
  path: "./cache/proxy.db"
```

| Config | Environment | Flag | Description |
|--------|-------------|------|-------------|
| `database.driver` | `PROXY_DATABASE_DRIVER` | `-database-driver` | `sqlite` or `postgres` |
| `database.path` | `PROXY_DATABASE_PATH` | `-database-path` | SQLite file path |

The database runs in WAL mode. Writes go through a single connection, since SQLite allows one writer at a time. Reads use a separate pool of read-only connections (one per CPU, between 2 and 8), so request lookups don't wait behind writes, stats queries or eviction scans. An in-memory database (`:memory:`) uses one connection for both.

The SQLite database needs a local disk or a block-backed volume, even with one replica. SQLite's WAL mode doesn't work on network filesystems such as NFS ([sqlite.org/wal.html](https://www.sqlite.org/wal.html)), which shows up as stalled requests and `database disk image is malformed`. A Kubernetes `ReadWriteOnce` volume doesn't guarantee suitable storage, since its storage class can still be NFS. If only network filesystem storage is available to the proxy, use `driver: postgres`. Artifact storage can stay on NFS, on a separate volume from the SQLite database.

### PostgreSQL

```yaml
database:
  driver: "postgres"
  url: "postgres://user:password@localhost:5432/proxy?sslmode=disable"
```

| Config | Environment | Flag | Description |
|--------|-------------|------|-------------|
| `database.url` | `PROXY_DATABASE_URL` | `-database-url` | PostgreSQL connection URL |

### Several instances

Several instances can serve one cache when they share a PostgreSQL database and storage. The storage can be S3 or a `file://` directory on a volume every instance mounts, such as NFS, CephFS or a Kubernetes `ReadWriteMany` volume. Each fetch writes its own file and renames it into place, and records are updated with compare-and-swap, so concurrent fetches and a crashed instance leave no partial files or records that don't match a file. SQLite only supports a single instance.

Instances coordinate through PostgreSQL advisory locks:

- Instances started together create the schema and run migrations one after the other.
- Eviction, reclaim, retention and the Gradle build cache sweep run on one instance at a time. An instance that finds a job running elsewhere skips that pass.
- A [scheduled mirror](#scheduled-refresh) runs on whichever instance reaches it first in each interval.

Cache misses are fetched from upstream once across instances. The instance that fetches holds a lease on the miss in the `fetch_leases` table and renews it while it downloads. Another instance missing the same file waits until it is stored and serves the stored copy; `proxy_fetch_lease_waits_total` counts those waits. If the fetch fails, the instances waiting on it stop waiting together: each serves its stale metadata copy if it has one, and otherwise fetches itself, so a failing upstream costs every instance one attempt at the same time rather than one after another. When the fetch failed because the upstream rate limited it, the waiters without a stale copy answer 503 with the upstream's `Retry-After` instead of fetching. A lease of an instance that stopped expires after 30 seconds. Metadata is shared this way only with [`cache_metadata`](#metadata-caching) and a `metadata_ttl` above zero, since without a stored copy there is nothing to wait for. A cache hit costs no extra query; a miss costs one.

Rate-limit holds (see `upstream_holds` under [Health Check](../README.md#health-check)) are shared through the `upstream_holds` table. When one instance gets a 429, or a 503 with `Retry-After`, it records the host and the end of the hold, and the other instances stop sending to that host too instead of each waiting for its own 429. Each instance rereads the table at most every two seconds, so another instance can still send for up to two seconds after a hold starts. A hold is also recorded with SQLite, where it then outlasts a restart.

Each instance needs its own [`git.cache_dir`](#git-repositories).

### Hit counts

Every cache hit updates the artifact's hit count and last-access time, which the stats pages and LRU eviction use. Rather than writing each hit as its own transaction, the proxy counts hits in memory and writes them together every `hit_flush_interval`. SQLite allows one writer at a time, and the proxy writes through a single SQLite connection, so with a write per hit, concurrent downloads queue behind each other.

```yaml
database:
  hit_flush_interval: "1s"
```

| Config | Environment | Flag | Description |
|--------|-------------|------|-------------|
| `database.hit_flush_interval` | `PROXY_DATABASE_HIT_FLUSH_INTERVAL` | - | How often batched hits are written (default `1s`). `0` writes each hit as it happens. |

Hits not yet written are lost if the process is killed; a normal shutdown writes them.

## Logging

```yaml
log:
  level: "info"
  format: "text"
```

| Config | Environment | Flag | Values |
|--------|-------------|------|--------|
| `log.level` | `PROXY_LOG_LEVEL` | `-log-level` | `debug`, `info`, `warn`, `error` |
| `log.format` | `PROXY_LOG_FORMAT` | `-log-format` | `text`, `json` |

Each request is logged as a `request` line with its method, path, status and duration. The line is at info when the response status is below 400 and at warn for a 4xx or 5xx, so with `log.level: warn` the proxy writes a `request` line only for failed requests. Clients cause some 4xx responses in normal use, such as the 401 that a registry requiring a token returns to a container client's first request.

When systemd runs the proxy with stderr connected to the journal, each log line starts with an `sd-daemon` priority prefix: `<3>` for error, `<4>` for warn, `<6>` for info and `<7>` for debug. journald strips the prefix and stores the line at that priority, so `journalctl -u proxy -p warning` lists the warnings and errors. Lines written straight to stderr are stored at info: startup failures (an invalid configuration, for example), configuration warnings, panic traces from request handlers and messages from Go's `net/http` server. The proxy writes the prefix, in both formats, when the device and inode in systemd's `JOURNAL_STREAM` variable match stderr. Output to a terminal, file or pipe has no prefix.

## Access Log

The optional access log records client requests and each HTTP exchange with an upstream registry. It is always written as JSONL, with one JSON object per line. Records for the same client request share a `request_id`.

```yaml
access_log:
  path: "/var/log/proxy/access.jsonl"
```

| Config | Environment | Flag | Description |
|--------|-------------|------|-------------|
| `access_log.path` | `PROXY_ACCESS_LOG_PATH` | `-access-log` | File to append JSONL records to; empty disables the log |

Each client request record carries `remote_addr` (the TCP peer, host and port), `remote_ip` (the address the request is attributed to), `user_agent`, `client` (the tool name derived from the User-Agent), `ecosystem`, and `bytes` (the response body size written to the client). The structured log carries the same `client`, `remote` and `remote_ip` fields.

`remote_ip` follows the top-level `trust_forwarded_for` setting. Enable that only when the proxy sits behind a load balancer or ingress that sets the header: any client can send `X-Forwarded-For`, so behind such a hop it is the only way to see the real caller, but in front of one it lets a caller choose what address it is logged as. It can also choose a fresh one per request, which fills the bounded source table on `/ui/analytics` and evicts the genuine callers from it. `remote_addr` is unaffected and always records the TCP peer.

The parent directory must exist and be writable when the proxy starts. A newly created log file is readable and writable only by the proxy process owner.

A request that receives a rate limit response from an upstream can produce records like these:

```json
{"time":"2026-08-16T12:00:00Z","event":"upstream","request_id":"host/example-000001","method":"GET","url":"https://registry.example/packages/example","status_code":429,"duration_ms":42}
{"time":"2026-08-16T12:00:00Z","event":"request","request_id":"host/example-000001","method":"GET","path":"/npm/example","status_code":502,"duration_ms":43,"remote_addr":"192.0.2.10:41234"}
```

Upstream retries and OCI authentication calls are separate `upstream` records, so the log preserves every status returned over the wire. Network failures have an `error` field and no `status_code`. URL credentials, query strings, and fragments are omitted from both upstream URLs and client paths.

## Upstream Registries

Each upstream used by a built-in package route can be set in YAML or JSON under `upstream`, or with its matching environment variable. Existing installations keep the same public upstreams by default. Trailing slashes are ignored.

| Config | Environment | Default |
|--------|-------------|---------|
| `upstream.allow_private_hosts` | `PROXY_UPSTREAM_ALLOW_PRIVATE_HOSTS` | `[]` |
| `upstream.allow_loopback` | `PROXY_UPSTREAM_ALLOW_LOOPBACK` | `false` |
| `upstream.npm` | `PROXY_UPSTREAM_NPM` | `https://registry.npmjs.org` |
| `upstream.npm_full_metadata` | `PROXY_UPSTREAM_NPM_FULL_METADATA` | `false` |
| `upstream.npm_change_feed` | `PROXY_UPSTREAM_NPM_CHANGE_FEED` | `false` (see [change feeds](#change-feeds)) |
| `upstream.cargo` | `PROXY_UPSTREAM_CARGO` | `https://index.crates.io` |
| `upstream.cargo_download` | `PROXY_UPSTREAM_CARGO_DOWNLOAD` | `https://static.crates.io/crates` |
| `upstream.gem` | `PROXY_UPSTREAM_GEM` | `https://rubygems.org` |
| `upstream.go` | `PROXY_UPSTREAM_GO` | `https://proxy.golang.org` |
| `upstream.go_sumdbs_offline` | `PROXY_UPSTREAM_GO_SUMDBS_OFFLINE` | `false` |
| `upstream.generic_defaults` | `PROXY_UPSTREAM_GENERIC_DEFAULTS` | `false` (see [default generic upstreams](#default-generic-upstreams)) |
| `upstream.go_vulndb` | `PROXY_UPSTREAM_GO_VULNDB` | `https://vuln.go.dev` |
| `upstream.osv` | `PROXY_UPSTREAM_OSV` | `https://api.osv.dev/v1` |
| `upstream.hex` | `PROXY_UPSTREAM_HEX` | `https://repo.hex.pm` |
| `upstream.hex_api` | `PROXY_UPSTREAM_HEX_API` | `https://hex.pm` |
| `upstream.pub` | `PROXY_UPSTREAM_PUB` | `https://pub.dev` |
| `upstream.pypi` | `PROXY_UPSTREAM_PYPI` | `https://pypi.org` |
| `upstream.pypi_download` | `PROXY_UPSTREAM_PYPI_DOWNLOAD` | `https://files.pythonhosted.org` |
| `upstream.maven` | `PROXY_UPSTREAM_MAVEN` | `https://repo1.maven.org/maven2` |
| `upstream.gradle_plugin_portal` | `PROXY_UPSTREAM_GRADLE_PLUGIN_PORTAL` | `https://plugins.gradle.org/m2` |
| `upstream.nuget` | `PROXY_UPSTREAM_NUGET` | `https://api.nuget.org` |
| `upstream.nuget_search` | `PROXY_UPSTREAM_NUGET_SEARCH` | `https://azuresearch-usnc.nuget.org` |
| `upstream.composer` | `PROXY_UPSTREAM_COMPOSER` | `https://packagist.org` |
| `upstream.composer_repository` | `PROXY_UPSTREAM_COMPOSER_REPOSITORY` | `https://repo.packagist.org` |
| `upstream.composer_change_feed` | `PROXY_UPSTREAM_COMPOSER_CHANGE_FEED` | `false` (see [change feeds](#change-feeds)) |
| `upstream.conan` | `PROXY_UPSTREAM_CONAN` | `https://center.conan.io` |
| `upstream.chef` | `PROXY_UPSTREAM_CHEF` | `https://supermarket.chef.io` |
| `upstream.conda` | `PROXY_UPSTREAM_CONDA` | `https://conda.anaconda.org` |
| `upstream.cran` | `PROXY_UPSTREAM_CRAN` | `https://cloud.r-project.org` |
| `upstream.julia` | `PROXY_UPSTREAM_JULIA` | `https://pkg.julialang.org` |
| `upstream.swift` | `PROXY_UPSTREAM_SWIFT` | `https://tuist.dev/api/registry/swift` |
| `upstream.oci_default` | `PROXY_UPSTREAM_OCI_DEFAULT` | `https://registry-1.docker.io` |
| `upstream.debian` | `PROXY_UPSTREAM_DEBIAN` | `http://deb.debian.org/debian` |
| `upstream.rpm` | `PROXY_UPSTREAM_RPM` | `https://dl.fedoraproject.org/pub/fedora/linux` |
| `upstream.rpm_repository_paths` | - | `["updates/{release}/Everything/{arch}", "releases/{release}/Everything/{arch}/os"]` |
| `upstream.homebrew_api` | `PROXY_UPSTREAM_HOMEBREW_API` | `https://formulae.brew.sh/api` |
| `upstream.homebrew_artifact` | `PROXY_UPSTREAM_HOMEBREW_ARTIFACT` | `https://ghcr.io` |
| `upstream.apk_snapshots` | `PROXY_UPSTREAM_APK_SNAPSHOTS` | disabled; see [Alpine APK snapshots](#alpine-apk-snapshots) |

Private, ULA, CGNAT, and loopback addresses are rejected by default. Add each private upstream hostname or IP address to `upstream.allow_private_hosts`. The matching environment variable accepts a comma-separated list. Loopback upstreams also require `upstream.allow_loopback: true`. That setting permits upstream requests and redirects to reach any loopback address.

Upstream requests honour `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`. When a request goes through a forward proxy, these rules apply twice: to the forward proxy's own address, which therefore has to be listed in `upstream.allow_private_hosts` if it is private, and to the request's destination, which the proxy resolves before handing the request over. Link-local addresses such as `169.254.169.254` are always refused. A destination the proxy cannot resolve itself is passed to the forward proxy, since some networks only resolve public names there; the forward proxy's own policy decides what such a name may reach.

```yaml
upstream:
  allow_private_hosts:
    - "upstream-proxy.internal"
  pypi: "http://upstream-proxy.internal/pypi"
  pypi_download: "http://upstream-proxy.internal/pypi"
```

For protocols that use separate metadata and download services, configure both values. They may point to the same endpoint when chaining proxies:

```yaml
upstream:
  pypi: "https://upstream-proxy.example.com/pypi"
  pypi_download: "https://upstream-proxy.example.com/pypi"
  nuget: "https://upstream-proxy.example.com/nuget"
  nuget_search: "https://upstream-proxy.example.com/nuget"
  composer: "https://upstream-proxy.example.com/composer"
  composer_repository: "https://upstream-proxy.example.com/composer"
```

The proxy reads `packages.json` from `upstream.composer_repository` and keeps it in memory for the metadata TTL, or an hour when the TTL is 0, whether or not `cache_metadata` is on. A failed fetch is not retried within that time: the last good copy is used, or the entries are left out. It passes on its `security-advisories` and `filter` entries (Packagist's malware list) with URLs pointing at the proxy. An upstream that offers neither is still usable; `composer audit` then reports nothing from it. A filter `api-url` is not passed on; Composer reads filter entries from package metadata instead.

`upstream.hex_api` is used for cooldown timestamps and must expose Hex's `/api/packages/{name}` JSON endpoint.

`upstream.chef` is the Supermarket served at `/chef/`, for Berkshelf (`source "https://proxy.example.com/chef"`) and Policyfiles (`default_source :supermarket, "https://proxy.example.com/chef"`). The upstream has to serve the Supermarket API: `/universe`, `/api/v1/cookbooks/{name}`, its versions and their downloads. A private Supermarket that needs credentials takes them from `upstream.auth`, scoped to its URL. A download redirect to another host, such as the storage bucket behind Supermarket, does not receive them:

```yaml
upstream:
  chef: "https://supermarket.example.com"
  auth:
    "https://supermarket.example.com":
      type: bearer
      token: "${SUPERMARKET_TOKEN}"
```

### Changing an upstream

Pointing an ecosystem at another upstream keeps its cache. Cached files are found by package name, version and filename, not by the upstream they came from.

The index follows the configured upstream. Versions the new upstream doesn't list drop out of the index the proxy serves: at once without `cache_metadata`, and once the cached copy is older than `metadata_ttl` with it. Their cached files stay downloadable for clients that request them by URL, for example from a lockfile.

A cached file can differ from the one the new upstream serves under the same name, and a client that checks its download against the index then refuses the cached copy. For PyPI the proxy reads the SHA-256 the upstream's JSON API (`/pypi/{name}/json`) lists for a file it fetches. A fetched file with another SHA-256 is not cached, and its response is aborted before it completes, so the client rejects it (see [cache misses](#cache-misses)). A cached file is served without asking the upstream. It is only rechecked with `cache_metadata` on, against a copy of the document the metadata cache holds within `metadata_ttl`, and one with another SHA-256 is fetched again. A file is served unchecked when the upstream has no JSON API for the package, when its document doesn't list the file, or, without cooldown, when the document can't be read. A copy of the document the metadata cache serves past `metadata_ttl` because the JSON API failed counts as not read: another upstream may have sent it, so the file is served unchecked with cooldown on as well. The same goes for a copy served while the document is [being refreshed](#serving-past-the-ttl-while-refreshing).

For Cargo the proxy compares a crate it fetches with the `cksum` the sparse index lists for the version. A crate with another SHA-256 is not cached, and its response is aborted before it completes. A cached crate is served without asking the upstream for its `cksum`. It is rechecked against an index the metadata cache holds within `metadata_ttl`, or one the cooldown check has just read, and fetched again if its SHA-256 differs. A crate is served unchecked when the index has no `cksum` for the version or a malformed one, and when the index is a copy past `metadata_ttl`, served because the upstream failed or while it is refreshed. It is also served unchecked when the index can't be read, unless the crate isn't cached and cooldown needs its publish time from the index: the download then fails.

### Turning ecosystems off

Every built-in package route is served by default. `disabled_ecosystems` (`PROXY_DISABLED_ECOSYSTEMS`, a comma-separated list) turns ecosystems off by key:

```yaml
disabled_ecosystems: [pypi, cargo, oci]
```

A turned-off ecosystem's routes answer every request with 404, including routes under a [cooldown profile](#cooldown-profiles), and never reach its upstream. It is left off the install page, `proxy mirror`, mirror API jobs, `mirror.schedules` and `mirror.refresh` fail its packages with an error saying it is turned off, without asking its upstream for versions or indexes, and its change feed isn't followed. What is already cached for it stays, and is still shown in the dashboard and evicted as before.

The keys are `alpine`, `arch`, `cargo`, `chef`, `composer`, `conan`, `conda`, `cran`, `deb`, `freebsd`, `gem`, `golang`, `gradle` (the build cache), `helm`, `hex`, `homebrew`, `julia`, `maven`, `npm`, `nuget`, `oci`, `pub`, `pypi`, `rpm`, `swift` and `terraform`, case-insensitive; `apk`, `debian`, `docker`, `go`, `brew`, `packagist` and `rubygems` are accepted for the same ecosystems. Any other name stops the proxy at startup. `oci` is everything under `/v2/`, so it also stops Homebrew bottle downloads and Helm charts pulled over OCI. `git` and `generic` serve only what `upstream.git` and `upstream.generic` configure, so they are turned off by leaving those out.

### Private package routes

Clients that use the proxy as their only registry can still install private packages. A package route sends every package whose name matches a pattern to a private registry, and never to the default upstream:

```yaml
upstream:
  composer_routes:
    "example/*": "https://packages.example.com/composer"
  npm_routes:
    "@example/*": "https://packages.example.com/npm"
  allow_private_hosts:
    - "packages.example.com"
  auth:
    "https://packages.example.com":
      type: bearer
      token: "${PRIVATE_REGISTRY_TOKEN}"
```

- Patterns use Go's [`path.Match`](https://pkg.go.dev/path#Match) syntax and are matched case-insensitively. `*` does not cross `/`, so `example/*` matches `example/library` but not `example-fork/library`. The longest matching pattern wins.
- A Composer route URL is the repository base that serves `/p2/{vendor}/{package}.json`. A route also covers the package's dev versions in `/p2/{vendor}/{package}~dev.json`; patterns are matched against the package name without `~dev`.
- An npm route URL is the registry base that serves `/{package}`. Tarball URLs in its packuments must be on the same host and below the same path.
- A routed package is not looked up anywhere else. If the private registry does not have it, the client gets a 404. If the registry fails or rejects the credentials, the client gets a 502. A package with the same name on the public registry is never served in its place (dependency confusion).
- Metadata and artifacts of routed packages are cached under keys that include the route's URL. Entries cached from the public registry before a route was added are never served for a routed package.
- With cooldown enabled, the publish time of a routed npm or Composer version always comes from the route's metadata. Times recorded for the public package of the same name, or for a route's previous URL, are not used, and routed downloads do not record times of their own.
- Composer metadata of routed packages carries an empty `notification-url`, so Composer does not report their installs to the default upstream's `notify-batch` endpoint.
- Use `upstream.auth` for the registry's credentials. The proxy has no authentication of its own, so every client that can reach it can download routed packages.
- Search (`/composer/search.json`) and the package list (`/composer/packages/list.json`) still come from the default upstream only.
- Composer security advisories and filter lists come from the default upstream. Routed package names, and those in `hosted.composer_vendors`, are removed from advisories requests before they are sent, so they only get advisories that their route's own metadata carries.
- Attestations of a routed npm version (`/npm/-/npm/v1/attestations/...`) come from the route, like its tarballs.
- npm audit, signing-key, search and ping requests still go to `upstream.npm`. An audit request lists every package in the dependency tree, routed ones included.
- Routes can only be set in the configuration file, not with environment variables.

Helm HTTP repositories and additional OCI registries are configured as named maps:

```yaml
upstream:
  # Named HTTP Helm chart repositories, served at /helm/{name}/.
  helm:
    bitnami: "https://charts.bitnami.com/bitnami"

  # Named OCI registries. Select one with the repository prefix
  # upstream/{name}/, e.g. oci://proxy.example.com/upstream/ghcr/owner/chart.
  oci:
    ghcr: "https://ghcr.io"
```

Helm HTTP repositories are read-only. The proxy fetches and rewrites each
repository's `index.yaml` so chart archives are downloaded through the proxy.
Chart archives are retained only when their SHA-256 digest matches the digest
listed in the index. Relative and absolute chart URLs are both supported.

HTTP indexes can also contain `oci://` chart references. References matching the
host and port of a configured `upstream.oci` registry or `upstream.oci_default`
are rewritten through the OCI proxy, with named registries preferred. Unmatched
references are left unchanged, so Helm contacts those registries directly.
Automatic rewriting requires both the OCI upstream URL and `base_url` to be
root URLs without a path prefix. Repository paths, tags, and digests are preserved.

Generic HTTP upstreams proxy plain downloads from fixed base URLs:

```yaml
upstream:
  # Named HTTP upstreams, served at /generic/{name}/. The rest of the
  # request path and the query string are appended to the upstream URL.
  generic:
    github: "https://github.com"
    github-api: "https://api.github.com"
  # Paths each upstream may serve. Required for an upstream that
  # upstream.auth has credentials for.
  generic_paths:
    github-api:
      - "repos/*/*/releases"
      - "repos/*/*/releases/**"
      - "repos/*/*/tags"
  auth:
    # Optional: raise the GitHub API rate limit. Scoped to this host only,
    # so the token is never sent to the object store GitHub redirects to.
    "https://api.github.com":
      type: bearer
      token: "${GITHUB_TOKEN}"
```

#### Default generic upstreams

`/generic` serves nothing until an upstream is configured. `upstream.generic_defaults: true` (`PROXY_UPSTREAM_GENERIC_DEFAULTS=true`) adds these five, the hosts tools such as mise download from most:

| Name | Upstream |
|------|----------|
| `github` | `https://github.com` |
| `github-api` | `https://api.github.com` |
| `apache` | `https://archive.apache.org` |
| `nodejs` | `https://nodejs.org` |
| `golang` | `https://dl.google.com/go` |

```yaml
upstream:
  generic_defaults: true
```

An upstream in `upstream.generic` with one of these names keeps its URL, and other upstreams there are served next to the defaults. `generic_paths` and `generic_artifacts` take the default names like configured ones. Credentials in `upstream.auth` for a default upstream need `generic_paths`, as for any generic upstream. To leave one of the five out, list the upstreams you want under `upstream.generic` instead of setting `generic_defaults`.

Only configured upstreams are reachable, so this is not an open HTTP proxy.
The path is sent to the upstream as the client escaped it, so an escaped slash
stays inside its segment: `/generic/deps-dev/v3alpha/systems/NPM/packages/%40types%2Fnode`
fetches `packages/%40types%2Fnode`, not `packages/@types/node`. Escaped and
unescaped forms of a path are fetched and cached apart, but whether a path is
allowed or an artifact, and which one, is decided on the unescaped path. A path with
a literal `;`, or with escapes alongside a character that should have been
escaped (such as `%3A|x`), answers 400, since it can't be forwarded as sent.
`generic_paths` limits an upstream to the paths after `/generic/{name}/` that
its patterns match; any other path answers 404. The patterns use the syntax of
`upstream.git` `repos`: `path.Match`, where `*` does not cross a `/`, and a
pattern ending in `/**` also matches every path nested below its prefix. The
patterns are matched against the unescaped path; a path containing an escaped
slash, or a `%`, `?`, `#` or backslash once unescaped, is refused for an
upstream with `generic_paths`. The patterns only check the path; the query string is passed
on as it is, except for release assets and the built-in artifact paths below,
which take none. An upstream without `generic_paths` serves every path.

When `upstream.auth` has credentials for a generic upstream, `generic_paths`
is required and the proxy refuses to start without it: everyone who can reach
the proxy can send requests with those credentials, so list only the paths
they need. For GitHub, use a fine-grained personal access token limited to
public repositories with read-only access; it raises the rate limit like any
other token but cannot read anything private, even through an allowed path.
Paths shaped like `{owner}/{repo}/releases/download/{tag}/{asset}` are
version-pinned GitHub release assets: they are stored in the artifact cache
and served from it without revalidation, including while the upstream is
down. A release asset takes no query string; a request for one with a query,
or with an escaped `?`, `#`, `;` or slash in its path, answers 400.

Upstreams pointed at these hosts get version-pinned paths built in, whatever
the upstream is named:

| Upstream URL | Cached as artifacts | Package name |
|---|---|---|
| `https://archive.apache.org` | `dist/{project dirs}/{version}/[binaries/]{file}`, where `{version}` starts with a digit | the project dirs, e.g. `maven/maven-3`, `maven/mvnd` |
| `https://nodejs.org` | `dist/v{version}/{file}` | the upstream name |
| `https://dl.google.com/go` | `go{version}.{os}-{arch}.tar.gz`, `.zip` and their `.sha256` | the upstream name |

Like release assets, these built-in paths take no query string; a request for
one with a query answers 400, as does one with an escaped `?`, `#`, `;` or slash in its
path. A path that a configured `generic_artifacts` pattern matches first keeps
its query.

Other upstreams can declare their own version-pinned paths in
`generic_artifacts`. These are tried before any built-in ones, so a configured
pattern that overlaps a built-in decides the package name. Each pattern is a regular expression that must match the
whole unescaped path after `/generic/{name}/`, with `version` and `file` named
groups (single path segments) and an optional `name` group for the package
name, which otherwise is the upstream name. Matching downloads are cached like
release assets and listed under the `generic` ecosystem, and a match with an
escaped `?`, `#`, `;` or slash in its path answers 400:

```yaml
upstream:
  generic:
    eclipse: "https://download.eclipse.org"
  generic_artifacts:
    eclipse:
      - 'jdtls/milestones/(?P<version>[^/]+)/(?P<file>[^/]+)'
```

Only list paths whose content never changes for a given version: a match is
never revalidated. For a configured pattern the query string is passed on and is part of the cache
key, so each distinct query is fetched and stored as a copy of its own. Only
`storage.max_size` or a `generic` retention rule removes them.

Every other path is served through the metadata cache (`cache_metadata`
must be enabled for offline fallback): fresh within `metadata_ttl`, then
revalidated with the upstream's `ETag`/`Last-Modified`, and served stale with
a `Warning: 110` header when the upstream fails, refuses or rate-limits the
request. Metadata responses are streamed through storage up to
`metadata_stream_max_size` (see [Metadata size limit](#metadata-size-limit)),
so keep large mutable downloads (`releases/latest/download/...`) off this
route.

This is the cache behind [mise](https://mise.jdx.dev)'s aqua backend; see the
mise section in the README for the client-side `url_replacements`.

`upstream.oci_default` sets the registry used by unprefixed `/v2` requests,
while `upstream.oci` selects named registries through the `upstream/{name}/`
repository prefix. For example, `oci://proxy.example.com/upstream/ghcr/owner/chart`
uses the `ghcr` registry with `owner/chart` as its repository.

The OCI handler only serves pulls (`GET` and `HEAD`). Pushes, such as a
BuildKit `--cache-to type=registry` export, need a separate registry.

containerd mirror requests carry the original registry host in an `ns` query
parameter (see the containerd section in the README). The proxy only looks the
host up and never connects to it: `docker.io`, `index.docker.io`,
`registry-1.docker.io` and the host of `upstream.oci_default` select the default
registry, and the host of each `upstream.oci` URL selects that named registry.
Hosts are compared case-insensitively. The scheme's default port (443 for
`https`, 80 for `http`) may be spelled out or left out in the image reference;
any other port must match exactly, so `https://registry.example:80` and
`https://registry.example` are two different registries. An
unknown host returns `404 NAME_UNKNOWN`, so containerd falls back to its next
host. Registry URLs with a path (for example an Artifactory repository path)
are not reachable through their own host in `ns`, only through
`upstream/{name}/` or through `upstream.oci_mirrors`. When two
entries share a host, the proxy logs a warning at startup; the default registry
wins, otherwise the alphabetically first name. Pulls through `ns`,
`upstream/{name}/` and unprefixed requests share the same cache entries.
Requests that combine the `upstream/{name}/` prefix with `ns`, as per-registry
containerd mirrors with `override_path = true` send them, are routed by the
prefix. They are accepted only when `ns` is the upstream's own host, a host
listed for it in `upstream.oci_mirrors`, or Docker Hub (`docker.io` and its
aliases). Docker Hub repository names have two path components and can never
start with `upstream/`, so a Docker Hub mirror behind any prefix stays
reachable. Any other host gets `404 NAME_UNKNOWN`: a containerd `_default`
mirror sends the same request for an image such as
`unconfigured.example/upstream/ghcr/owner/app`, and that pull must not be
answered from the `ghcr` upstream.

When a named upstream mirrors another registry, for example an Artifactory
remote of `ghcr.io`, say so in `upstream.oci_mirrors`:

```yaml
upstream:
  oci:
    ghcr: "https://artifactory.example.com/artifactory/api/docker/ghcr-remote"
  oci_mirrors:
    ghcr: ["ghcr.io"]
```

Each entry lists bare registry hosts as containerd sends them, optionally with
a port. A host can be listed for one upstream only. Those hosts select the
upstream for unprefixed `ns` requests and are accepted as `ns` on its
`upstream/{name}/` prefix. A host that is also the host of a configured
registry URL stays with that registry for unprefixed requests; the proxy logs a
warning at startup.

A host that is accepted on a prefix route gives up image paths of the form
`<host>/upstream/{name}/...` under a `_default` mirror: with `ghcr: ["ghcr.io"]`,
a pull of `ghcr.io/upstream/ghcr/owner/app` is answered with `owner/app` from
the `ghcr` upstream, because containerd sends the same request for it as a
per-registry mirror does. The same applies to the upstream's own host.
When the proxy uses plain HTTP (for example `localhost:8080`), pass
`--plain-http` to Helm OCI commands.

```yaml
upstream:

  # Named Alpine APK repositories, served at /apk/{name}/.
  apk:
    alpine: "https://dl-cdn.alpinelinux.org/alpine"
```

Alpine APK repositories are read-only. Requests to `/apk/{name}/…` mirror the
upstream layout, e.g. `/apk/alpine/v3.22/main/x86_64/APKINDEX.tar.gz`. Indexes
(v2 `APKINDEX.tar.gz`, v3 `Packages.adb`) and detached signatures are cached
with the metadata TTL and served byte-for-byte unchanged so apk signature
verification keeps working; `.apk` packages use the shared artifact cache.
When `upstream.apk` is empty, a single repository named `alpine` pointing at
the official mirror is available; configuring any entry replaces that default.
Earlier index versions can be kept and served by date; see
[Alpine APK snapshots](#alpine-apk-snapshots).

```yaml
upstream:

  # Named Arch Linux pacman mirrors, served at /arch/{name}/.
  arch:
    archlinux: "https://geo.mirror.pkgbuild.com"
```

Arch Linux repositories are read-only. Requests to `/arch/{name}/…` are passed
to the mirror unchanged, so both the Arch Linux layout
(`/arch/archlinux/core/os/x86_64/core.db`) and the Arch Linux ARM layout
(`/arch/archlinuxarm/aarch64/core/core.db`) work. Databases (`{repo}.db`,
`{repo}.files` and their `.tar.*` forms) are cached with the metadata TTL and
served byte-for-byte unchanged; a database's `.sig` is refreshed together with
the database. Packages and package signatures use the shared artifact cache.
When `upstream.arch` is empty, a single repository named `archlinux` pointing at
`https://geo.mirror.pkgbuild.com` is available; configuring any entry replaces
that default. Arch Linux ARM has no default: pick a regional HTTPS mirror, not
the `mirror.archlinuxarm.org` redirector.

```yaml
upstream:

  # Named FreeBSD pkg mirrors, served at /freebsd/{name}/.
  freebsd:
    freebsd: "https://pkg.freebsd.org"
```

FreeBSD pkg repositories are read-only. Requests to `/freebsd/{name}/…` are
passed to the mirror unchanged, e.g.
`/freebsd/freebsd/FreeBSD:14:amd64/quarterly/packagesite.pkg`, so ports and
pkgbase repositories and repositories built with poudriere work. Catalogues
(`meta`, `meta.conf`, `packagesite` and `data` as `.pkg`, `.txz` or `.tzst`)
are cached with the metadata TTL and served byte-for-byte unchanged, which
keeps their embedded signatures valid. Packages under `Hashed/` use the shared
artifact cache. Other package files (`.pkg`, `.txz`, `.tzst`), unhashed ones
and the bootstrap package under `Latest/`, can be rebuilt under the same name,
so they are passed through uncached after the [denylist](#version-denylist)
check on their `{name}-{version}`. Only cached artifacts are scanned, so while
a scanner covers the `freebsd` ecosystem these files are refused with
`403 Forbidden`: serve repositories built with `pkg repo --hash` (as the
official mirror is) and bootstrap pkg without the proxy. Everything else, such
as signatures and keys, is passed through uncached. When `upstream.freebsd` is empty, a single
repository named `freebsd` pointing at `https://pkg.freebsd.org` is available;
configuring any entry replaces that default.

### Terraform and OpenTofu providers and modules

```yaml
upstream:

  # Provider and module registries, by the hostname in source addresses.
  terraform:
    registry.terraform.io: "https://registry.terraform.io"
    registry.opentofu.org: "https://registry.opentofu.org"
```

`/terraform/providers/` serves the provider network mirror protocol, e.g.
`/terraform/providers/registry.terraform.io/hashicorp/aws/index.json`.
Terraform and OpenTofu only accept an `https:` mirror URL, so serve the proxy
over TLS. Only
hostnames listed here are fetched; others get a 404. The registry's service
discovery document, version lists and download documents use the metadata
cache (`metadata_ttl`, stale fallback), so enable `cache_metadata` to keep
`terraform init` working while the registry is down. Provider archives use the
shared artifact cache, as `pkg:terraform/{namespace}/{type}`, and are checked
against the registry's `shasum`. Namespace and type are lowercased. When
`upstream.terraform` is empty, the two registries above are mirrored;
configuring any entry replaces that default.

`/terraform/modules/{hostname}/` serves the module registry protocol for the
same registries, e.g.
`/terraform/modules/registry.terraform.io/terraform-aws-modules/vpc/aws/versions`.
Version lists and download locations go through the metadata cache too. A
download location such as `git::https://github.com/terraform-aws-modules/terraform-aws-vpc?ref=…`
names a Git repository; when an [`upstream.git`](#git-repositories) host
serves it and the git cache is configured, the location is rewritten to
`git::{base_url}/git/{name}/{repo}`, keeping the subdirectory and query, so
the module is cloned through the git cache. Other locations are passed on,
with a relative one resolved against the registry's URL. Unlike provider addresses, module addresses
are passed to the registry in the case the client gives them, as Terraform
keeps it.

### Alpine APK snapshots

```yaml
upstream:
  # Keep replaced APK indexes for 90 days.
  apk_snapshots: "90d"
```

Alpine mirrors only keep the current build of each package, so after an
upgrade `apk add curl=8.5.0-r0` fails because the index no longer lists that
build. With `upstream.apk_snapshots` set, the proxy keeps every version of an
index (and of a detached signature) it stores, and serves them under a dated
repository name:

```
http://localhost:8080/apk/alpine@2026-10-01/v3.22/main
```

`/apk/{name}@{YYYY-MM-DD}/…` returns the index that was current at the end of
that day (UTC). The kept files are the signed upstream bytes, so apk verifies
them as usual. A day before the first stored version of an index, or a day
that has not started yet, is `404`. Today's snapshot can still change until the
day ends. Packages under a snapshot path are the same as under the plain path:
they come from the artifact cache, or from upstream if not cached; a build the
upstream has dropped and the proxy never cached is `404`. A configured
repository whose name contains `@` takes precedence over a snapshot path.

Snapshots are recorded when an index is requested through the plain path, so
they only exist for repositories clients use. A version counts from the first
time the proxy served it, which can be up to `metadata_ttl` after upstream
published it. A version is deleted once it was replaced more than the
configured duration ago; the newest version of each index is always kept.
Durations take a `d` suffix; empty or `"0"` disables snapshots. Snapshots need
`cache_metadata`. Their files live under `_snapshots/` in storage and do not
count towards `storage.max_size`.

Turning snapshots off, or `cache_metadata` off, leaves the kept versions in
place. To remove them, first set a short duration such as `"1h"` and let the
hourly prune delete everything but the newest version of each index.

Snapshots keep indexes, not packages. A package listed by an old snapshot can
still be evicted by `storage.max_size` or [retention](#retention), and is then
only available while upstream still has it. Retention counts from a package's
last download, so a pinned build nobody installed for longer than the `alpine`
retention is evicted even while a snapshot lists it. Use package rules with
`"0"` for builds that must stay installable.

### Go checksum database

```yaml
upstream:

  # Named Go checksum databases, served at /go/sumdb/{name}/.
  go_sumdbs:
    sum.golang.org: "https://sum.golang.org"

  # Keep answering for a database from its cached tree, however old, when
  # the database cannot be reached. For networks where clients have no
  # route to the database of their own. Requires cache_metadata.
  go_sumdbs_offline: false
```

The `go` command asks `GOPROXY` for the checksum database before contacting it
directly. The proxy answers for every name listed here and fetches lookups and
tiles from the database's URL, not from `upstream.go`. Unknown names get 404,
so the `go` command falls back to contacting that database itself. When
`upstream.go_sumdbs` is empty, `sum.golang.org` is served; configuring any
entry replaces that default.

Once the proxy says it serves a database, the `go` command no longer contacts
that database directly. The proxy therefore only says so when it can fetch the
database's latest signed tree, or has a fresh one cached (fetched within
`metadata_ttl`). If it cannot, it answers 404 as for an unknown name, and
clients go to the database themselves, as they would without the proxy. The
check waits five seconds at most, and after a failed check the proxy waits a
minute before it tries the database again.

Set `upstream.go_sumdbs_offline: true` when clients have no route to the
database of their own. The proxy then keeps answering for it from the cached
tree for as long as the outage lasts and serves cached lookups and tiles.
That does not mean every cached module still verifies: the `go` command
checks each lookup against tiles of the signed tree that came with it, the
database attaches a different tree to almost every lookup, and a tile no
client fetched through the proxy before cannot be served during the outage.
Lookups for modules that were never cached fail as well. Builds whose
`go.sum` already lists every module do not ask the database at all and are
not affected. This requires `cache_metadata`.

With `cache_metadata` enabled, lookups, partial hash tiles and the latest
signed tree follow `metadata_ttl` and are served from cache when the database
is unreachable. Complete hash tiles never change and are not revalidated once
cached; a tile of the wrong size is refused and not stored. Data tiles are
always forwarded and never stored: the `go` command does not fetch them, only
mirrors and auditors do.
Without `cache_metadata` the requests are forwarded and nothing is stored.

A 404 from the database keeps its text, which the `go` command prints to
explain why a version is missing. With `cache_metadata` enabled the text is
cut at 4 KiB; without it the response is passed on unchanged.

If `upstream.go` points at a module proxy that serves the checksum database
itself, such as Athens, point the entry there instead, for example
`sum.golang.org: "https://athens.example/sumdb/sum.golang.org"`.

### Go vulnerability database

```yaml
upstream:

  # The Go vulnerability database, served at /go/vulndb.
  go_vulndb: "https://vuln.go.dev"
```

Point govulncheck at the proxy with its `-db` flag:

```bash
govulncheck -db https://proxy.example.com/go/vulndb ./...
```

The proxy passes on the files the
[database API](https://go.dev/security/vuln/database#api) defines:
`index/db.json`, `index/modules.json`, `index/vulns.json` and `ID/{id}.json`,
each also as `.json.gz`, which is what govulncheck fetches. Other paths get
404 without reaching the database. The files are stored and served
byte-for-byte: a `.json.gz` file is gzip data, not a response with
`Content-Encoding: gzip`.

With `cache_metadata` enabled, every file follows `metadata_ttl`, entries
included, since the database updates an entry when its `modified` date
changes. A response that is not JSON (after decompressing a `.json.gz` file)
is refused and not stored. When the database cannot be reached, cached files
are served however old, with a `Warning` header. Without `cache_metadata`
the requests are forwarded and nothing is stored.

On a network where clients cannot reach `vuln.go.dev`, only files someone
fetched through the proxy before an outage are available during it. To have
every entry cached, fetch the indexes and all entries through the proxy while
it is online, for example:

```bash
base=https://proxy.example.com/go/vulndb
for f in db modules vulns; do curl -sfo /dev/null "$base/index/$f.json.gz"; done
curl -sf "$base/index/vulns.json" | jq -r '.[].id' |
  xargs -I{} curl -sfo /dev/null "$base/ID/{}.json.gz"
```

### OSV vulnerability API

```yaml
upstream:

  # The OSV API, served at /osv/v1.
  osv: "https://api.osv.dev/v1"
```

The proxy serves the lookups of the [OSV API](https://google.github.io/osv.dev/api/)
at `/osv/v1`: `POST /query`, `POST /querybatch` and `GET /vulns/{id}`. Point
an OSV client's API base URL at `https://proxy.example.com/osv/v1`:

```bash
curl -d '{"package":{"ecosystem":"npm","name":"lodash"},"version":"4.17.20"}' \
  https://proxy.example.com/osv/v1/query
```

The enrichment API's vulnerability lookups (`/api/vulns/...` and the
vulnerabilities in `/api/package/...`) use the same handler in process, so
they reach `upstream.osv` through the proxy's upstream client
(`upstream.auth`, an egress proxy) and share its cache. They no longer go to
`api.osv.dev` directly.

With `cache_metadata` enabled, answers are kept for `metadata_ttl`, since OSV
sends no caching headers. A query's answer is stored under a hash of its
request body, compacted first so that whitespace doesn't matter; the same
query sent to `query` and `querybatch` is stored twice. Entries from
`/vulns/{id}` follow `metadata_ttl` too, as OSV updates an entry when its
`modified` date changes. An answer that is not a JSON object is refused and
not stored. When the API cannot be reached, stored answers are served however
old, with a `Warning` header. Without `cache_metadata` the requests are
forwarded and nothing is stored.

A query must be a JSON object of at most 1 MiB; IDs may contain letters,
digits, `-`, `_`, `.` and `:`. Anything else gets 400 or 404 without reaching
the API. OSV's own refusals, such as 400 for a query it doesn't accept or 404
for an unknown ID, are passed on with its status and body.

### Debian archives

```yaml
upstream:

  # The main APT archive, served at /debian/.
  debian: "http://deb.debian.org/debian"

  # Additional APT archives, served at /debian/{name}/.
  debian_repositories:
    security: "https://security.debian.org/debian-security"
```

A Debian release is served by more than one archive: security updates live on
a separate host from the main archive, so `upstream.debian` alone cannot serve
a complete suite set. Requests to `/debian/{name}/…` mirror the upstream
layout, e.g. `/debian/security/dists/trixie-security/InRelease`.

`upstream.debian_repositories` is additive. `/debian/pool/…` and
`/debian/dists/…` continue to address `upstream.debian` with unchanged cache
identities, so existing deployments and their warm caches are unaffected. A
repository name shadows the main archive's root path of the same name; `pool`
and `dists` are refused at config load for that reason, and other root paths
an archive may serve (`indices`, `project`, `doc`, `tools`) are not, so avoid
those names unless the shadowing is intended.

This field has no environment variable, as with the other named upstream maps.
`PROXY_UPSTREAM_DEBIAN` still sets `upstream.debian`.

### Git repositories

Git servers configured under `upstream.git` are served read-only at
`/git/{name}/{repo}` over Git's smart HTTP protocol, from bare repositories
cached on local disk:

```yaml
upstream:
  git:
    github: "https://github.com"
    wikimedia:
      url: "https://gerrit.wikimedia.org/r"
      repos: ["mediawiki/core", "mediawiki/extensions/**"]  # optional allowlist

git:
  cache_dir: /data/git   # local disk, used by this process only
  max_size: 50GB         # evict least recently used repositories past this
  max_repo_size: 5GB     # refuse a repository that grows past this
  refresh_wait: 5s       # then serve the cached copy if the upstream check is slow
  stale_max_age: 24h     # never serve a copy not checked for this long
  warm_max_idle: 30d     # keep checking repositories used within this
  offline: false         # serve what is cached without contacting any upstream
```

Clients reach the proxy through Git's `insteadOf` setting, which rewrites the
start of a URL before Git connects. After

```bash
git config --global url."http://localhost:8080/git/github/".insteadOf https://github.com/
```

`git clone https://github.com/git-pkgs/purl` fetches from
`http://localhost:8080/git/github/git-pkgs/purl`, while the clone's remote
stays `https://github.com/git-pkgs/purl`.

In CI, the same setting can come from environment variables instead of a
config file (Git 2.31 or newer), next to the variables that point package
managers at the proxy. Each `GIT_CONFIG_KEY_n` and `GIT_CONFIG_VALUE_n` pair is
one `git config` setting, and `GIT_CONFIG_COUNT` says how many pairs there are.
This sends both upstreams from the example above through the proxy:

```bash
export GIT_CONFIG_COUNT=2
export GIT_CONFIG_KEY_0=url.http://localhost:8080/git/github/.insteadOf
export GIT_CONFIG_VALUE_0=https://github.com/
export GIT_CONFIG_KEY_1=url.http://localhost:8080/git/wikimedia/.insteadOf
export GIT_CONFIG_VALUE_1=https://gerrit.wikimedia.org/r/
```

Every process the job starts inherits these variables, so the rewrite also
applies when a package manager runs `git` for a Git dependency, as pip,
Bundler, Composer, SwiftPM, and Go for modules it fetches directly do. Those
fetches are cached too. npm downloads GitHub dependencies as tarballs over
HTTPS where it can, without `git`, so the rewrite does not reach them.

`repos` patterns use `path.Match` syntax, where `*` does not cross a `/`; a
pattern ending in `/**` also matches every repository nested below its
prefix, so `mediawiki/**` matches `mediawiki/skins/Vector`. An upstream
without `repos` serves every repository on it, and a repository outside
`repos` answers 404. GitHub and Bitbucket ignore the case of repository
paths, so on `https://github.com` and `https://bitbucket.org`, with or
without a path below them, the URL and the patterns match whatever the case,
and every spelling of a repository shares one cached copy, kept under the
lowercased path. Where `git.cache_dir` tells cases apart, a copy an earlier
version cached under a mixed-case path is moved to the lowercased path at
startup, or removed when a copy is already there. When
`upstream.auth` has credentials for an upstream,
`repos` is required: everyone who can reach the proxy can read every
repository it serves, so list only those they may read. Per-client
permissions are not supported. `upstream.auth` matches credentials by URL, so
they are sent by every route to that host, not only `/git`. A `generic`
upstream at the same URL, such as the one the mise setup in the README uses,
checks `generic_paths` instead of `repos`, and needs them too; keep Git paths
like `{owner}/{repo}.git/info/refs` out of its patterns.

Every request for a repository's refs checks the upstream's branches and tags,
and fetches only when they changed, so a clone right after a push sees the new
commit. Requests that arrive while a check or fetch is running share it. Only
branches and tags are cached and served; other refs, such as Gerrit's
`refs/changes/*`, are left out, and protocol v2 lets the server filter them
before sending.

A commit a client asks for by object ID that is on no cached branch or tag,
such as a pull request head fetched by `actions/checkout`, is fetched from the
upstream when the client asks for it, and kept until a cached branch or tag
includes it or for 7 days. A commit the upstream could not provide, or could
not be reached for, is not asked for again for a minute, or for an hour when
it is larger than what `max_repo_size` leaves. This is off for upstreams that `upstream.auth` has
credentials for: GitHub serves a commit from any repository in a fork network
through any other, so a fetch by ID could reach repositories outside `repos`.
Any commit the cache holds can be fetched by ID, including one a force-push
left behind, as from the upstream.

If the upstream fails, or its check of branches and tags takes longer than
`refresh_wait`, a repository checked successfully within `stale_max_age` is
served from the cache while the refresh continues. Once the check finds new
commits, the request waits for their fetch, so a clone right after a push gets
them; if the fetch fails or stalls, the cached copy is served. A
`stale_max_age` of `0` never serves a copy the upstream has not just
confirmed. A repository the upstream reports missing (404), refuses (401, 403)
or redirects is not served from the cache, also to requests that skip the ref
listing and go straight to `git-upload-pack`, until a later check succeeds.
Redirects are never followed, so point the upstream at a repository's current
location. A `git-upload-pack` request checks the upstream only when the last
check refused the repository or the copy was last checked more than a minute
past `stale_max_age` ago, so a clone checks once, at its ref listing.

The proxy also checks cached repositories in the background, so a copy stays
servable through an outage even when nobody cloned it for a day. A repository
that a client used within `warm_max_idle` (default `30d`) is checked again
once half of `stale_max_age` has passed since its last successful check,
and fetched if its branches or tags moved. It is checked at the URL its last
successful check used, so a repository cached by an older version waits for
a client to refresh it once. After a failed check it waits a quarter of that
interval, at least 10 minutes, so a few retries fit before the copy goes
stale. Checks run one at a time and do not count as use, so they do not keep
a repository from expiring out of `warm_max_idle`. With the cache at
`max_size`, a background fetch makes room as any other fetch does, by
evicting the least recently used idle repositories, which can be ones used
more recently than the repository being checked. Repositories the upstream
refused, and those the configuration no longer serves, are skipped. `warm_max_idle: 0`, or a
`stale_max_age` under `20m` (which includes `0`), turns the background
checks off. They run in `proxy serve` only, each process for its own
`cache_dir`.

Every refresh, whether a request or the background checks started it, is
counted and timed in `proxy_git_refresh_duration_seconds`, by `trigger`
(`request` or `background`) and `result`: `unchanged` when the branches and
tags were as cached, `fetched`, `cloned` or `failed`. A request served the
cached copy without waiting for its refresh is counted in
`proxy_git_served_cached_total`, by `reason`: `slow` when the check took
longer than `refresh_wait`, `failed` when the refresh failed. The log gives a
clone's duration, and once a refresh that a request did not wait for
finishes, how long it took and what it did. Both metrics are also on
`/ui/analytics` and in the Git cache row of the bundled Grafana dashboard.

For a site cut off from its Git servers on purpose, or an outage that
outlasts `stale_max_age`, `offline: true` on an `upstream.git` entry serves
the repositories cached for it without contacting it; `git.offline: true`
does so for every entry. A clone or fetch gets branches and tags as last
fetched, however long ago that was, and the log says it was served offline
and when the copy was last checked; the git page in the UI marks the
repository offline. A repository not cached is refused at once (404), and a
commit the cache lacks is reported missing by Git. The background checks skip
offline upstreams, `proxy mirror` refuses their `pkg:git` PURLs, and a Git
LFS batch is answered from the cached objects alone, with the others reported
not found. `git.max_size` still evicts the repositories of an offline
upstream like any others, also at startup after the limit is lowered, and an
evicted one can't be cloned again until the upstream is back; leave enough
room, or no limit, for a cache that has to last offline. Turning it on or off
takes a restart.

The proxy runs `git` 2.31 or newer, which must be installed (the Docker image includes it).
The `git` processes never reach the network themselves: their fetches go
through a loopback endpoint in the proxy that forwards them with the same
upstream client as every other request, so the address checks
(`allow_loopback`, `allow_private_hosts`), `upstream.auth` and the access log
apply, and credentials are never passed to `git`.

`max_repo_size` defaults to 5GB, and `max_size` to no limit. `max_size` also
caps `max_repo_size`, since a repository larger than the whole cache would be
evicted as soon as no request was reading it. A clone or fetch that would
pass `max_repo_size` is stopped, and nothing of it is kept. A new repository
is then refused for an hour. When a refresh of one already cached does not
fit, it is served as it is and dropped once no request is reading it, so the
next request clones it again with only its branches and tags; if that is
still too large, it is refused for an hour. A commit fetched by ID that does
not fit is refused, and the repository kept.

`max_size` counts fetches in progress as well as cached repositories, so the
cache stays within it however many fetches run at once. As a fetch receives
data, the least recently used repositories are evicted to make room, never
one a request is reading; those are evicted once released if the cache is
still over. When evicting every idle repository would not make room, none is
evicted for the fetch, and it is stopped and nothing of it is kept, but the
repository is not refused: a clone answers 507, and a refresh serves the
cached copy, as when the upstream fails. The count is of bytes received, so
index files and garbage collection can take the cache a little past
`max_size` until the fetch ends and the repository is measured.
A transfer that receives nothing for 10 minutes is abandoned. Git's automatic
garbage collection runs as part of fetches, and files over 8MB are kept
without delta compression, so one large file does not take a fetch's memory.

With `git` 2.56 or newer, repositories are cached with reftable reference
storage, which writes a fetch's reference updates to one table rather than
a file per reference, so repositories with many branches clone and refresh
faster, most of all on network file systems. Repositories cached in the
files format are converted at startup; one that fails to convert is served
as it is. With an older `git`, repositories keep the files format.

Packs for clients are built by at most two `upload-pack` processes per CPU
the proxy may use, each with one delta-search thread and 64MB of delta
window, and further clones wait for one to finish; listing refs does not
wait. An `upload-pack` request is limited to 100MB, before and after gzip.

Repositories are kept under `{cache_dir}/{name}-{hash of the URL}/`, so
repointing an upstream starts a fresh cache, and the old URL's directory is
removed at startup, unless the upstream is offline (see
[Moving the cache to another site](#moving-the-cache-to-another-site)). Nothing else in `cache_dir` is touched, and the
directories of upstreams no longer configured are only logged, so remove
those yourself. The proxy locks `cache_dir` while it runs, through a
`.gitcache-lock` file in it, so a second process given the same directory,
such as another replica on a shared volume, fails to start; give each its own.
Repository directories are created with mode `0750`, subject to the process
umask, so under a umask such as `022` or `027` members of the proxy's group can
read cached repositories, including ones fetched with `upstream.auth`.

Each repository's directory is named by its path as requested. Where
`cache_dir` ignores case in file names, as on macOS and Windows by default,
paths that differ only in case (`acme/widgets` and `acme/WIDGETS`) share one
directory and are treated as one repository. Use a case-sensitive file system
for an upstream whose repositories differ only in case.

The web UI lists the cached repositories at `/ui/git`, linked as "Git" in the
navigation, 50 to a page. The search box keeps the repositories whose
upstream name or path contains the text, and the list sorts by name, size,
requests, or when a repository was last used or checked. Each row shows the
repository's upstream, clone URL, size, the newest commit of the
branch HEAD names (ID, subject and age), how many branches and tags it has,
when the upstream was last checked and a client last read it, how many
times clients read its refs (each clone, fetch and `git ls-remote` does),
and, while the last refresh failed, the kind of error (such as
`fetch_failed` or `too_large`). Builds of a repository pushed to the proxy as a
[`generic` package](#hosted-packages) named like it (`widgets` for
`acme/widgets`), each with the full ID of the commit it was built from as its
version, are counted on its row, with links to the package's page and to the
newest build. A repository the upstream refused shows no
commit, and one the `repos` allowlist no longer allows isn't listed, as `/git`
serves neither. Branches and commits are read with git, one repository at a
time and for at most two seconds per view, and kept until a fetch changes
the repository; the page says how many it hasn't read yet, and each reload
reads more. The request counts and errors are kept in memory and start over
when the proxy restarts. The page also shows `git.max_size` and
`git.max_repo_size`. Like the rest of the UI the page has no
authentication, so it shows everyone who can reach it the names, default
branches and newest commit subjects of repositories from upstreams with
credentials. `/git` lets the same people clone them, but where `/ui` and
`/git` sit behind different access rules, the page shows more than `/git`
does. The `proxy_git_cache_size_bytes` and
`proxy_git_cached_repositories` gauges report the git cache's size and
repository count, apart from the artifact gauges, as do the dashboard's Git
Cache tile and `git_cache` in `GET /stats`, and clones and fetches
count as cache hits or misses under `ecosystem="git"`.

Git LFS objects are cached in the artifact cache, so they use the configured
storage backend rather than `cache_dir` and count under `storage.max_size`.
Retention doesn't cover them. git-lfs finds the LFS
API under the rewritten remote, at `/git/{name}/{repo}.git/info/lfs`, with no
further configuration. A batch request is passed to the upstream, which
decides which objects the repository has, and each download is pointed at
the proxy. An object the cache doesn't have is fetched from the download URL
the batch returned, which the proxy keeps in memory until shortly before it
expires, or else from one a fresh batch request returns. That URL is often
on another host than the Git server, such as GitHub's or Hugging Face's
object storage; the proxy fetches from whatever host the upstream names,
with the usual address checks, and `upstream.auth` credentials only go to
the hosts they are configured for. A download that isn't the object's size
is cut off. If the object's content is already stored under another
repository, such as a fork, it is copied from there instead of downloaded,
once the upstream has confirmed this repository has it; the copy takes its
own space.

Large LFS objects may need longer timeouts. An object the proxy doesn't
have is sent to git-lfs as it is downloaded (see [Cache misses](#cache-misses)),
but the download must finish within `artifact_timeout` and the whole response
within `write_timeout`; both default to 5 minutes.
Download URLs are often signed; only the URL without its query is logged
and recorded with the object. An object is only cached once its content
matches its sha256 object ID. Objects are cached per repository, so one
repository's objects are never served for another. When the upstream can't
be reached or fails, a batch is answered with the objects cached for the
repository, and the others are reported as unavailable; a batch the upstream
refuses is refused. A cached object stays available after it is removed
upstream, until retention removes it or you delete it through the
[cache delete API](#cache-delete-api).

Pushing, LFS uploads and locking, and the dumb HTTP protocol are not
supported. The settings
under `git` can also be set with `PROXY_GIT_CACHE_DIR`, `PROXY_GIT_MAX_SIZE`,
`PROXY_GIT_MAX_REPO_SIZE`, `PROXY_GIT_REFRESH_WAIT`,
`PROXY_GIT_STALE_MAX_AGE`, `PROXY_GIT_WARM_MAX_IDLE` and `PROXY_GIT_OFFLINE`.

#### Moving the cache to another site

A `git.cache_dir` can be copied to a site with no route to the upstream, such
as an air-gapped network, and served there offline:

1. Stop the proxy whose `cache_dir` you copy, so no fetch writes to it
   during the copy.
2. Copy the directory with its modification times, for example with
   `rsync -a`, `cp -a` or `tar`. Each repository records its last check and
   last use as the modification times of the `proxy-checked` and
   `proxy-used` files in it, so `max_size` evicts in the same order on the
   new site.
3. On the new site, set `offline: true` on the `upstream.git` entry, or
   `git.offline: true`. Without it, a copy whose last check is older than
   `stale_max_age` is not served (502).

If the new site's `upstream.git` entry has the same name and URL as the one
the cache was filled through, that is all; the URL doesn't have to be
reachable there. Otherwise rename each copied upstream directory to the one
the new entry uses. `proxy git cache-dir <name> <url>` prints a directory's
name, with the URL as the configuration writes it:

```bash
$ proxy git cache-dir github https://github.com
github-996e1f71
$ proxy git cache-dir github https://git.internal.example/github
github-c2a896c8
$ mv /data/git/github-996e1f71 /data/git/github-c2a896c8
```

A cache filled through `https://github.com` or `https://bitbucket.org` holds
lowercased repository paths. An entry at another host keeps the case of the
clone URL, so after the rename it serves `acme/widgets` and returns 404 for
`Acme/Widgets`. To keep every spelling working, give the offline entry the
URL the cache was filled through instead (`https://github.com` here): the
copy is served from its existing directory, `Acme/Widgets` resolves to
`acme/widgets.git`, and the site needs no route to that host.

An offline upstream leaves a directory of its name at another URL in place at
startup and logs the name to rename it to (`rename_to`); with the upstream
online, the directory is removed as that of a repointed upstream. Each
repository also records the URL it was last checked at in a `proxy-url`
file, which the background checks use once the upstream is online again. When
the new URL is another one, delete those files
(`find /data/git/github-c2a896c8 -name proxy-url -delete`), so each repository
is checked at the new URL once a client fetches it.

The copy holds the repositories only. `upstream.auth` credentials are part of
the configuration, and Git LFS objects are in the artifact cache, not in
`cache_dir`, so an offline site answers LFS batches only for the objects its
own artifact cache holds.

### Maven repositories

```yaml
upstream:

  # The default repository, served at /maven/.
  maven: "https://repo1.maven.org/maven2"

  # Additional Maven repositories, served at /maven/{name}/.
  maven_repositories:
    grails: "https://repo.grails.org/grails/restricted"
```

Builds often need more than one Maven repository. Each entry in
`upstream.maven_repositories` is served at `/maven/{name}/` with the upstream's
layout, e.g. `/maven/grails/org/grails/grails-core/6.0.0/grails-core-6.0.0.pom`,
and is fetched from that upstream alone: unlike the default repository, a named
one doesn't fall back to the Gradle Plugin Portal. Files are cached per
repository, so the same coordinates in two repositories never share a cache
entry.

In every repository, a file the proxy would cache (an artifact, checksum or
signature) whose group directories contain a dot or colon
(`org.foo/bar/1.0/bar-1.0.jar`), or whose artifact contains a colon, is not in
the Maven layout and gets 404 without an upstream request. Its group would read
the same as `org/foo`'s. Other paths there, such as `maven-metadata.xml` or a
directory listing, are handled as anywhere else.

`upstream.maven_repositories` is additive. `/maven/…` keeps serving
`upstream.maven` with unchanged cache identities. A repository name is matched
before the default repository, so it hides every group ID whose first segment
is the same name there: a repository named `tools` would take
`/maven/tools/jackson/…` away from Maven Central. At config load the proxy
refuses names of two characters or less, common top-level domains such as `com`
and `io`, and every first segment of a group ID on Maven Central, the Gradle
Plugin Portal and Google's Maven repository (about 1,200 names, such as `javax`,
`junit`, `software` or `gradle`). Names are compared case-sensitively, as paths
are, and may only use letters, digits, `.`, `_` and `-`. Other repositories can
have group IDs the list doesn't know, so pick names that can't be the start of
a group ID, such as `grails` or `company-releases`.

A repository's files are cached under its name and a hash of its upstream URL,
so pointing a repository at a different URL stops serving what the old one
sent.

#### Maven routes

With one URL for every build (`<mirrorOf>*</mirrorOf>`), `upstream.maven_routes`
serves groups from a named repository and never from Maven Central or the Gradle
Plugin Portal:

```yaml
upstream:
  maven_repositories:
    internal: "https://packages.example.com/maven/releases"
  maven_routes:
    "com.example": internal
    "com.example.legacy": deny
```

- A key is a group ID prefix and matches whole segments: `com.example` covers
  `com.example` and `com.example.app`, not `com.examplex`. Group `com` with
  artifact `example` is covered too, since its path is the same. The longest
  prefix wins. A key may reach into the artifact ID but not further: a deeper
  key also matches versions, and on a client's path file names, which mirror
  jobs don't see.
- A value is a name in `upstream.maven_repositories`, or `deny`. `deny` answers
  404 without an upstream request.
- Every path under the prefix is routed: artifacts, checksums, signatures,
  `maven-metadata.xml` at artifact and group level, and directory listings.
  Paths are split on `/` and `.` to match, so `com.example/…` is decided as
  `com/example/…`. The path isn't rewritten: as without routes, an artifact
  under such a path gets 404, and other files are fetched as sent. With
  routes set, a path in any group that still holds `%` once decoded (double
  encoding), `\`, `;`, a `..` segment, or anything but printable ASCII
  (overlong UTF-8 such as `%c0%af`, look-alikes such as `／`) gets 404, and
  mirror jobs refuse such names and versions.
- A routed group is served by its repository alone. A miss gives 404, an
  upstream error or rejected credentials 502, with no fallback.
- `/maven/{name}/` for a routed group gives 404 unless `{name}` is the route's
  repository, so another named repository never sees the group either.
- Files and metadata come from the repository's cache entries. Entries cached
  from the default repository, or from a route's previous repository, are never
  served for a routed group.
- With cooldown enabled, a routed version's publish time comes from its
  repository. Times recorded in the default repository are not used.
- Mirror jobs fetch and list routed packages from their repository and refuse
  denied ones, matching `group:artifact` and the version as the path
  `group/artifact/version`, so a version such as `../../com/example/1.0` is
  refused as that path would be. A name with a second `:` is refused.
- With routes set, `deny` can't be a repository name, and no repository name
  may share leading segments with a route: `com` would hide `/maven/com/…` from
  route `com.example`, and `com.example.app` would hide
  `/maven/com.example.app/…`. `com.mirror` is fine. Empty segments don't count:
  `com..example` is `com.example`. No Maven upstream URL may lie under another
  (`…/repository` and `…/repository/releases`), since a request through the
  outer one could reach the inner one's routed groups. URLs are compared by
  scheme, host, port and cleaned path, so `:443`, `/./`, `//`, `..` and a
  trailing dot on the host don't hide it; an empty `upstream.maven` or
  `upstream.gradle_plugin_portal` counts as its default, and one that isn't an
  absolute URL is refused. The same URL twice is allowed.
- Package enrichment, in the API and behind the web UI's package pages, still
  looks names up on public registries.
- The proxy has no authentication of its own, so every client that can reach it
  can download routed artifacts. Use `upstream.auth` for the repository's
  credentials.
- Routes can only be set in the configuration file, not with environment
  variables.

In every Maven repository, `maven-metadata.xml` follows `metadata_ttl`, and
its `.md5`, `.sha1`, `.sha256` and `.sha512` files are computed from the
cached metadata rather than fetched, so they always match it. Other files are
cached for good, except SNAPSHOT files named with `SNAPSHOT` rather than a
build timestamp (`lib-1.0-SNAPSHOT.jar`, as JitPack and non-unique snapshot
repositories publish them), which each build replaces: those are fetched
again for every `GET`, through the denylist, cooldown, scanning and the
Plugin Portal fallback like any other file. The new copy replaces the cached
one once stored; while upstream can't be reached the cached copy is served,
and `HEAD` is answered from cache. Timestamped SNAPSHOT files
(`lib-1.0-20240101.120000-1.jar`) never change and are cached.

This field has no environment variable, as with the other named upstream maps.
`PROXY_UPSTREAM_MAVEN` still sets `upstream.maven`.

### Named repositories

```yaml
upstream:
  repositories:
    corp:
      cargo: "https://cargo.corp.example/index"
      cargo_download: "https://cargo.corp.example/crates"
      pypi: "https://pypi.corp.example"
      pypi_download: "https://files.corp.example"
```

Most ecosystems have one upstream URL, so a second registry can't be served
next to the default one. Each entry in `upstream.repositories` is served at
`/repo/{name}/`, with the ecosystems it configures under their usual paths
and fetched from its upstreams alone. For the `corp` repository above:

| Client | Path |
|--------|------|
| Cargo registry | `sparse+https://your-proxy.example/repo/corp/cargo/` |
| pip index | `https://your-proxy.example/repo/corp/pypi/simple/` |

An entry takes the keys `upstream` itself takes for an ecosystem. For the
ecosystems served at `/repo/{name}/` these are `cargo` with `cargo_download`,
and `pypi` with `pypi_download`; an entry sets both keys of an ecosystem,
since the defaults point at the public registry. Such an entry's name takes
only lowercase letters, digits, hyphens and underscores. `cargo_download`
serves crates at `{name}/{name}-{version}.crate`, as `static.crates.io` does.
An ecosystem the entry doesn't configure isn't served under its prefix, and
one `disabled_ecosystems` turns off is turned off there too.

`upstream.repositories` is the one shape for named upstreams. The ecosystems
that took a map of named upstreams before take an entry's key instead, and
keep serving it where they served the map's entries, under the same cache
keys:

```yaml
upstream:
  repositories:
    grails: { maven: "https://repo.grails.org/grails/restricted" }
    security: { debian: "https://security.debian.org/debian-security" }
    ghcr: { oci: "https://ghcr.io", oci_mirrors: ["ghcr.io"] }
    github:
      generic: "https://github.com"
      generic_paths: ["*/*/releases/**"]
      git: { url: "https://github.com", repos: ["git-pkgs/*"] }
```

| Key in an entry | Stands in for | Served at |
|-----------------|---------------|-----------|
| `apk` | `upstream.apk` | `/apk/{name}/` |
| `arch` | `upstream.arch` | `/arch/{name}/` |
| `debian` | `upstream.debian_repositories` | `/debian/{name}/` |
| `freebsd` | `upstream.freebsd` | `/freebsd/{name}/` |
| `generic`, `generic_artifacts`, `generic_paths` | `upstream.generic`, `upstream.generic_artifacts`, `upstream.generic_paths` | `/generic/{name}/` |
| `git` (a URL or the object `upstream.git` takes) | `upstream.git` | `/git/{name}/` |
| `helm` | `upstream.helm` | `/helm/{name}/` |
| `maven` | `upstream.maven_repositories` | `/maven/{name}/` |
| `oci`, `oci_mirrors` | `upstream.oci`, `upstream.oci_mirrors` | `/v2/upstream/{name}/` |

Each of these checks an entry's name by its own rules, as it did in its map:
a Maven name can't be the first segment of a group ID such as `org`, and a
Debian name can't be one of the archive's own directories. `maven_routes`
names the entries it routes to, which need a `maven` key. The old maps still
work. Setting the same name in a map and in `upstream.repositories` with
different values stops the proxy at startup. A map the proxy fills with a
default when it is empty, such as `upstream.apk`, counts entries from
`upstream.repositories` too, so an `apk` key replaces the default
`alpine` repository as an entry in `upstream.apk` does.

A repository's metadata and files are cached under its name and a hash of its
upstream URLs, so the same name and version in another registry never shares
a cache entry, and pointing a repository at different URLs stops serving
what the old ones sent. The default upstreams keep their cache identities.
The denylist applies by package URL in every repository. For cooldown, a
repository reads publish times from its own index every time rather than
from those stored per package version, which belong to the default upstream,
and versions it holds back are not listed on the package page.

[Cooldown profiles](#cooldown-profiles) apply to repositories too:
`/cooldown/3d/repo/corp/cargo/` serves the `corp` repository under the `3d`
policy. Credentials for a repository's upstreams go in `upstream.auth` like
any other (see [URL matching](#url-matching)).

`proxy mirror --repository corp` and a mirror API job with
`"repository": "corp"` mirror PyPI packages from the `corp` repository:
versions and their files are listed from its `pypi` upstream's JSON API,
and the files are cached as `/repo/corp/pypi/` serves them. Every package of such a run is mirrored from
the repository, so other ecosystems' packages fail, and a repository without
`pypi` is refused. Cargo packages and `mirror.refresh` don't take a
repository yet.

The upstreams page lists a repository's upstreams under their ecosystem, as
`upstream.repositories.corp.cargo` at `/repo/corp/cargo/`. Its files are
recorded under the same package versions as the default upstream's, so the
version page lists them in a group of their own, and browsing, comparing and
deleting a version's files take a `repository` parameter to reach them
(`/ui/package/cargo/demo/1.0.0/browse?repository=corp`). Without it they
work on the default upstream's files.

This field has no environment variable, as with the other named upstream maps.

## Authentication

Configure authentication for private upstream registries. The same authentication-aware client is used for metadata and artifact downloads, and credentials can reference environment variables using `${VAR_NAME}` syntax.

To rotate credentials for an existing `upstream.auth` URL, edit the bearer
token, basic username or password, or custom header value in the file. Run
`proxy reload` or send `SIGHUP` to each replica. New requests use the updated
credentials and a fresh OCI token cache. Changing an environment variable in
your shell leaves the running server's environment unchanged.

Adding or removing a URL scope requires a restart. The same applies to changing
the authentication type, custom header name or ECR region. Until then the
previous settings for those scopes remain active.

The `type` is `bearer`, `basic`, `header` or `ecr`; any other value fails the configuration check. An entry that ends up with nothing to send, such as a token whose `${VAR_NAME}` is unset, is still the match for its scope, so requests under it go out without credentials. The proxy logs a warning naming each such entry at startup, except an `ecr` entry: it gets its token from AWS when a request needs one, and a failed fetch is logged as an error then.

A redirect only gets an entry's credentials when the request it started from was given the same ones. A redirect from another upstream into a scope, or from one scope into another with different ones, goes out without them, so it can't reach past the routes `generic_paths` and a git upstream's `repos` allow. A redirect to a URL no entry covers is followed as before.

OCI registries that return a Bearer challenge from a `/v2/{repository}/…` endpoint are handled automatically. The proxy discovers the token realm from `WWW-Authenticate`, applies any configured credentials for the token URL, and reuses the token until shortly before it expires. The token is always requested for pull access to the repository being fetched (`repository:{repository}:pull`), whatever scope the challenge names. If the token URL redirects, the redirected request only carries credentials when the redirect target is configured with the same ones as the token URL, so a token URL that redirects to a token service with its own credentials needs those credentials configured for both.

A token fetched with credentials configured for the token URL is only fetched for, and sent to, a registry that is trusted with it: one on the same host and port as the token service, one configured with the same credentials as the token URL, or Docker Hub (`registry-1.docker.io` and `index.docker.io` with `auth.docker.io`) and GitLab.com (`registry.gitlab.com` with `gitlab.com`). Sharing a parent domain is not enough, so `team-a.jfrog.io` is not trusted with tokens from `team-b.jfrog.io`. Any other host that answers with a challenge naming that token service gets its 401 back, so it cannot obtain a token minted from your credentials. A redirect to a trusted registry only gets the token when the request the redirect started from is trusted with it too, so another upstream cannot redirect to the registry and have the response fetched with it. Tokens from a token service with no configured credentials are anonymous and are fetched for any registry, as before. If your registry and its token service are on different hosts, such as a self-hosted GitLab with its registry on its own hostname, configure the same credentials for both URLs:

```yaml
upstream:
  auth:
    "https://registry.gitlab.example.com":
      type: basic
      username: "deploy-token"
      password: "${GITLAB_DEPLOY_TOKEN}"
    "https://gitlab.example.com/jwt/auth":
      type: basic
      username: "deploy-token"
      password: "${GITLAB_DEPLOY_TOKEN}"
```

### Bearer Token

Used by npm, GitHub Package Registry, and many other registries:

```yaml
upstream:
  auth:
    "https://registry.npmjs.org":
      type: bearer
      token: "${NPM_TOKEN}"
    "https://npm.pkg.github.com":
      type: bearer
      token: "${GITHUB_TOKEN}"
```

### Basic Authentication

Used by PyPI, Artifactory, and others:

```yaml
upstream:
  auth:
    "https://pypi.org":
      type: basic
      username: "__token__"
      password: "${PYPI_TOKEN}"
    "https://artifactory.mycompany.com":
      type: basic
      username: "deploy"
      password: "${ARTIFACTORY_PASSWORD}"
```

### Custom Header

For registries that use non-standard authentication headers:

```yaml
upstream:
  auth:
    "https://maven.mycompany.com":
      type: header
      header_name: "X-Auth-Token"
      header_value: "${MAVEN_TOKEN}"
```

### AWS ECR

Private ECR registries issue authorization tokens that expire after 12 hours. The `ecr` auth type calls `ecr:GetAuthorizationToken` on demand, caches the result, and refreshes it shortly before expiry, so no static credential appears in the config file:

```yaml
upstream:
  oci:
    ecr: "https://123456789012.dkr.ecr.eu-west-1.amazonaws.com"
  auth:
    "https://123456789012.dkr.ecr.eu-west-1.amazonaws.com":
      type: ecr
```

AWS credentials are resolved by the SDK's default chain, which covers EKS IAM Roles for Service Accounts (IRSA), EC2/ECS instance profiles, `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` environment variables, and `~/.aws/credentials`. The IAM identity needs the `ecr:GetAuthorizationToken` action plus the usual `ecr:BatchGetImage` / `ecr:GetDownloadUrlForLayer` permissions on the target repositories. The region is inferred from private ECR IPv4, dual-stack, and FIPS hostnames. For other endpoint formats, set `region` explicitly or configure a default region for the SDK.

ECR Public (`public.ecr.aws`) takes the same `type: ecr`. Its token comes from `ecr-public:GetAuthorizationToken`, which also needs `sts:GetServiceBearerToken`, and is always fetched in `us-east-1`, so `region` is ignored. Pulls from ECR Public work without credentials too; an authenticated token raises the pull rate limit. If no token can be fetched, the proxy pulls anonymously.

```yaml
upstream:
  oci:
    ecr-public: "https://public.ecr.aws"
  auth:
    "https://public.ecr.aws":
      type: ecr
```

### URL Matching

Auth keys must be absolute URLs. Matching compares the scheme, host, effective port, and path-segment prefix, preventing credentials for `registry.example.com` from being sent to a lookalike host such as `registry.example.com.evil.test`. The longest matching scope wins, so you can configure different credentials for different paths:

```yaml
upstream:
  auth:
    # All requests to this registry
    "https://registry.mycompany.com":
      type: bearer
      token: "${REGISTRY_TOKEN}"
    # Override for a specific scope
    "https://registry.mycompany.com/@private":
      type: bearer
      token: "${PRIVATE_TOKEN}"
```

## Gradle Build Cache

The `/gradle` endpoint supports optional safeguards for upload control and cache retention.

```yaml
gradle:
  build_cache:
    read_only: true
    max_upload_size: "100MB"
    max_age: "168h"
    max_size: "20GB"
    sweep_interval: "10m"
```

| Config | Environment | Description |
|--------|-------------|-------------|
| `gradle.build_cache.read_only` | `PROXY_GRADLE_BUILD_CACHE_READ_ONLY` | Reject PUT uploads and serve GET/HEAD only (default `true`; the variable takes `true`/`false` or `1`/`0`, any other value keeps uploads off and logs a warning) |
| `gradle.build_cache.max_upload_size` | `PROXY_GRADLE_BUILD_CACHE_MAX_UPLOAD_SIZE` | Maximum accepted PUT body size (must be > 0) |
| `gradle.build_cache.max_age` | `PROXY_GRADLE_BUILD_CACHE_MAX_AGE` | Delete entries older than this duration (default `168h`, also accepts days such as `7d`; set `0` to disable) |
| `gradle.build_cache.max_size` | `PROXY_GRADLE_BUILD_CACHE_MAX_SIZE` | Total size cap for `_gradle/http-build-cache`, deleting oldest first (`0` disables) |
| `gradle.build_cache.sweep_interval` | `PROXY_GRADLE_BUILD_CACHE_SWEEP_INTERVAL` | Frequency for background eviction sweeps |

Uploads are off by default, so a client that can reach the proxy cannot overwrite cache entries that end up in other people's builds. Set `read_only: false` (or `PROXY_GRADLE_BUILD_CACHE_READ_ONLY=false`) on the instance your CI jobs upload to, and let only CI push (`isPush = System.getenv("CI") != null`). Before this default changed, uploads were accepted without configuration; setups that upload need the setting now.

`max_age` and `max_size` are independent and can be combined. When both are set, age-based eviction runs first, then size-based eviction trims remaining entries oldest-first.

## Cooldown profiles

Set `cooldown.profiles` to offer several policies from one instance. Clients select a profile through their package manager's registry URL:

```yaml
cooldown:
  default: "0"
  profiles:
    3d:
      default: "3d"
    7d:
      default: "7d"
      packages:
        "pkg:npm/@example/tool": "0"
```

For the `3d` profile, use these paths after your proxy's base URL:

| Client | Path |
|--------|------|
| npm registry | `/cooldown/3d/npm/` |
| Go `GOPROXY` | `/cooldown/3d/go` |
| Cargo registry | `sparse+https://your-proxy.example/cooldown/3d/cargo/` |
| Bundler RubyGems mirror | `/cooldown/3d/gem` |

The prefix works with all package protocol routes. Cooldown has an effect only for [registries with cooldown support](../README.md#supported-registries). Each profile defines its own `default`, `ecosystems`, `packages` and `package_patterns`; it does not inherit the global cooldown overrides. [`cooldown.exempt`](#cooldown) applies to every profile and can't be set in one. Existing unprefixed URLs, the UI, APIs and background mirror jobs use the global policy.

Profile names contain lowercase letters, digits, hyphens and underscores, and start with a letter or digit. Profiles must be configured before startup; an unknown profile returns 404. Nested profiles are rejected. Profile paths expose package protocols only, so `/cooldown/3d/ui/` and `/cooldown/3d/api/` return 404.

Database records, artifacts and upstream metadata are shared. Generated download URLs retain the profile prefix, and filtered metadata and its validators are separated by profile. Because npm packuments are shared too, cooldown in the global policy or in any profile makes every URL fetch and serve full packuments, as `upstream.npm_full_metadata` does. Changing a registry URL does not rewrite artifact URLs already recorded in a lockfile; regenerate those URLs if the selected policy must cover the whole installation.

## Cooldown

The cooldown feature hides package versions published too recently, giving the community time to spot malicious releases before they reach your projects. When a version is within its cooldown period, it's stripped from metadata responses so package managers won't install it.

```yaml
cooldown:
  default: "3d"
  ecosystems:
    npm: "7d"
    cargo: "0"
  packages:
    "pkg:npm/lodash": "0"
    "pkg:npm/@babel/core": "14d"
  package_patterns:
    "pkg:npm/@example/*": "0"
  exempt:
    - "pkg:npm/lodash@4.17.22"
    - purl: "pkg:pypi/requests@2.32.4"
      reason: "CVE-2026-xxxx"
```

| Config | Environment | Description |
|--------|-------------|-------------|
| `cooldown.default` | `PROXY_COOLDOWN_DEFAULT` | Global default cooldown |
| `cooldown.ecosystems` | - | Per-ecosystem overrides |
| `cooldown.packages` | - | Per-package overrides (keyed by PURL) |
| `cooldown.package_patterns` | - | Per-package glob overrides (keyed by PURL glob) |
| `cooldown.exempt` | - | Exact versions cooldown lets through whatever their age |

Durations support days (`7d`), hours (`48h`), and minutes (`30m`). Set to `0` to disable. Other units such as weeks (`1w`) are not supported. Invalid durations are rejected at startup, wherever they appear.

Package PURL keys are normalized to canonical form before matching, so `pkg:npm/@babel/core` and `pkg:npm/%40babel/core` are equivalent, as are `pkg:pypi/Django` and `pkg:pypi/django`. If both forms configure the same package, the canonical entry wins.

Go module names in exact cooldown overrides are matched case-insensitively. If both lowercase and mixed-case keys are configured, the lowercase entry wins. Go package patterns match lowercase module names.

`package_patterns` matches canonical, versionless PURLs using `*` for zero or more characters and `?` for one character. Neither wildcard crosses `/` separators. Character classes (`[...]`) and backslash escapes are rejected at startup. For example, `"pkg:npm/@example/*"` matches packages under the `@example` npm scope. Patterns accept `@` as an alias for `%40`; other characters must use their canonical PURL form. In a `pkg:pypi/` pattern a run of `-`, `_` and `.` in the name folds to one `-`, so `pkg:pypi/zope.*` matches `pkg:pypi/zope-interface`. Equivalent patterns with different durations are rejected at startup. Equal durations, such as `1d` and `24h`, are accepted.

Exact `packages` entries take precedence over patterns. When several patterns match, longer patterns win after excluding `*` and `?` from the length. Ties use lexical order of the normalized patterns.

Resolution order: exact package override, then package pattern, then ecosystem override, then global default. This lets you set a conservative default while exempting trusted package families. Overrides apply to every version of a package, so a key with a version, such as `pkg:npm/lodash@4.17.22`, is rejected at startup; list single versions under `exempt`.

`exempt` lists single versions that cooldown lets through whatever their age, such as a release that fixes a vulnerability, so every client gets it at once without a change on their side. Entries take the same form as [denylist](#version-denylist) entries: a versioned PURL, or an object with `purl` and an optional `reason`, which is only for the operator. Names are canonicalized and versions match exactly, as for the denylist, but an entry can't give a `vers` range. A conda entry can't name a channel, as a qualifier or as the namespace, since cooldown treats a conda package alike in every channel. NuGet versions match without build metadata (`1.0.0+build` is `1.0.0`), as NuGet compares them, in the denylist too. Invalid entries prevent startup. An exempt version is listed in metadata and its downloads are served; a download of one doesn't look up its publish time. Ecosystems that check versions from the newest back to the first old enough (Go, Maven, Chef and Swift) step over an exempt version and keep checking the ones below it. Only cooldown is lifted: a version on the denylist is not exempt, so it stays withheld by cooldown as well as blocked, also where a path doesn't check the denylist, such as a Swift manifest. `exempt` is set at the top level only and applies to every [cooldown profile](#cooldown-profiles) too. A `SIGHUP` applies a changed list without a restart, as for the [denylist](#version-denylist). An entry is no longer needed once its version is out of cooldown, and can then be removed.

The web UI's dashboard shows the default and the ecosystem overrides, and how many package overrides and patterns there are; their names aren't shown, since the UI has no authentication. A package's page shows the cooldown that applies to it and which kind of rule it comes from; it shows none for ecosystems without cooldown support, and the dashboard marks an ecosystem override for one as not supported. The version list marks versions held back with when they become available, and leaves out versions the proxy only saw in metadata once they're out of cooldown. When a metadata filter holds a version back, the proxy stores its publish time, so the version is listed even if nobody tried to download it, and a package with no downloads yet gets a page too. Conda and Helm don't record these versions: a conda build has a time of its own, and Helm charts are stored per repository. Neither do a Maven named repository, routed Maven groups and routed npm and Composer packages, whose publish times are kept apart from the default registry's, nor a Go module with capitals in its path, whose times are stored under the escaped path. `/api/package/{ecosystem}/{name}` returns the package's `cooldown` in the configuration's syntax, and a held-back version has `available_at`.

Currently supported for npm, PyPI, pub.dev, Composer, Cargo, NuGet, Conda, RubyGems, Hex, Go, Maven, Helm, Chef and Swift. Most of these ecosystems include publish timestamps in their metadata; Go, Maven, Chef and Swift are described below.

Go has no publish time. The module proxy's `.info` gives the commit time of the revision a version points at, so a version tagged on an old commit counts as old. The proxy reads each listed version's `.info` once, stores the time, and leaves versions in cooldown out of `@v/list` and `@latest`. When upstream's `@latest` is in cooldown, it serves the newest release out of cooldown instead. Requests for a version in cooldown, including its `.info`, `.mod` and `.zip`, and a branch or commit query that resolves to one, get 403 rather than 404, because the go command moves on to the next `GOPROXY` entry, such as `direct`, after a 404. If a version's `.info` can't be fetched, the list or download fails with 502 instead of letting the version through.

Maven metadata has no publish time per version. The proxy uses the `Last-Modified` header of each version's `.pom`, which on Maven Central is the time the version was deployed. It reads the header once per version and stores the time, for each repository under `upstream.maven_repositories` separately: from the response when the `.pom` or Gradle `.module` itself is downloaded, which clients do before a version's other files, and otherwise with a `HEAD` request. The proxy sends that time as `Last-Modified` on the version's `.pom` and `.module`, with or without cooldown. A `.pom` or `.module` refused this way is still cached, so it counts toward `max_size` before the version leaves cooldown. To keep requests to the upstream down, it only checks versions that can still be in cooldown: none when the metadata's `<lastUpdated>` is older than the cooldown, and otherwise the versions from the end of the list back to the first one that is old enough. Versions in cooldown are left out of `maven-metadata.xml`, `<latest>` and `<release>` are set to the last versions left, and the metadata's `.md5`, `.sha1`, `.sha256` and `.sha512` files are computed from what is served, as they are without cooldown. Requests for any file of a version in cooldown get 403, as for a version on the denylist. If a `.pom` can't be checked, the metadata or download fails with 502 instead of letting the version through, or with 503 and `Retry-After` when the upstream rate-limits the proxy; a version without a `.pom` is let through.

Maven caveats:

- A Nexus or Artifactory upstream may report when it cached the `.pom` rather than when it was published, so a version can stay in cooldown longer than it should.
- On Google's Maven Central mirror, `Last-Modified` is when the file reached the mirror's bucket, a few hours after it was published, so versions stay in cooldown a little longer. The upload time is in `x-goog-meta-last-modified`, which the proxy does not read. It is missing for files from the mirror's 2019 bulk import.
- Maven Central lists versions in version order, not in the order they were published. A patch to an older release line published after a newer release that is out of cooldown stays listed while it is in cooldown, but its files are still refused.
- SNAPSHOT versions are not held back.

nuget.org reports 1900-01-01 as the publish time of an unlisted version. For a download of one, the proxy reads the time the version was created from its catalog entry instead, so unlisting a new release does not end its cooldown. Unlisted versions stay in the version lists the proxy serves, and one whose registration has no catalog entry on the upstream is let through.

Chef Supermarket has the time a cookbook version was published only in the version's document, `/api/v1/cookbooks/{name}/versions/{version}`. The proxy reads its `published_at` once per version and stores it; with `upstream.chef` pointing anywhere but the public Supermarket, the times are stored for that upstream, so changing it doesn't reuse another upstream's times, and held-back versions aren't listed on the package page. A cookbook's document has one `updated_at`, set when a version is published, so when that is older than the cooldown none of its versions is looked up; otherwise they are, from the highest version down to the first one that is old enough. Versions in cooldown are left out of the cookbook's document, `latest_version` names the newest version left (or is `null`), and the version's document and download get 403. A version without `published_at` is let through. If a version's document can't be fetched, the request fails with 502, or with 503 and `Retry-After` while the upstream rate-limits the proxy; a download already cached is still served.

`/universe`, which Berkshelf and Policyfiles resolve from, lists every version of every cookbook without times. The cookbooks that can have a version in cooldown are those updated within the longest cooldown that can apply to Chef (the `chef` ecosystem's or the default, and any set for a `pkg:chef/` package or pattern), so to filter it the proxy reads Supermarket's recently updated listing (`/api/v1/cookbooks?order=recently_updated`) from the newest cookbook down to the first one updated before that, reads those cookbooks' documents, and leaves out the versions in cooldown the universe lists for them. Both are read from the upstream each time the universe is filtered rather than from the metadata cache, whose copies can be older than the universe; the filtered universe is kept until the first version it held back leaves cooldown (see [rewritten metadata cache](#rewritten-metadata-cache)). The listing has deprecated cookbooks after all the others, so it is read that way in each part: the proxy finds where the deprecated cookbooks start with a binary search and reads on from there. The listing is read 100 cookbooks at a time, for at most 10 pages; when more cookbooks than that were updated within the longest cooldown, or any of it can't be read, the universe fails with 502 rather than letting versions through. A cooldown set only for other ecosystems leaves the universe as it is, and nothing is read to filter it. Since versions are checked from the highest down, a patch to an older release line published after a newer version that is out of cooldown stays listed, as for Maven, but its document and download are refused.

Swift uses the `publishedAt` of each release's metadata (`GET /{scope}/{name}/{version}`), the time the registry recorded the release. The specification makes it optional, and the default upstream, `tuist.dev`, doesn't send it, so cooldown only has an effect with an upstream that does; a release without it is let through. The publisher's `metadata.originalPublicationTime` is not used. The release list has no times, so the proxy reads them from the highest version down to the first stable release that is old enough, or the first release without `publishedAt`, and stores each time it reads. A prerelease that is old enough doesn't end the walk, so an old `3.0.0-alpha.1` doesn't hide a new `2.5.1` from it. Releases in cooldown are left out of the list, as is a `latest-version` link to one, and requests for their metadata, `Package.swift` and source archive get 403. As for Maven, a patch to an older release line published after a newer release that is out of cooldown stays listed, but is refused. If a release's metadata can't be fetched, the list or request fails with 502 instead of letting it through. Swift cooldown rules name the registry scope and package, `pkg:swift/apple/swift-nio`; case doesn't matter, and package patterns match lowercase names.

Helm uses each release's `created` time from the repository's `index.yaml`. Releases in cooldown are left out of the index the proxy serves, and their archives aren't served; a release without `created` is let through. Charts pulled over OCI have no publish time and aren't held back.

Cargo, RubyGems, Hex, pub.dev, Conda and Helm check artifact downloads against cooldown, including files cached before the policy changed. When a publish-time lookup fails, an already-cached file is still served; an uncached download fails with 502, or 503 with `Retry-After` when the rate-limit gate holds the request. Metadata cached within `metadata_ttl`, or served stale, can predate a release; a download of a version (or, for Conda, a file, and for Helm, a chart digest and filename) it doesn't list fetches it again, as for npm and PyPI, and is decided on what the upstream lists now. If it can't be fetched, the lookup has failed. Conda checks timestamps per file because builds of one version can have different publish times. As in conda, a repodata `timestamp` is read as milliseconds when it is above 253402300799 (the end of year 9999 in seconds) and as seconds otherwise, since some older entries use seconds.

Conda repodata and Helm indexes are parsed once per cached document for download checks. With `cache_metadata` off, the parsed index is kept for one minute, including the fetch, so an install can reuse it across files. When `cache_metadata` is on and `metadata_ttl` is above zero, Conda repodata of any size is read from the stored copy, and streamed from the upstream when it can't be stored. A `metadata_ttl` of 0 streams repodata whose compressed copy exceeds `metadata_max_size`. The metadata filter's decompressed size bound applies to both.

RubyGems, Hex and PyPI keep their publish times outside the metadata clients read: the RubyGems versions API, the Hex HTTP API (`upstream.hex_api`) and the PyPI JSON API. The proxy fetches them alongside each compact index, package or simple page it filters, and for PyPI downloads. Cooldown fails closed: when it applies to a package and those times can't be fetched or parsed, or the metadata can't be rewritten, the request fails with 502, or with 503 and `Retry-After` while the upstream is rate limiting the proxy, instead of serving the metadata unfiltered. The same goes for npm, Composer and pub.dev metadata that can't be rewritten, and for npm tarball downloads whose publish time can't be read. A PyPI file or npm tarball that is already cached is still served when its publish time can't be read; only a download that would have to be fetched fails. A PyPI release's time is the upload time of its newest file. The proxy stores it when a download looks it up, and serves files of that release that are already cached against the stored time without reading the JSON API again. A file that isn't cached yet is always looked up, since it may have been added to the release since, and the newer time is stored. A JSON API document cached before the release doesn't list it, and is fetched again. Packages exempted with a duration of `0` are served as before and don't need the times. A PyPI package the JSON API returns 404 for has no times to go by and is served unfiltered.

For RubyGems and Hex, both documents go through the metadata cache. With [`cache_metadata`](#metadata-caching) they are served from it within `metadata_ttl` without asking the upstream, revalidated with their ETags after it, and filtered from the last cached copies, marked stale, while the upstream is down; without it they are still fetched once for concurrent requests. Each document has its own TTL, so the compact index or Hex package can be newer than the cached times and list a version they don't have. The times are then fetched again before filtering, and if that fails, such versions are left out until the times can be read. The filtered index or package carries an ETag of its own, so Bundler and Mix revalidate it with `304 Not Modified`. Publish times are compared with the current time on each request, and the filtered result is kept until the first version it held back leaves cooldown (see [rewritten metadata cache](#rewritten-metadata-cache)); a newly published version shows up within `metadata_ttl`, as with other cached metadata. Upstream errors are answered as for other cached metadata (404, or 502) rather than relayed.

With cooldown on, the proxy asks npm for full packuments, since the abbreviated ones it uses otherwise carry no publish times. Abbreviated packuments cached before cooldown was turned on are fetched again in full rather than served, including as a stale copy when the upstream is down. When `latest` is in cooldown, the packument tags the highest version out of cooldown that is no newer than it instead: one of its major and stability, else a prerelease of its major, else one of its stability on a lower major, so a stable `latest` moves to a prerelease only when no stable version of its major is left, and never past a version the denylist blocks. A backport published after `latest` is in cooldown too and is not chosen, unless upstream gives no publish time for it. This follows pnpm's `minimumReleaseAge`, except that pnpm also prefers a version that isn't deprecated. npm's `min-release-age` picks the same version whenever `latest` names the highest release and a stable version of its major is left; otherwise npm takes the highest stable version below it, not a prerelease. `latest` is removed when no such version is left; other tags that name a version in cooldown are removed, as for the denylist, and `npm dist-tag ls` shows the same tags. With or without cooldown, a tarball request for a version the cached packument doesn't list yet refreshes the packument before choosing the URL, integrity and cooldown, with concurrent refreshes coalesced. Without cooldown, refresh attempts are limited to once a minute per package in each proxy process. If the version is still absent, the usual tarball URL fallback and cooldown behaviour are unchanged. Under cooldown, each non-concurrent missing-version request checks upstream again, without retaining successes or failures for the limiter window. A failed refresh blocks the download, and the next request can retry.

In pub.dev package metadata, when `latest` is in cooldown it names the newest stable version out of cooldown instead, or the newest prerelease when no stable version is left, and it is left out when every version is in cooldown.

Conda cooldown covers `repodata.json`, `current_repodata.json`, `repodata_from_packages.json` and sharded repodata (CEP 16). Other forms of the repodata, such as `repodata.json.zst`, `repodata.json.bz2` and `repodata.jlap` patches, would list versions still in cooldown, so with cooldown on they are answered 404 and conda and mamba fall back to `repodata.json`. With `cache_metadata`, `repodata.json` is read through the metadata cache as it is without cooldown: within `metadata_ttl` the stored copy is filtered as it is read from storage, after it the upstream is asked with its ETag, and while the upstream is down the stale copy is filtered. Once a document has been filtered, the proxy remembers the ETag of the result until the first entry it left out leaves cooldown, so a client revalidating with `If-None-Match` gets `304 Not Modified` without the document being filtered or sent again. The first response for each document has no ETag, as it is sent while it is filtered. Without `cache_metadata`, `repodata.json` is fetched and filtered on every request. Clients cache shards by the hash in the shard index, so with cooldown on the proxy serves a rewritten index whose shard hashes change every hour and filters each shard as it is fetched. Versions leaving cooldown show up within the hour, and clients fetch the shards they need again once an hour. If a channel's shard index points packages or shards somewhere the proxy doesn't route, the proxy answers 404 for it and clients fall back to `repodata.json`.

Hex cooldown requires `HEX_UNSAFE_REGISTRY=1` because filtering releases re-encodes the protobuf payload without the original signature, unless the proxy [signs the registry itself](#hex-registry-signing). The proxy preserves the package name and repository fields, so origin verification can stay enabled. `HEX_NO_VERIFY_REPO_ORIGIN` controls origin verification and does not disable signature verification. Without a cooldown, leave signature verification enabled too. Hex registry files go out without a `Content-Encoding`, as repo.hex.pm serves them: Hex v2.8.0 and later decode a body labelled gzip-encoded and then find no gzip data in the file, which they report as `untrusted_signature`, also with `HEX_UNSAFE_REGISTRY=1`.

## Hex registry signing

Hex verifies registry files with a chain of keys ([registry signing keys](https://github.com/hexpm/specifications/blob/main/registry-signing-keys.md), Hex v2.8.0 and hex_core v0.22.0): root keys configured in the client sign the intermediate key list (`keys/intermediate`), its intermediate keys sign the signing key list (`keys/signing`), and the signing keys it lists sign `names`, `versions` and `packages/NAME`. Freshness keys, also in the signing key list, sign the `x-hex-freshness` header that shows a response is current. Upstream signatures can't cover a file the proxy filtered, so with `hex.signing` the proxy becomes a repository with root keys of its own:

```yaml
hex:
  signing:
    root_keys:
      - private_key_file: /secrets/hex-root.pem
```

Clients are configured with the root public key and keep signature verification on:

```bash
openssl ec -in hex-root.pem -pubout -out hex-root.pub.pem
mix hex.repo set hexpm --url https://proxy.example.com/hex --root-key hex-root.pub.pem
```

Keys are ECDSA P-256 or P-384 private keys in PEM, SEC 1 or PKCS #8 (`openssl ecparam -name prime256v1 -genkey -noout -out hex-root.pem`). With signing on, the proxy:

- verifies every `names`, `versions` and `packages/NAME` file it reads from `upstream.hex` with the upstream's key lists, which it checks against the upstream's root keys: the hex.pm root keys, with a threshold of two, unless `upstream_root_keys` and `upstream_root_threshold` name others. It checks the key lists again every hour, and when a file doesn't verify, as clients do after a signing key was added, at most once a minute. A file that doesn't verify, or key lists that don't, are answered with 502.
- signs every one of those files with its own signing keys, filtered by cooldown or not, and serves its own `keys/intermediate` and `keys/signing`. Signatures are deterministic (RFC 6979), so replicas with the same keys serve the same bytes and ETags.
- adds its own `x-hex-freshness` header to every `200` and `304` for those files, expiring 23 to 24 hours later.
- leaves the releases in cooldown out of `versions`, and the packages whose every release is in cooldown out of `names` and `versions`. Only a package updated within the longest cooldown can have one, so the proxy reads the Hex API's package listing sorted by `updated_at` (`upstream.hex_api`) down to the first package updated before that, at most 100 pages of 100. On hex.pm, where about 145 packages are updated a day, that covers a longest cooldown of about 69 days; with a longer one, `names` and `versions` fail with 502. The listing is read fresh, as a cached page older than `versions` could miss its newest releases, and its first page is read again at the end, since a package updated during the read moves there. One read serves `names` and `versions` for a minute, but only files the proxy first saw before it started. The filtered file is kept in the rewrite cache until a release it leaves out comes out of cooldown, or `versions` changes upstream.

Tarballs keep their upstream bytes and checksums. The `retired` and `with_advisories` indexes in `versions` are moved to the versions that are kept.

| Key | Signs | Default |
|---|---|---|
| `root_keys` | The intermediate key list | Required |
| `intermediate_keys` | The signing key list | The root keys |
| `signing_keys` | The registry files | The intermediate keys |
| `freshness_keys` | The `x-hex-freshness` header | The signing keys |

Each key has `private_key_file`, and a `status` of `active` (the default), `retiring` (root keys only, with an optional `retires_at` in RFC 3339 that clients show in their warning; the proxy signs with the key until its status changes) or `revoked`. A revoked key needs only `public_key_file`, and stays in its list so that clients stop trusting it. A revoked intermediate key also needs `revoked_at`, when it was revoked (RFC 3339). Each tier has at most 16 usable keys. Every usable key of a tier signs. `disable_freshness: true` leaves the freshness keys out of the signing key list, which turns the freshness check off in clients.

The intermediate key list is signed again every 180 days and is valid for 365, the signing key list every 7 days and valid for 30, both at fixed times, so replicas agree. A list's version comes from that period and from `generation` (0 to 65535). Clients reject two lists with the same version and different contents, so **raise `generation` with every change of keys or statuses**, on all replicas at once. To replace a signing key without clients noticing:

1. Add the new key next to the old one and raise `generation`. Files are now signed by both.
2. Once no client can hold a file signed by the old key only (clients revalidate within a day), mark the old key `revoked` and raise `generation` again.

Freshness and intermediate keys are replaced the same way. An intermediate key marked `revoked` also sets the lowest signing key list version clients accept: that of the signing key list published at its `revoked_at`, so set it to when the key was revoked, not to a later date. Replacing a root key needs every client to get the new one with `mix hex.repo set hexpm --root-key`: add it next to the old one, then mark the old one `retiring` and, once clients have the new key, `revoked` with `revoked_at` set to when you revoked it. Without `intermediate_keys`, the root keys are the intermediate keys too, so a revoked root key needs `revoked_at` like a revoked intermediate key. Clients store key lists and check new ones against them, so don't lower `generation` or replace keys without raising it.

The proxy keeps the upstream key lists it last verified in memory only: after a restart it checks the upstream's lists as a client without stored lists does. It verifies upstream signatures but not the upstream `x-hex-freshness` header; its own header states only that the proxy served the file. Organization repositories (`hexpm:ORG`) and dependency policies aren't served.

## Version denylist

Block package versions, exact or by range, independently of cooldown and artifact scanning:

```yaml
denylist:
  packages:
    - "pkg:pypi/requests@2.31.0"
    - "pkg:cargo/some-crate@1.2.3"
    - "pkg:npm/%40scope/example@4.5.6"
```

Entries must be versioned PURLs without subpaths or qualifiers (except a conda
`channel`, below). Package names are canonicalized (including npm scopes);
versions match exactly, not by glob; [ranges](#version-ranges) are entries of their own. Invalid entries prevent startup,
and so do entries that could never match: one whose type the proxy doesn't
check, such as `pkg:rubygems/...` for `pkg:gem/...` or `pkg:crates/...` for
`pkg:cargo/...`, and a Go version without its `v`. The types are `alpm`, `apk`,
`bsd`, `cargo`, `chef`, `composer`, `conan`, `conda`, `cran`, `deb`, `docker`
(for `proxy mirror` only; pulls are `oci`), `gem`, `generic`, `golang`, `helm`,
`hex`, `maven`, `npm`, `nuget`, `oci`, `pub`, `pypi`, `rpm`, `swift` and
`terraform`.
An empty list disables the policy.

To apply a changed list without a restart, send `serve` a `SIGHUP`
(`kill -HUP <pid>`, or `docker kill --signal=HUP <container>`). The proxy loads
its configuration again, from the file, environment variables and flags as at
startup, validates it and applies the new denylist, [cooldown rules](#cooldown)
and [upstream credentials](#authentication). If the configuration is invalid, or a Swift
source repository can't be resolved, the reload is rejected with an error in the
log and the current denylist and exemptions stay in place. A download already being sent is
not cut off. Cached metadata is not fetched again: the next request for it is
filtered by the new list. Each replica reloads on its own signal.

An entry can also be an object with the PURL and a reason, such as an advisory
ID or a link, which the proxy adds to the `403` it answers for that version so
developers don't have to ask the operator why it is blocked. Plain PURLs and
objects can be mixed, and the reason is optional:

```yaml
denylist:
  packages:
    - "pkg:pypi/requests@2.31.0"
    - purl: "pkg:npm/left-pad@1.3.0"
      reason: "GHSA-xxxx-xxxx-xxxx, see https://example.com/advisory"
```

A refused download then answers
`package version blocked by denylist: pkg:npm/left-pad@1.3.0 (reason: GHSA-xxxx-xxxx-xxxx, see https://example.com/advisory)`.
The reason must fit on one line. Anyone who can reach the proxy can read it, so
leave out anything that isn't meant for them.

Names and versions are compared the way each ecosystem treats them:

- PyPI names ignore case, and runs of `-`, `_` and `.` are equivalent (PEP 503),
  so `pkg:pypi/zope.interface@6.0` also covers `zope_interface-6.0-*.whl`.
- NuGet ids and versions ignore case, and versions are compared without build
  metadata, so `pkg:nuget/Demo@1.0.0+build.5` also covers `1.0.0`.
- Debian, RPM, Alpine, Arch and FreeBSD entries ignore the distribution
  namespace: `pkg:deb/debian/curl@8.5.0-2` and `pkg:deb/curl@8.5.0-2` are the
  same entry.
- Debian and RPM filenames leave out the epoch, so an entry with one also
  covers the version without it: `pkg:deb/foo@1:2.3-1` denies
  `foo_2.3-1_amd64.deb`. An entry without an epoch only matches a version
  without one.
- A RubyGems entry also covers that version's platform gems:
  `pkg:gem/nokogiri@1.16.0` denies `nokogiri-1.16.0-x86_64-linux.gem`.
- PyPI versions are compared in the canonical form of Python's packaging
  (`canonicalize_version`): `pkg:pypi/foo@2.0` also covers
  `foo-2.0.0-py3-none-any.whl` and `foo-V2.0.0.0-py3-none-any.whl`, since
  PyPI accepts wheels whose filenames spell the release's version any way
  PEP 440 counts as equal. Cooldown and the simple index filters compare
  versions the same way. A local version is a version of its own:
  `pkg:pypi/torch@2.0.0` doesn't cover `torch-2.0.0+cpu`.
- Composer versions ignore a leading `v`, which Packagist keeps from the tag:
  `pkg:composer/symfony/console@6.1.7` also covers `v6.1.7`.
- Go versions are matched as written, `pkg:golang/example.com/mod@v1.0.0-RC1`,
  though download URLs escape uppercase letters (`v1.0.0-!r!c1`).
  Go module names in denylist entries are matched case-insensitively.
- A Swift entry names the registry scope and package, ignoring case:
  `pkg:swift/apple/swift-nio@2.62.0`. The stored form,
  `pkg:generic/swift-registry/apple.swift-nio@2.62.0`, works too, and so does
  the source repository, as SBOM tools and GHSA advisories write it:
  `pkg:swift/github.com/apple/swift-nio@2.62.0`. The proxy looks a source
  repository up through `upstream.swift`'s `/identifiers` when `serve` or
  `proxy mirror` starts, and when `serve` reloads the denylist, and denies
  every identity listed for it; neither starts, and a reload is rejected, when
  one can't be resolved.
- An OCI entry names the repository as it is pulled through the proxy and a
  digest or tag: `pkg:oci/library/alpine@sha256:<digest>` refuses the blob or
  manifest with that digest, including a manifest a tag resolves to, and
  `pkg:oci/library/alpine@3.19` refuses pulling that tag. Repositories on a
  named upstream keep their prefix, as in `pkg:oci/upstream/ghcr/org/image@...`.
  An entry covers only the digest it names: denying an image index does not
  deny the platform manifests and layers it lists to a client that requests
  them by digest directly.
- A conda entry covers the package in every channel. Add a `channel` qualifier,
  such as `pkg:conda/numpy@1.26.4?channel=conda-forge`, to deny it in one
  channel only.
- A Terraform or OpenTofu provider entry names the namespace and type in
  lowercase, without the registry hostname: `pkg:terraform/hashicorp/random@3.6.0`.
  It covers the provider on every registry in `upstream.terraform`, however
  the request spells the address.
- A Terraform or OpenTofu module entry names the namespace and name in
  lowercase, without the target system or the registry hostname:
  `pkg:terraform/terraform-aws-modules/vpc@5.0.0` covers `vpc/aws` and any
  other `vpc` module of that namespace, however the request spells the
  address. A provider and a module with the same namespace and name share an
  entry.

Denied versions are removed from npm packuments, Cargo sparse indexes, and PyPI
simple HTML/JSON (files and the JSON `versions` list) and release metadata, including responses served from cached
metadata during an upstream outage. No publication timestamp or enabled cooldown
is required. npm tags pointing at denied versions are removed; `latest` is moved
to the highest remaining stable version when available. Other tags are not
retargeted. PyPI version-specific JSON endpoints return 404 for denied versions.

The shared artifact download pipeline returns 403 for denied package/version
identities before reading storage, issuing a signed redirect, or fetching bytes.
This also applies to mirror downloads and recognized Debian package downloads.
Existing cached artifacts are retained, so removing a denial restores access.
Already-issued storage URLs and clients' local caches cannot be revoked by this
configuration.

Metadata filtering currently covers npm, PyPI, and Cargo. Other ecosystems'
metadata is unchanged; in particular, APT indexes cannot be rewritten without
regenerating their checksums and signatures. Pass-through resources without a
resolved package/version identity are not covered. This is an explicit operator
policy, not automatic CVE detection or cache re-scanning. Exact pins or dependency
constraints may still make an install fail when no allowed version can satisfy it.

### Version ranges

To block every release in a range, such as all versions published from a
compromised maintainer account, give the package PURL without a version and a
[VERS](https://github.com/package-url/purl-spec/blob/main/VERSION-RANGE-SPEC.rst) range under `vers`. Versions
published after the list was written are covered too, and versions in the
range are left out of version lists, as exact entries are:

```yaml
denylist:
  packages:
    - purl: "pkg:npm/example"
      vers: "vers:npm/>=1.2.0|<1.4.0"
      reason: "maintainer account compromised"
    - purl: "pkg:pypi/example"
      vers: "vers:pypi/*"    # every version
```

The range's scheme must be the PURL's type (`vers:npm/...` for `pkg:npm/...`),
and versions are compared by that ecosystem's rules. A range without bounds,
such as `vers:oci/*`, blocks every version, including ones the scheme can't
parse, such as the tag `latest` or a digest. A version the scheme can't parse
is never in a range with bounds, which it can't be ordered against.

npm, Cargo and PyPI ranges include prereleases by version order, unlike a
dependency range or version specifier: `vers:npm/>=1.2.0|<1.4.0` also blocks
`1.3.0-beta.1`, `vers:npm/*` blocks every version, and `vers:pypi/>=1.0|<2.0`
also blocks `2.0rc1` and `2.0.dev1`. Go bounds are written with the `v`, as
in `vers:golang/>=v1.2.0|<v1.4.0`. Maven, RPM, Arch and Conan bounds are
written without one, since those ecosystems order `v1.2.0` apart from `1.2.0`.
Debian and RPM ranges can't name an epoch, since download filenames leave it
out; versions are compared without theirs. A RubyGems range compares a platform
gem by its version, without the platform, and a CRAN range compares a binary by
its release version, without the platform and R version it is cached under.
Names are compared as for exact entries, above.

When several entries match a version, the 403 shows the first reason they
give: an exact entry's before a range's, and ranges in list order. An entry
without a reason doesn't hide the reason another gives.

### APT version pinning

For Debian and Ubuntu clients, combine the proxy's download denylist with
client-side APT preferences. The proxy blocks recognized denied `.deb` downloads
with 403, but does not remove versions from APT indexes. Without a client-side
pin, APT can select a denied version and then fail when downloading it.

On each client, add a record to `/etc/apt/preferences.d/proxy-denylist.pref`:

```text
Package: somepkg
Pin: version 1.2.3-1
Pin-Priority: -1
```

Replace `somepkg` with the binary package name and `1.2.3-1` with its full APT
version, including the epoch if present. A negative priority excludes that
version from normal candidate selection. For multi-architecture clients, use
`Package: somepkg:any` to cover all architectures. Separate additional records
with blank lines. See [apt_preferences(5)](https://manpages.debian.org/stable/apt/apt_preferences.5.en.html).

Check the effective priorities and simulate installation before deploying the
preferences broadly:

```bash
apt-cache policy somepkg
apt-get --simulate install somepkg
```

Confirm that the denied version has priority `-1` and is not selected. Existing
specific pins can take precedence, so check for conflicts. APT can select
another candidate only if one is available and satisfies dependency constraints;
a Debian suite commonly offers only one version. Pinning does not remove an
already-installed package or automatically downgrade it.

These preferences are managed on clients, not distributed by the proxy. Keep
the corresponding proxy denylist entries as a separate download guard.

APT indexes are left unchanged to preserve upstream authentication: `Release`
metadata contains index checksums and is signed by the repository. Filtering
would require regenerating metadata and signing it with a key clients trust,
making the proxy a repository authority rather than a transparent cache. Do not
disable signature verification to work around this limitation. See
[apt-secure(8)](https://manpages.debian.org/stable/apt/apt-secure.8.en.html).

If centrally curated APT indexes are required, use a repository manager such as
[aptly](https://www.aptly.info/) or [reprepro](https://salsa.debian.org/debian/reprepro)
as the upstream behind the proxy. Filtered APT repository generation and signing
are outside the proxy's current scope.

## Artifact Scanning

Cooldown only ever looks at a version's *publish timestamp* — it never inspects the actual bytes of an artifact. Artifact scanning runs after a fetched artifact is staged into storage but before it becomes visible from cache, so an external scanner (trivy, ClamAV, Wiz, or any custom service) can block a bad verdict from ever reaching a client.

```yaml
scanning:
  enabled: true
  fail_open: false
  timeout: 30s
  signing_key: ${PROXY_SCANNING_SIGNING_KEY}
  fetch_base_url: http://proxy.internal:8080
  scanners:
    - name: clamav
      url: http://clamav-adapter:8080/scan
      mode: block
    - name: trivy
      url: http://trivy-adapter:8081/scan
      mode: monitor
      ecosystems: [npm, pypi]
```

| Config | Environment | Description |
|--------|-------------|-------------|
| `scanning.enabled` | `PROXY_SCANNING_ENABLED` | Turn on the scan gate. When false (default), artifacts are cached exactly as if scanning didn't exist |
| `scanning.fail_open` | `PROXY_SCANNING_FAIL_OPEN` | Treat scanner errors/timeouts as allow instead of block. Default is fail-closed |
| `scanning.timeout` | `PROXY_SCANNING_TIMEOUT` | Per-scan-call timeout, Go duration syntax (default `30s`) |
| `scanning.signing_key` | `PROXY_SCANNING_SIGNING_KEY` | Signs pull requests to the internal scan-fetch route. Required whenever `enabled` is true |
| `scanning.fetch_base_url` | `PROXY_SCANNING_FETCH_BASE_URL` | Address scanners use to reach this proxy to pull staged artifacts. Defaults to `base_url` |
| `scanning.scanners` | - | List of external scanning services (YAML only) |
| `scanning.scanners[].name` | - | Identifies this scanner in logs and metrics |
| `scanning.scanners[].url` | - | Endpoint the proxy POSTs scan notifications to |
| `scanning.scanners[].mode` | - | `block` (default) or `monitor` |
| `scanning.scanners[].ecosystems` | - | Restricts this scanner to specific ecosystems (e.g. `npm`, `pypi`). Empty means all ecosystems. Valid names: `alpine`, `arch`, `cargo`, `chef`, `composer`, `conan`, `conda`, `cran`, `deb`, `freebsd`, `gem`, `generic`, `git` (Git LFS objects), `golang`, `helm`, `hex`, `julia`, `maven`, `npm`, `nuget`, `oci`, `pub`, `pypi`, `rpm`, `swift`. The aliases `go`, `docker`, `rubygems`, `packagist`, `debian` and `apk` are accepted too; any other name stops the proxy at startup |
| `scanning.scanners[].headers` | - | Extra HTTP headers sent with every scan request (e.g. for authenticating to the scanner service). Values support `${VAR_NAME}` expansion |

### How caching defers to a scan verdict

The proxy never uploads artifact bytes to a scanner. When an artifact is fetched from upstream, it's stored to the configured storage backend first, exactly as without scanning. If scanning is enabled for the artifact's ecosystem, the proxy then notifies each applicable scanner with package metadata and a short-lived, HMAC-signed URL pointing at the internal `/_internal/scan-fetch` route; each scanner GETs that URL itself to pull the exact bytes staged in storage and runs its own scan against them. With a `block`-mode scanner for the ecosystem, the client gets nothing before the verdict; with only `monitor`-mode scanners, a cache miss is sent to the client while it is stored, and the scan runs after (see [Cache misses](#cache-misses)).

Scanners configured for the same ecosystem all run concurrently, never sequentially. The moment any `block`-mode scanner reports a not-allowed verdict (or errors, unless `fail_open` is set), the proxy cancels the in-flight calls to the other scanners and deletes the staged artifact — it's never committed to the cache database, so it was never visible to a client. If nothing blocks, the proxy waits for every `block`-mode scanner to finish before caching the artifact and serving it. A `monitor`-mode scanner's findings are logged and never gate the wait or the caching decision, even when it reports not-allowed.

A blocked download surfaces to the client as `403 Forbidden` with the scanner's reason, across every ecosystem handler.

Because scanners pull the staged bytes from the running server, the `proxy mirror` command cannot scan what it fetches. While scanning is enabled it refuses every package and container image instead of caching them unscanned. Mirror through the `/api/mirror` endpoints of the running server, whose jobs are scanned like any other download.

### Scanner HTTP contract

Any external service that implements this contract can act as a scanner — a trivy wrapper, a clamav-rest bridge, a Wiz connector, or an in-house service. The proxy POSTs a notify request to `scanning.scanners[].url` and waits for a JSON verdict.

**Request**

| Field | Type | Description |
|-------|------|-------------|
| `ecosystem` | string | e.g. `npm`, `pypi`, `cargo` |
| `name` | string | Package name |
| `version` | string | Package version |
| `filename` | string | Artifact filename |
| `purl` | string | Package URL (PURL) identifying this exact version |
| `content_type` | string | Artifact content type |
| `size` | integer | Artifact size in bytes |
| `fetch_url` | string | Short-lived signed URL; GET this to retrieve the exact staged bytes |

```json
{
  "ecosystem": "npm", "name": "left-pad", "version": "1.0.0",
  "filename": "left-pad-1.0.0.tgz", "purl": "pkg:npm/left-pad@1.0.0",
  "content_type": "application/octet-stream", "size": 1234,
  "fetch_url": "https://proxy.internal/_internal/scan-fetch?path=...&exp=...&sig=..."
}
```

**Response**

| Field | Type | Description |
|-------|------|-------------|
| `allowed` | boolean | Whether the artifact may be cached and served |
| `reason` | string | Human-readable reason, surfaced to the client when `allowed` is false |
| `findings` | array | Optional list of `{"severity", "title", "description"}` objects |

```json
{
  "allowed": false,
  "reason": "malware detected",
  "findings": [
    {"severity": "critical", "title": "Trojan.GenericKD", "description": "..."}
  ]
}
```

The scanner must respond within `scanning.timeout` (default `30s`); a timeout is treated the same as a `block` verdict unless `fail_open` is set.

### The `/_internal/scan-fetch` route

`fetch_url` points at an internal route, `/_internal/scan-fetch`, that streams a staged object straight from the proxy's storage backend via a short-lived HMAC-signed token (`path`, `exp`, `sig` query parameters). This works identically across every storage backend — local filesystem, S3, GCS, Azure — since it never depends on a backend-specific presigned URL, only on the one storage operation every backend already implements.

This route is not part of the public API. It's meant only for scanners to pull artifacts they've been notified about, and should be restricted to internal-network access at the ingress/network-policy layer — the HMAC scoping (one object, a short TTL) limits what a leaked token can do, but isn't a substitute for network restriction. Its query parameters are also documented in the generated [OpenAPI spec](../README.md#openapi-swagger).

The route only exists when scanning is actually configured: it's not mounted at all unless at least one scanner is enabled and `scanning.signing_key` is set, and it also refuses every request with `404` if either condition somehow isn't met at request time. There is no way to reach it, even with a forged token, when scanning is disabled.

## Metadata Caching

By default the proxy fetches metadata fresh from upstream on every request. Enable `cache_metadata` to store metadata responses in the database and storage backend for offline fallback. When upstream is unreachable, the proxy serves the last cached copy. ETag-based revalidation avoids re-downloading unchanged metadata.

Hex's `/names`, `/versions`, signing key lists and package records served without cooldown are relayed directly, including conditional requests and signed freshness headers. They require upstream access even with `cache_metadata` enabled. Hex package records used for cooldown filtering still use the metadata cache and require clients to disable signature verification; tarballs remain cached. With [Hex registry signing](#hex-registry-signing), `/names`, `/versions` and every package record go through the metadata cache, and the key lists are the proxy's own.

OCI manifests and tag lists are always cached because cached image blobs cannot be pulled without their manifests and offline clients may need tag resolution. Digest-addressed manifests are immutable and served directly from cache. Tag-addressed manifests and tag lists follow `metadata_ttl`, revalidate when stale, and fall back to the last cached response when the registry is unavailable.

A stale tag is revalidated with a HEAD request carrying the client's `Accept` header, and the `Docker-Content-Digest` it returns is compared with the cached one. If the tag did not move, or moved to a manifest already cached by digest, nothing else is fetched. Otherwise the new manifest is fetched once by digest and stored under the tag and the digest. Docker Hub counts manifest GETs, but not HEADs, against its pull rate limit, so an unchanged tag costs no pulls however often its TTL runs out. A registry whose HEAD response has no digest gets a conditional GET for the tag instead, as does one that answers the HEAD with another status; if that GET then fails, a 401, 403, 404 or 410 from the HEAD is relayed rather than the cached copy served, since the tag is gone or not readable. A client's HEAD request for a stale or uncached tag is passed on as a HEAD; when the digest it returns is cached, the tag is pointed at it, so the GET that follows is served from cache. The tag-to-digest resolution is stored even when the digest body is not cached yet, and joined to that body once it is cached. Concurrent requests for the same manifest share one upstream request, and instances sharing a Postgres database take turns through the same [fetch lease](#several-instances) as other metadata.

```yaml
cache_metadata: true
```

Or via environment variable: `PROXY_CACHE_METADATA=true`.

Some metadata never changes once published, and is cached like an artifact, with or without `cache_metadata`, and served without revalidation whatever `metadata_ttl` says: a Go module's `.mod` and `.info` for a canonical version (a release, pre-release, pseudo-version or `+incompatible` version; the checksum database fixes their content), and RPM repodata files named after their own checksum (`repodata/<sha256>-primary.xml.gz`). A stored copy is checked against the digest recorded for it and fetched again if it doesn't match. Go branch and commit queries, `@v/list` and `@latest`, and RPM `repomd.xml` follow `metadata_ttl` as before; plainly named repodata files follow the cached `repomd.xml` (see [Metadata TTL](#metadata-ttl)). A checksum-named repodata file over `metadata_max_size` is streamed from upstream uncached.

Composer archive downloads look up their upstream URL in the same cached metadata, so an archive is resolved without asking Packagist again and stays installable while it is down. Only a version or file the cached metadata does not list yet is looked up upstream. With or without `cache_metadata`, a cached archive of a tagged release from the default repository is served without any metadata lookup; with cooldown enabled it is checked against the publish time recorded when the archive was first resolved. Branch (dev) versions, routed packages and archives picked by a query string such as `?sha=` are always resolved from the metadata.

Swift release lists and manifests are cached with the upstream's `Link` header, which carries the release list's pages and the version-specific manifests a client chooses from.

The `proxy mirror` command always enables metadata caching regardless of this setting.

### Metadata TTL

When metadata caching is enabled, `metadata_ttl` controls how long a cached response is considered fresh before revalidating with upstream. During the TTL window, cached metadata is served directly without contacting upstream, reducing latency and upstream load.

```yaml
metadata_ttl: "5m"   # default
```

Or via environment variable: `PROXY_METADATA_TTL=10m`.

Set to `"0"` to always revalidate with upstream (ETag-based conditional requests still avoid re-downloading unchanged content).

When upstream is unreachable and the cached entry is past its TTL (with a `metadata_ttl` of `"0"`, on every such request), the proxy serves the stale cached copy with a `Warning: 110 - "Response is Stale"` header so clients can tell the data may be outdated. The `ETag` and `Last-Modified` sent with a document are always those of the bytes served, so a document fetched from upstream but not stored, for example because storage failed, carries the upstream's validators rather than the older cached copy's.

APT and RPM clients fetch a release file first (`InRelease` or `Release`, `repomd.xml`, or `base/release` in an ALT Linux apt-rpm repository) and reject an index file whose checksum doesn't match it. So an index file the cached release file lists (`Packages`, `Sources`, a plainly named `primary.xml.gz`, ALT's `base/pkglist.classic.xz`, …) does not follow its own `metadata_ttl`: its cached copy is served while it matches the checksum the cached release file lists for it, however old, and otherwise it is fetched from upstream. The checksum is the sha256. For ALT it is the BLAKE2b, or the MD5 on older branches such as p9, whose `base/release` lists MD5 only. A listed index larger than `metadata_max_size` is streamed from upstream uncached. If upstream's copy doesn't match either, the repository has changed since the release file was cached; that copy is served and the release file is expired, so the next `apt update` or `dnf makecache` gets a matching pair. Where a suite has both `InRelease` and `Release` cached, the one fetched last decides. The release file itself follows `metadata_ttl`. Its detached signature (`Release.gpg`, `repomd.xml.asc`) follows it: a cached signature fetched before the release file was last fetched is fetched again, so it isn't served with a release file it doesn't sign. If upstream fails then, the request fails rather than falling back to the cached signature, so the client can retry instead of reporting a bad signature. Index files it doesn't list, such as `by-hash` paths, follow `metadata_ttl` too. ALT's `base/contents_index` is relayed from upstream on every request.

### Change feeds

Within `metadata_ttl` a new release isn't seen. For npm and Composer the proxy can instead follow the registry's change feed, which lists the packages that changed, and revalidate just those:

```yaml
cache_metadata: true
upstream:
  npm_change_feed: true
  composer_change_feed: true
```

Or via environment variables: `PROXY_UPSTREAM_NPM_CHANGE_FEED=true`, `PROXY_UPSTREAM_COMPOSER_CHANGE_FEED=true`. Both require `cache_metadata`, and do nothing with a `metadata_ttl` of `"0"`.

Every minute the proxy reads what changed since its last read. Cached metadata of a listed package that was fetched before the read is marked as needing revalidation, and the next request for it asks the upstream with its `ETag` (a `304` when nothing changed). Artifacts are not touched. Listed packages the proxy hasn't cached cost nothing beyond the read. The feed is read in full, so the upstream doesn't learn which packages the proxy has cached. Packages in `upstream.npm_routes` or `upstream.composer_routes` are cached under other keys and never matched.

- Composer reads `{upstream.composer}/metadata/changes.json`, which packagist.org advertises as `metadata-changes-url`. Both `vendor/package` and its `vendor/package~dev` file are covered. Packagist keeps 24 hours of changes; if the proxy's position is older than that, Packagist asks for a resync and all cached Composer metadata is revalidated. repo.packagist.org sends `Cache-Control: max-age=900`, but Packagist purges its CDN when a package changes, so revalidation gets the new file within seconds; the proxy doesn't apply that header either way.
- npm reads `https://replicate.npmjs.com/registry/_changes`, the public registry's feed, whatever `upstream.npm` is. It is only useful when `upstream.npm` is registry.npmjs.org or serves the same packages. Packuments (`/npm/{name}`) are covered; version and dist-tag documents (`/npm/{name}/latest`) still wait out `metadata_ttl`. A busy minute on npm lists a few thousand packages; the proxy reads up to 100,000 per pass and continues where it stopped on the next.

A new release therefore shows up about a minute after the registry lists it rather than up to `metadata_ttl` later. The feed position is kept in memory: after a restart the proxy starts from the feed's current position, and changes made while it was down are covered by `metadata_ttl` as before. While a feed can't be read the proxy logs a warning and retries with a growing delay, up to 15 minutes, and `metadata_ttl` applies meanwhile. A request whose upstream fetch overlaps the change and the feed read can still store the old document for one TTL. Each instance sharing a database reads the feeds itself. `proxy_metadata_expired_by_change_feed_total` counts the cached documents marked, by ecosystem, and debug logging names each one.

### Serving past the TTL while refreshing

Once a cached document is older than `metadata_ttl`, a request for it waits for the upstream, which in most cases answers `304`. `metadata_refresh_wait` bounds that wait:

```yaml
cache_metadata: true
metadata_refresh_wait: "0s"    # unset by default: always wait for the upstream
metadata_stale_max_age: "24h"  # default
```

Or via environment variables: `PROXY_METADATA_REFRESH_WAIT=0s`, `PROXY_METADATA_STALE_MAX_AGE=24h`. `metadata_refresh_wait` requires `cache_metadata` and does nothing with a `metadata_ttl` of `"0"`.

A request for a document past its TTL starts the revalidation and waits for it at most `metadata_refresh_wait`; `"0s"` does not wait at all. If the upstream answers in time, its document is served, as without the setting. Otherwise the cached copy is served and the revalidation carries on in the background, once for all requests for the document, so a later request gets what it stored. A new release is therefore seen one request later than without the setting.

A copy fetched longer than `metadata_stale_max_age` ago is not served this way, and the request waits for the upstream; `"0s"` makes every request wait. These requests wait as well:

- Repository indexes that name each other by checksum, where an old copy of one beside a new copy of another does not verify: APT, RPM, Alpine, Arch, FreeBSD and Conda.
- A download of a version the cached document does not list, which fetches the document again, so a lockfile naming a new release still resolves.
- A document a [change feed](#change-feeds) marked as changed.
- Lookups that check a document as they fetch it, such as the Go checksum database, Composer advisories and npm version lookups that need the full packument.

Cooldown and the denylist are applied when a document is served, so a copy served this way is filtered like any other. It carries no `Warning` header, since the upstream has not failed. At most 64 documents are revalidated in the background at once; beyond that, requests wait. `proxy_metadata_served_while_refreshing_total` counts the requests answered this way, by ecosystem.

### Metadata size limit

Upstream metadata responses are buffered in memory before being rewritten and served. A document the proxy serves as upstream sent it, without rewriting it (for example a Go module list, Conda repodata without cooldown, or a generic metadata path), is instead streamed from the upstream into storage and served from there with `cache_metadata` on and a nonzero `metadata_ttl`, so `metadata_max_size` doesn't apply to it; a `304` from the upstream checks the stored copy against its digest as it streams it, without reading it into memory. `metadata_max_size` caps the buffer to protect against OOM from a misbehaving upstream. Some npm packages with thousands of versions (for example `renovate`) exceed the 100 MB default, so raise this if you see `metadata response exceeds size limit` in the logs. Conda `repodata.json` with cooldown enabled is filtered as it streams and isn't held in memory decompressed. With `cache_metadata` and a `metadata_ttl` above zero it is streamed into storage and filtered from there, as it is stored when cooldown is disabled, so it is cached at any size up to `metadata_stream_max_size`. A `metadata_ttl` of 0 applies the limit to the compressed document; one over it is filtered as it streams from the upstream and not cached. With `cache_metadata` and the metadata rewrite cache on, an npm packument is streamed from the upstream into storage and rewritten from there in two passes, so it isn't held in memory and the limit doesn't apply to it; the rewritten copy is kept gzip-compressed. Requests for a single version (`/<package>/<version>`) and tarball downloads read the version from the stored copy the same way. RubyGems `/versions`, when cooldown filters it, is rewritten from storage line by line, and the limit doesn't apply to it either. PyPI, Composer, Helm and Chef documents are streamed into storage too, but decoded in memory, so the limit caps them: one over it isn't stored, and the stored copy, if any, is served instead. They are read from storage only when their rewrite isn't cached, so a `304` from the upstream doesn't read them. `metadata_stream_max_size` (1 GB by default) caps a document streamed either way; one over it isn't stored, and the stored copy, if any, is served instead.

```yaml
metadata_max_size: "100MB"          # default
metadata_stream_max_size: "1GB"     # default
```

Or via environment variable: `PROXY_METADATA_MAX_SIZE=250MB`, and `PROXY_METADATA_STREAM_MAX_SIZE=2GB` for `metadata_stream_max_size`.

### Artifact size limit

Artifacts have no size limit by default. `artifact_max_size` refuses any artifact larger than the limit, so a client cannot fill storage or tie up the proxy by requesting huge downloads. An artifact whose upstream `Content-Length` is over the limit is refused before its body is read; one without a declared size fails once the download passes the limit. Either way nothing is cached and the client gets `502 Bad Gateway`, except when artifacts are streamed: one without a declared size has already started sending when it passes the limit, so the client sees the download cut off. The limit applies to `serve`, `mirror` and streamed artifacts.

```yaml
artifact_max_size: "2GB"   # default: unlimited ("" or "0")
```

Or via environment variable: `PROXY_ARTIFACT_MAX_SIZE=2GB`.

### Rewritten metadata cache

The npm, Composer, PyPI and Helm handlers rewrite every metadata document they serve, so that download URLs point at the proxy. That means decoding the whole document and encoding it again, and Composer's minified documents are also expanded, which together cost milliseconds per typical package and far more for very large ones; a large Helm `index.yaml` takes over a hundred milliseconds. The proxy keeps rewritten documents in memory, so each distinct upstream document is rewritten once and requests arriving while it is being rewritten wait for that rewrite. New bytes from upstream are rewritten again. A PyPI simple page is cached per representation (HTML or JSON) and per set of versions filtered out of it. With version cooldown enabled, a cached rewrite expires when the first version it held back leaves cooldown, since versions it let through stay allowed and a new upstream version changes the document. A rewrite that held nothing back is kept for the shortest cooldown configured, at least a minute and at most a day. Cached documents carry an `ETag` of their own, and are dated like any other, so clients that revalidate with `If-None-Match` or `If-Modified-Since`, such as Composer, get `304 Not Modified`. The RubyGems compact index and Hex packages filtered by cooldown are kept the same way; they are never served gzip-compressed. RubyGems `/versions` is rewritten when `cache_metadata` is enabled, for each gem whose compact index (`/info/{name}`) and versions API document are both in the metadata cache and cooldown holds back one of its versions: those versions are left out of its line and the line carries the MD5 of the filtered index, so Bundler doesn't fetch the index again. The set of gems comes from the metadata cache, which each instance lists again every few seconds in the background, so instances sharing a database serve the same `/versions` and `ETag` once they have listed the same documents, and a restarted instance serves what it did before. A gem whose index isn't cached yet keeps upstream's line until a client asks for its index or downloads one of its versions. The `/versions` `ETag` changes whenever that line changes for any gem, and Bundler then downloads the whole document again; each change is logged at info level as `gem /versions rewrite changed`.

Each cached document is kept gzip-compressed, when that makes it smaller, and served with `Content-Encoding: gzip` to clients that accept it, as npm, pnpm, Yarn and Composer do. A large packument is compressed once rather than on every request, by the proxy or by a reverse proxy in front of it. Only the compressed copy is kept, typically an eighth of the document, and it is decompressed for the clients that don't accept gzip. Documents rewritten outside the cache are served uncompressed.

Size the cache for the metadata of the packages one install asks for. pnpm 12 checks every lockfile entry against the registry on each install unless `trustLockfile` is set, so each install reads the packument of every package in the lockfile; when they don't all fit, each install evicts what the next one needs and rewrites them all again. A lockfile of about 550 npm packages takes about 50 MB.

```yaml
metadata_rewrite_cache_size: "256MB"   # default; "0" rewrites on every request
```

Or via environment variable: `PROXY_METADATA_REWRITE_CACHE_SIZE=1GB`.

## Upstream HTTP timeout

Protocol handlers use a shared HTTP client for upstream requests such as metadata fetches and pass-through file downloads. `http_timeout` sets that client's per-request timeout. Raise it if slow upstreams or large metadata responses cause `context deadline exceeded` errors.

```yaml
http_timeout: "30s"   # default
```

Or via environment variable: `PROXY_HTTP_TIMEOUT=2m`.

Set to `"0"` to disable the timeout entirely (requests then rely only on the server's write timeout). Independently of this setting, the shared transport gives up on an upstream that has not sent response headers within 60 seconds.

## Hosted Packages

Operators can push a package archive into the proxy under a name and version. The proxy serves it in place of the upstream archive with the same version, or in addition to the upstream's versions. Use it to ship a patched build of a dependency without running a separate registry. Files that aren't packages, such as prebuilt binaries other builds download, can be pushed as [generic files](#generic-files).

The `/api/hosted` endpoints are disabled by default. Because a pushed version replaces the upstream one for every client, enabling them requires a token:

```yaml
hosted:
  enabled: true
  token: "${PROXY_HOSTED_TOKEN}"
  max_upload_size: "100MB"
  npm_scopes: ["@acme"]
  composer_vendors: ["acme"]
```

| Config | Environment | Description |
|--------|-------------|-------------|
| `hosted.enabled` | `PROXY_HOSTED_ENABLED` | Register the `/api/hosted` endpoints (default `false`) |
| `hosted.token` | `PROXY_HOSTED_TOKEN` | Bearer token required to push and delete; required when enabled, supports `${VAR}` |
| `hosted.max_upload_size` | `PROXY_HOSTED_MAX_UPLOAD_SIZE` | Maximum size of one pushed archive or file (default `100MB`) |
| `hosted.npm_scopes` | `PROXY_HOSTED_NPM_SCOPES` | npm scopes served from pushed packages only (comma-separated in the environment) |
| `hosted.composer_vendors` | `PROXY_HOSTED_COMPOSER_VENDORS` | Composer vendors served from pushed packages only |

`hosted.enabled` cannot be combined with `storage.cache_artifacts: false`.

With `hosted.enabled` off, archives pushed earlier stay in storage but are not served as hosted packages: package metadata doesn't list them, `/generic/hosted/` isn't served, and npm and Composer downloads take the normal proxy path, cooldown included. An upstream copy still never replaces a pushed archive.

### Pushing a patched package

1. Build the archive with the original package name and the version you push in its manifest (`package.json` or `composer.json`), e.g. `request-2.88.3.tgz`.
2. Push it:

   ```bash
   export PROXY_HOSTED_TOKEN=...
   proxy hosted push -url https://proxy.example.com npm request 2.88.3 ./request-2.88.3.tgz
   ```

   or with curl:

   ```bash
   curl -X PUT --data-binary @request-2.88.3.tgz \
     -H "Authorization: Bearer $PROXY_HOSTED_TOKEN" \
     "https://proxy.example.com/api/hosted/npm/request/2.88.3?sha256=$(sha256sum request-2.88.3.tgz | cut -d' ' -f1)"
   ```

   The `sha256` query parameter is optional. When it is set, a push whose bytes don't match is refused with 400. `proxy hosted push` always sends it.

3. Install it as usual, e.g. `npm install request@2.88.3`. The version is listed in the package metadata, so ranges like `^2.88.0` resolve to it too.
4. Check what is pushed: `proxy hosted list npm request` or `GET /api/hosted/npm/request`.
5. Remove it again: `proxy hosted delete npm request 2.88.3` or `DELETE /api/hosted/npm/request/2.88.3`. If the upstream has the version, clients get the upstream archive again.

A pushed file is never replaced: pushing the same version again answers 409, also under a differently cased Composer name, before the body is uploaded when the client sends `Expect: 100-continue` (as `proxy hosted push` does). Clients that pinned the file by its hash would otherwise get different bytes under the same version. To push it again, delete it first.

### Supported ecosystems

Download handlers look archives up by the filename clients request, so a push is stored under that name:

| Ecosystem | Name | Filename |
|-----------|------|----------|
| `npm` | `{name}` or `@{scope}/{name}` | `{name}-{version}.tgz`, without the scope |
| `composer` | `{vendor}/{package}` | `{package}-{version}.zip` |
| `generic` | `{name}`, one path segment | named in the push path, see [Generic files](#generic-files) |

Other ecosystems are not supported yet.

npm and Composer archives must contain the package manifest: `package.json` in the top directory of an npm tarball, or `composer.json` at the root or in the single top directory of a Composer zip. Its name, and its version when it has one, must match the push. Otherwise the push is refused with 400.

### Package metadata

Pushed versions are listed in the package metadata clients resolve against, with the dependencies from their manifest:

- A pushed version takes the place of an upstream version with the same number.
- Pushed versions are added next to the upstream ones and are never held back by cooldown. npm `dist-tags` stay as the upstream has them, also in `npm dist-tag ls`.
- A package the upstream doesn't know is served from its pushed versions alone. Its npm `latest` tag is the highest pushed version.
- Pushed Composer dev versions (`dev-*`, `*-dev`) are listed in the `~dev` metadata file.
- Pushed Composer versions carry an empty `notification-url`, as routed packages do, so Composer does not report their installs to the default upstream's `notify-batch` endpoint. A pushed `composer.json` that sets its own `notification-url` keeps it, and Composer then reports installs there.
- npm entries carry the archive's sha512 as `dist.integrity`. Composer entries carry its sha256 as `dist.reference` and leave `shasum` empty.

Metadata of packages with pushed versions is rewritten on every request instead of being cached, so a push or delete shows up on the next request.

### Hosted-only namespaces

A package the upstream doesn't know is served from its pushed versions, but the proxy still asks the upstream about it on every request. If someone later publishes the same name there, their versions are listed next to yours, and a range such as `^1.0.0` can resolve to one of them (dependency confusion).

For private packages:

1. Prefer a namespace you own on the public registry: an npm scope registered on npmjs.com, or a Composer vendor with packages on Packagist. Nobody else can publish under it.
2. List the namespace in `hosted.npm_scopes` or `hosted.composer_vendors`. Its packages are served from pushed versions alone: the upstream is never asked about them, and anything not pushed answers 404.

Other packages, including ones in other scopes and vendors, are proxied as usual.

### Generic files

Files that aren't packages, such as a prebuilt binary that other builds download and check against a pinned sha256, are pushed to the `generic` ecosystem. They have no manifest; the name, version and filename come from the path, and a version can hold several files:

```bash
proxy hosted push generic tools 1.2.0 ./tool-linux-arm64.tar.gz
# or
curl -X PUT --data-binary @tool-linux-arm64.tar.gz \
  -H "Authorization: Bearer $PROXY_HOSTED_TOKEN" \
  https://proxy.example.com/api/hosted/generic/tools/1.2.0/tool-linux-arm64.tar.gz
```

They are downloaded without a token from `/generic/hosted/{name}/{version}/{file}`, with the file's sha256 as `ETag`:

```bash
curl -O https://proxy.example.com/generic/hosted/tools/1.2.0/tool-linux-arm64.tar.gz
```

Generic files never come from an upstream: anything not pushed answers 404. While hosting is enabled, `hosted` can't be used as an `upstream.generic` name. `proxy hosted list generic tools` lists all versions and files. `proxy hosted delete generic tools 1.2.0` removes a version with all its files, and `proxy hosted delete generic tools 1.2.0 tool-linux-arm64.tar.gz` removes only that file.

### Storage and eviction

Pushed archives are stored like cached ones but marked as local. The cache size limit and storage retention never remove them; only a delete does. Scanning, when enabled, checks pushed archives like fetched ones.

## Project inventory

The project inventory answers "which repository uses which version of a package?". Each repository uploads an SBOM of its default branch, and the proxy records the package versions it lists. The UI then shows:

- `/ui/projects`: every project, and per project its package versions, marked when the proxy knows a newer version.
- On a package page: which projects use each version, including versions the proxy hasn't cached.

It is disabled by default. Uploads and deletes require a token:

```yaml
projects:
  enabled: true
  token: "${PROXY_PROJECTS_TOKEN}"
  max_age: "90d"
```

| Config | Environment | Description |
|--------|-------------|-------------|
| `projects.enabled` | `PROXY_PROJECTS_ENABLED` | Register the `/api/projects` endpoints and the UI pages (default `false`) |
| `projects.token` | `PROXY_PROJECTS_TOKEN` | Bearer token required to upload and delete; required when enabled, supports `${VAR}` |
| `projects.max_age` | `PROXY_PROJECTS_MAX_AGE` | Remove projects that haven't uploaded for this long, e.g. `90d` or `720h`; empty or `0` keeps them (default) |

Removing old projects runs hourly. With several instances on one database, one of them does it.

### Uploading an SBOM

`PUT /api/projects/{project}/sbom` takes a CycloneDX (JSON or XML) or SPDX (JSON or tag-value) document of up to 32 MiB and replaces everything recorded for the project with what it lists. The optional `ref` and `branch` query parameters are stored and shown with the project.

The project name is a path such as `group/sub/repo`: segments of letters, digits, `.`, `_` and `-`, at most 255 characters. It can be sent as path segments (`/api/projects/group/sub/repo/sbom`) or URL-encoded as one segment (`/api/projects/group%2Fsub%2Frepo/sbom`).

```bash
syft dir:. -o cyclonedx-json > sbom.json
curl -X PUT --data-binary @sbom.json \
  -H "Authorization: Bearer $PROXY_PROJECTS_TOKEN" \
  "https://proxy.example.com/api/projects/acme/shop/web/sbom?ref=$(git rev-parse HEAD)&branch=main"
```

The response counts the recorded package versions and the skipped entries:

```json
{"project":"acme/shop/web","components":9,"skipped":6}
```

Entries are recorded by their package URL, with the package named the way the proxy caches it: NuGet IDs lowercased, PyPI names normalized as in PEP 503 (`zope.interface` becomes `zope-interface`), the distribution dropped from `deb`, `rpm` and `apk` package URLs. Entries without a package URL (files, the operating system), package types the proxy doesn't serve (such as `pkg:github`), entries without a version, and conda entries without a `channel` qualifier (the proxy records conda packages as `channel/name`) are skipped. So is the project's own package: the root of a lock file such as `package-lock.json`, and with syft, the Go module its binaries were built from. Duplicates are recorded once.

A GitLab CI job on the default branch could look like this:

```yaml
sbom:
  image: alpine:3.20
  rules:
    - if: $CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH
  script:
    - apk add --no-cache curl
    - curl -sSfL https://raw.githubusercontent.com/anchore/syft/main/install.sh | sh -s -- -b /usr/local/bin
    - syft dir:. -o cyclonedx-json > sbom.json
    - >
      curl -sSf -X PUT --data-binary @sbom.json
      -H "Authorization: Bearer $PROXY_PROJECTS_TOKEN"
      "https://proxy.example.com/api/projects/$CI_PROJECT_PATH/sbom?ref=$CI_COMMIT_SHA&branch=$CI_COMMIT_BRANCH"
```

### Querying

```bash
curl https://proxy.example.com/api/projects                                  # all projects
curl https://proxy.example.com/api/projects/acme/shop/web                    # one project's package versions
curl 'https://proxy.example.com/api/projects?purl=pkg:npm/lodash'             # projects using lodash
curl 'https://proxy.example.com/api/projects?purl=pkg:npm/lodash@4.17.20'     # projects using lodash 4.17.20
curl -X DELETE -H "Authorization: Bearer $PROXY_PROJECTS_TOKEN" \
  https://proxy.example.com/api/projects/acme/shop/web
```

Reading needs no token, like the rest of `/api`. With `?purl=`, each project carries the `version` it uses and no `component_count`. A delete names the project itself: `DELETE /api/projects/acme/shop/web/sbom` is answered with 400 unless a project `acme/shop/web/sbom` exists.

A project's page in the UI also has a delete button. It asks for the token and sends it to `DELETE /ui/api/projects/{project}`, which works like the API endpoint and also requires the token; the token is kept for the browser session. Like `/ui/api/cache`, it sits under `/ui`, so rules for the UI at an ingress cover it.

### What it shows

The inventory reflects what the projects' SBOMs list, not what was downloaded through the proxy: a project that installs from another registry still shows up, and the proxy may not have cached any of its packages. The outdated marker compares the version a project uses with the latest version the proxy has recorded for the package; a package the proxy has no record of has none. Versions are compared as the SBOM gives them: a version spelled differently from how the proxy caches it, such as Composer's `v6.4.1` for `6.4.1` or a Debian version with or without its epoch, shows as "not cached" on the package page.

Project names and the packages they use are shown on `/ui` and `/api/projects` without authentication. If that is sensitive, restrict both at your ingress or reverse proxy.

## Mirror API

The `/api/mirror` endpoints are disabled by default. Enable them to allow starting mirror jobs via HTTP:

```yaml
mirror_api: true
```

Or via environment variable: `PROXY_MIRROR_API=true`.

When disabled, the endpoints are not registered and return 404.

Start a mirror job with either PURLs or an inline CycloneDX or SPDX JSON document. Requests without `Content-Type: application/json` get 415, so other websites cannot start jobs through a visitor's browser:

```bash
curl -X POST http://localhost:8080/api/mirror \
  -H "Content-Type: application/json" \
  -d '{"sbom":{"bomFormat":"CycloneDX","components":[{"purl":"pkg:npm/lodash@4.17.21"}]}}'
```

`platforms` limits which platforms of container images are mirrored, like the command's `--platform` flag:

```bash
curl -X POST http://localhost:8080/api/mirror \
  -H "Content-Type: application/json" \
  -d '{"purls":["pkg:docker/library/alpine@3.20"],"platforms":["linux/amd64"]}'
```

`latest` mirrors only the newest version of PURLs without a version, like the command's `--latest` flag:

```bash
curl -X POST http://localhost:8080/api/mirror \
  -H "Content-Type: application/json" \
  -d '{"purls":["pkg:npm/lodash"],"latest":true}'
```

`repository` mirrors PyPI packages from a [named repository](#named-repositories), like the command's `--repository` flag. A repository that isn't configured, or has no `pypi`, gets 400:

```bash
curl -X POST http://localhost:8080/api/mirror \
  -H "Content-Type: application/json" \
  -d '{"purls":["pkg:pypi/demo"],"repository":"corp"}'
```

## Cache Delete API

Deleting cached artifacts is disabled by default. Enable it to register `DELETE /api/cache` and show Delete buttons on the version page of the web UI:

```yaml
cache_delete: true
```

Or via environment variable: `PROXY_CACHE_DELETE=true`.

The endpoints have no authentication. Before enabling them, restrict `/api/cache`, `/api/git` and `/ui` to trusted users at your ingress or reverse proxy. The UI sends its deletes to `/ui/api/cache` and `/ui/api/git`, so whatever protects `/ui` protects those too.

Delete every cached file of a version, or only the one named by `filename`:

```bash
curl -X DELETE http://localhost:8080/api/cache/maven/com.google.guava:guava/32.1.3-jre
curl -X DELETE 'http://localhost:8080/api/cache/maven/com.google.guava:guava/32.1.3-jre?filename=guava-32.1.3-jre.jar'
```

The name is the package name the UI shows, for example `group:artifact` for Maven. An RPM package's `filename` is its path under `upstream.rpm` (`updates/40/Everything/x86_64/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm`), since repositories under one upstream can ship different files under one name. The response lists the deleted files. The next request for a deleted file fetches it from the upstream again. The stored bytes are removed after the same delay as a replaced artifact, so downloads already in progress can finish.

A delete removes the default upstream's files. Add `repository=corp` to remove those of the [named repository](#named-repositories) `corp` instead, which are recorded under the same version: `?filename=demo-1.0.0.crate&repository=corp` deletes corp's crate and leaves the default upstream's.

Pushed archives are not touched: a whole-version delete skips them, and naming one answers 409. Delete those through the [hosted API](#hosted-packages).

With `upstream.git` set, `DELETE /api/git/{upstream}/{repo}` removes one repository from the [git cache](#git-repositories), and the `/ui/git` page gets a Delete button per repository:

```bash
curl -X DELETE http://localhost:8080/api/git/github/acme/widgets.git
```

`{upstream}` is the name under `upstream.git`, and `{repo}` the repository path with or without `.git`. The response names the repository and the bytes freed (`freed_bytes`). The next clone fetches it from the upstream again. A repository that a clone, a fetch or a client is using at that moment answers 409; try again once it is done. Git LFS objects are deleted through `/api/cache` like other artifacts.

## Mirror Command

The `proxy mirror` command pre-populates the cache from various sources. It accepts the same storage and database flags as `serve`.

Packages are downloaded from the configured upstreams: npm, cargo, gem, golang, hex, pub, maven and nuget from `upstream.npm`, `upstream.cargo_download`, `upstream.gem`, `upstream.go`, `upstream.hex`, `upstream.pub`, `upstream.maven` and `upstream.nuget`. npm packages in `upstream.npm_routes` come from their route, and Maven groups in `upstream.maven_routes` from their repository, cached under the keys clients are served from. Denied Maven groups are refused. Mirror API jobs do the same.

A PyPI version is mirrored with every file `upstream.pypi` lists for it: the sdist and each wheel, checked against the listed sha256 and cached under the name and version the download handler reads from the filename. Add the `file_name` qualifier to mirror one file, for example `pkg:pypi/zope.interface@7.2?file_name=zope.interface-7.2-cp312-cp312-macosx_11_0_arm64.whl`.

A conda version is mirrored with every build anaconda.org lists for it, across all subdirs, and each build is cached the way `/conda/{channel}/{subdir}/{file}` serves it. Give the channel as the namespace or the `channel` qualifier, for example `pkg:conda/conda-forge/numpy@2.1.0`; a package without one is refused. The `subdir`, `build` and `type` qualifiers select builds, for example `pkg:conda/conda-forge/numpy@2.1.0?subdir=linux-64&type=conda`. Builds with a listed sha256 are checked against it. Files are listed from anaconda.org, so mirroring conda fails while `upstream.conda` points somewhere else.

A gem version is mirrored with each of its platform builds, such as `nokogiri-1.13.6-x86_64-linux.gem` next to `nokogiri-1.13.6.gem`, and each build is cached the way `/gems/{file}` serves it. The `platform` qualifier selects one, for example `pkg:gem/nokogiri@1.13.6?platform=x86_64-linux`, or `platform=ruby` for the build that installs anywhere. A version with the platform appended, as `Gemfile.lock` records it, selects that build too: `pkg:gem/nokogiri@1.13.6-x86_64-linux`.

A Composer release is mirrored with the dist archive `upstream.composer` lists for it, checked against its shasum when one is listed, and cached under the name `/composer/files/...` serves it as. Give the version as the repository lists it, for example `pkg:composer/monolog/monolog@3.8.1`. Branches such as `dev-main` aren't mirrored, since their archive changes with every push, and neither are packages in `upstream.composer_routes`.

A Helm chart is mirrored from a repository in `upstream.helm`, named as the namespace, for example `pkg:helm/prometheus-community/prometheus@27.1.0` with `prometheus-community` configured. The chart is fetched from the first URL the repository's `index.yaml` lists for that version, checked against the listed digest, and cached under the repository and digest `/helm/{name}/charts/...` serves it from. The index is cached as well, so with [`cache_metadata`](#metadata-caching) on `helm pull` works while the repository is down. Without a version every version in the index is mirrored. Charts named without a repository, or from one that isn't configured, are refused, and so are charts the index lists in an OCI registry: helm pulls those through `/v2`, so mirror them as `pkg:oci` images.

A Julia package is mirrored with the source tarball `upstream.julia` serves at `/package/{uuid}/{tree-hash}`, cached under the package's name and tree hash as `/julia/package/...` serves it. The PURL needs the `uuid` qualifier, for example `pkg:julia/Example@0.5.5?uuid=7876af07-990d-54b4-ab0e-23690620f79a`. Only packages of the General registry can be mirrored: the uuid and tree hash are read from General on GitHub, also with another `upstream.julia`, since they are the same on every Pkg server serving General. The tarball isn't checked by the proxy, as when serving; Pkg checks the tree hash of what it unpacks, except on Windows. Dependencies, the artifacts in a package's `Artifacts.toml` and the registry aren't mirrored. An offline `Pkg.add` also needs the registry: one installed on the client, or the one the proxy cached when a client last fetched it, which it serves offline with `cache_metadata` on.

A Swift release is mirrored from `upstream.swift` with its source archive, checked against the SHA-256 checksum in the release metadata and cached under the key `/swift/{scope}/{name}/{version}.zip` serves. Give the registry scope as the namespace, for example `pkg:swift/apple/swift-argument-parser@1.5.0` for `apple.swift-argument-parser`, or the source repository, as SBOM tools write it: `pkg:swift/github.com/apple/swift-argument-parser@1.5.0` is looked up through the upstream's `/identifiers`, and the first identity it lists is mirrored. The release metadata, the package's release list and the release's `Package.swift` with its version-specific manifests are stored in the metadata cache too, so `swift package resolve` works with the upstream unreachable. Serving them, and the archive, offline needs `cache_metadata` on the server, since the archive is served with the checksum from the release metadata.

A CRAN version is mirrored as its source package from `upstream.cran`, for example `pkg:cran/glue@1.8.1`, and cached under the file name, so it is served for both `/cran/src/contrib/{file}` and `/cran/src/contrib/Archive/{name}/{file}`, where CRAN moves it once a newer version is published. The current version is fetched from `src/contrib` and checked against the MD5 sum in `src/contrib/PACKAGES.gz`; older versions are fetched unchecked from `src/contrib/Archive/{name}/`, as the CRAN handler fetches them. Binary packages aren't mirrored, and neither are the `PACKAGES` indexes, so `install.packages` needs the upstream or an index the proxy already cached; installing the tarball by URL works without either.

An Alpine package is mirrored from the repository in `upstream.apk` named as the namespace, `alpine` by default, as syft writes it in image SBOMs: `pkg:apk/alpine/busybox@1.36.1-r29?arch=x86_64&distro=alpine-3.20.3`. The `distro` qualifier gives the release (`v3.20`) and `arch` the architecture; packages without either are refused. Edge isn't mirrored: a `distro` with a pre-release suffix, such as `alpine-3.21.0_alpha20240807`, is refused, but an edge system that reports a plain release number can't be told apart and is mirrored from that release. The package is looked up in the `main` and then the `community` `APKINDEX.tar.gz` of that release and cached under the path `/apk/{repository}/{release}/{repo}/{arch}/{file}` serves it from. The file isn't checked by the proxy, as when serving, since the index checksum covers only the package's control section; apk checks it on install. The indexes aren't mirrored, so `apk add` needs the upstream or an index the proxy already cached. Give a version: Alpine repositories keep only the current one.

An RPM package is mirrored from the repositories below `upstream.rpm` that `upstream.rpm_repository_paths` names, in order, as syft writes it in image SBOMs: `pkg:rpm/fedora/curl@8.6.0-10.fc40?arch=x86_64&distro=fedora-40&epoch=0`. The `distro` qualifier gives the release, which replaces `{release}` (`40`, `9.4` for `rocky-9.4`, or `15.6` for `opensuse-leap-15.6`) and `{major}` (`9`, `15`), and `arch` the architecture, which replaces `{arch}`; packages without either are refused. A `noarch` package is looked up in the `x86_64` repositories. By default the paths are Fedora's on dl.fedoraproject.org, its updates and then its release; another distribution's tree needs its own, such as `["{major}/BaseOS/{arch}/os", "{major}/AppStream/{arch}/os"]` for Rocky Linux under `https://dl.rockylinux.org/pub/rocky`. The package is taken from the first repository whose primary metadata lists it, with the `epoch` qualifier picking among builds that differ only in their epoch, checked against its SHA-256 where the metadata gives one, and cached under its path below `upstream.rpm`, which `/rpm/` serves it from. The metadata isn't mirrored. Give a version: Fedora's update repositories keep only the newest build.

A Debian package is mirrored from the archive the namespace names: the one in `upstream.debian_repositories` by that name, or else `upstream.debian` for `debian` or no namespace, as syft and trivy write it in image SBOMs: `pkg:deb/debian/curl@7.88.1-10+deb12u8?arch=amd64&distro=debian-12`. The `distro` qualifier gives the release, as `debian-12`, a point release such as `debian-12.4`, `ubuntu-22.04` or a codename such as `bookworm`, and `arch` the architecture; packages without either are refused. The package is looked up in the release's suites the archive serves, of `{codename}`, `{codename}-updates` and `{codename}-security`, through the `Packages` indexes of the components their `Release` lists, such as `stable` in Docker's apt repository, which are checked against the `Release`. A suite whose `Release` lists none is read for `main`, `contrib`, `non-free`, `non-free-firmware`, `restricted`, `universe` and `multiverse`. Debian keeps `{codename}-security` in an archive of its own, `deb.debian.org/debian-security`, which can be added to `upstream.debian_repositories` and named in the namespace. An epoch is matched from the version (`1:9.2p1-2+deb12u3`) or the `epoch` qualifier; without one, a version listed with two epochs is refused. The file is checked against the index's SHA256 and cached under the path `/debian/` serves it from, so apt gets it with the upstream down. The indexes aren't mirrored. Give a version: an archive keeps only the current one of each suite.

| Flag | Default | Description |
|------|---------|-------------|
| `--sbom` | | Path to CycloneDX or SPDX SBOM file |
| `--concurrency` | `4` | Number of parallel downloads |
| `--dry-run` | `false` | Show what would be mirrored without downloading |
| `--platform` | | Comma-separated `os/arch[/variant]` list limiting which platforms of container images are mirrored |
| `--latest` | `false` | Mirror only the newest version of PURLs without a version |
| `--repository` | | Mirror PyPI packages from this [named repository](#named-repositories) |
| `--config` | | Path to configuration file |
| `--storage-url` | | Storage URL |
| `--database-driver` | | Database driver |
| `--database-path` | | SQLite database file |
| `--database-url` | | PostgreSQL connection URL |

Positional arguments are treated as PURLs:

```bash
proxy mirror pkg:npm/lodash@4.17.21 pkg:cargo/serde@1.0.0
```

### Unversioned PURLs

A PURL without a version, here or in a mirror API job, mirrors every version the configured upstream lists, through the same client, so `upstream.auth` and `upstream.allow_private_hosts` apply. npm packages in `upstream.npm_routes` and Maven groups in `upstream.maven_routes` are listed from their route. Listing works for npm, gem, golang, hex (from `upstream.hex_api`), pub, pypi, maven, nuget, composer, cran, brew and swift. For cargo and conda the upstream doesn't serve the API used for listing, so versions come from the public registry while the upstream is the default one; with another upstream, and for Composer packages in `upstream.composer_routes` or any other ecosystem, give a version. Julia versions are always listed from the General registry.

With `--latest`, or `"latest": true` in a mirror API job, only the latest version is mirrored, as git-pkgs/registries picks it: the version the registry advertises as latest where it has one, such as npm's `dist-tags.latest`, and otherwise the newest by publish time, leaving out yanked, retracted and deprecated versions. PURLs with a version, including those in an SBOM, are mirrored as given. A git repository without a version, as `pkg:git`, `pkg:github`, `pkg:bitbucket` or a `vcs_url` names it, has its branches and tags mirrored, `--latest` or not. Run it from cron to keep the newest releases of a list of packages cached:

```bash
proxy mirror --latest pkg:npm/lodash pkg:pypi/requests pkg:cargo/serde
```

### Container images

`pkg:docker` and `pkg:oci` PURLs mirror a container image the way a pull does: the manifest or index, the platform manifests, then config and layer blobs. Everything is stored under the keys a pull through `/v2` reads, so a later `docker pull` or containerd pull is served from cache, also when the upstream is unreachable.

```bash
proxy mirror --platform linux/amd64,linux/arm64 pkg:docker/library/alpine@3.20
proxy mirror 'pkg:docker/containerd/alpine@3.14.0?repository_url=ghcr.io'
proxy mirror 'pkg:oci/debian@sha256:...?repository_url=docker.io/library/debian&tag=bookworm'
```

- The version is a tag or a digest. Unversioned image PURLs fail; mirroring all tags is not supported.
- Without `repository_url` the name is routed like a pull without containerd's `ns` parameter: the default OCI registry, repository prefix routes and `upstream/{name}/`. Single-segment Docker Hub names get the `library/` prefix.
- `repository_url` is resolved like containerd's `ns` parameter, so it has to name the default registry, Docker Hub, a configured `upstream.oci` host or a host listed in `upstream.oci_mirrors`. Other hosts are refused.
- `pkg:oci` needs `repository_url`. With `tag=` the tag is mirrored as well; if it now points to another digest, both are mirrored and a warning is logged. `arch=` limits the platforms when `--platform` is not given.
- Without `--platform` every platform of an index is mirrored, including Windows images, which can be large. Attestation manifests of the selected platforms are mirrored too, because Docker fetches them on every pull.
- Non-distributable (foreign) layers are skipped.
- While `scanning.enabled` is set, the command refuses images, because scanners fetch staged layers from the running server. Use the mirror API instead.

### Homebrew bottles

`pkg:brew` PURLs mirror a homebrew/core formula's bottles, which Homebrew publishes as an image on `upstream.homebrew_artifact`. They are mirrored like that image, under the keys brew reads through `HOMEBREW_ARTIFACT_DOMAIN`, so `brew install` is served from cache, also when the upstream is unreachable:

```bash
proxy mirror --platform linux/arm64 pkg:brew/hello@2.12.3 pkg:brew/openssl%403
```

- A formula name with `@` is written with `%40`, since `@` starts the version: `pkg:brew/openssl%403` is `openssl@3`, and `pkg:brew/openssl@3` is version 3 of `openssl`.
- The formula's JSON API on `upstream.homebrew_api` gives the image tag for the current version, which carries the formula's revision and the bottles' rebuild (`hello` 2.12.3 is tagged `2.12.3-1`). Only the current version is described there; another version is used as the tag as given, so give the full tag, such as `2.12.2` or `2.12.3-1`, for older bottles.
- A PURL without a version mirrors the current version.
- `--platform` selects bottles like image platforms: `linux/arm64`, `linux/amd64`, or `darwin/arm64` for every macOS release's arm64 bottle. Without it every bottle of the version is mirrored.
- Dependencies aren't mirrored with a formula; list them too. brew also needs the JSON API, which the proxy keeps with `cache_metadata`.
- Casks, source archives and taps other than homebrew/core aren't mirrored.

### Git repositories

`pkg:git` PURLs mirror a repository of an [`upstream.git`](#git-repositories) host into the git cache, so a clone through `/git` is served from it, also when the upstream is unreachable. The PURL names the repository by host and path, and the version is a full commit ID or a tag:

```bash
proxy mirror pkg:git/github.com/git-pkgs/purl@0123456789abcdef0123456789abcdef01234567
proxy mirror pkg:git/github.com/git-pkgs/purl@v0.2.1
proxy mirror pkg:git/github.com/git-pkgs/purl
```

- The repository is served by the `upstream.git` host whose URL its host and path start with, the longest one if several do, and has to match that host's `repos`. Others fail.
- The repository's branches and tags are cached, as a clone through the proxy caches them. A commit on none of them is fetched by ID and kept, like one a client fetches by ID, until a branch or tag includes it, or for seven days from the last mirror run that named it, as long as `git.max_size` doesn't evict the repository. Where `upstream.auth` has credentials for the host, commits aren't fetched by ID, and one on no branch or tag that isn't cached yet fails.
- Without a version the repository's branches and tags are mirrored. A tag as the version has to be one of them, so a tag the upstream doesn't have fails. When the upstream can't be reached, a cached tag is mirrored at the commit it last pointed to, with a warning in the log. A branch name or an abbreviated commit ID as the version fails too; give the full commit ID.
- With a version, the submodules that commit records are mirrored at the commits it pins, with their submodules in turn. A relative submodule URL is resolved against the repository's, and an `ssh://`, `git://` or `git@host:path` URL names the repository by its host and path. A submodule no `upstream.git` host serves is skipped with a warning in the log, as are all of a commit's submodules when git can't read its `.gitmodules`.
- SBOMs often name a repository with another package URL: `pkg:github/{owner}/{repo}`, `pkg:bitbucket/{owner}/{repo}`, or `pkg:generic/…?vcs_url=git+https://…`. These are mirrored as the `pkg:git` PURL for `github.com/{owner}/{repo}`, `bitbucket.org/{owner}/{repo}` or the host and path of the `vcs_url`, with the PURL's version, or for a generic package the ref after `@` in the `vcs_url`: a commit ID or a tag, by its name or as `refs/tags/{name}`. They are mirrored only when the `upstream.git` host serving the repository has `repos` naming it; without `repos`, they fail. The PURL types lowercase the owner and repository, which GitHub and Bitbucket ignore the case of, so `pkg:github/Azure/login` is served to a clone of `Azure/login`. That keeps an SBOM job from cloning the repository of every GitHub Action it lists.
- The git cache is used by one process. While the server runs, the command can't open `git.cache_dir`, so git repositories, as `pkg:git`, `pkg:github`, `pkg:bitbucket` or a `vcs_url` names them, fail and the rest are mirrored; use the mirror API instead.

### Scheduled refresh

Tags such as `alpine:3.20` move. The server can re-mirror them on its own, so the cache follows the tag even when nobody pulls it or the proxy is offline later:

```yaml
mirror:
  schedules:
    - images: [pkg:docker/library/alpine@3.20, pkg:docker/library/nginx@stable]
      interval: 6h
      platforms: [linux/amd64]
```

| Setting | Env | Description |
|---------|-----|-------------|
| `mirror.schedules[].images` | - | `pkg:docker` or `pkg:oci` PURLs with a tag, resolved like the `mirror` command |
| `mirror.schedules[].interval` | - | How often the images are mirrored, at least `1m` |
| `mirror.schedules[].platforms` | - | `os/arch[/variant]` entries limiting the platforms; empty mirrors all |

Each run checks the tag with a HEAD request. If the tag still points to the cached digest, nothing else is fetched. If it moved, the new manifests and blobs are fetched first and the tag is switched only when all of them are cached, so a failed run leaves the previous image pullable. Images of one schedule are mirrored one after the other.

- The first run starts within ten minutes of startup, later runs every `interval` ±10 %, so restarts and several instances don't hit the registry at once. Instances sharing a PostgreSQL database run each schedule once per interval: the first to reach it records the run, and the others skip it. A run cut off by a shutdown is not recorded, so the next instance to reach the schedule runs it.
- Digest-pinned PURLs never move and are rejected. A `pkg:oci` digest with `tag=` is accepted; the tag is refreshed and a warning is logged when it no longer matches the digest.
- The previous digest stays cached, so pulls by digest keep working, until eviction or retention removes it.
- Docker Hub does not count HEAD requests against its pull limit, but every changed manifest is a pull. Set `platforms` and `upstream.auth` for `registry-1.docker.io` to stay under the anonymous limit.
- Mirrored layers are scanned when `scanning.enabled` is set. A blocked layer fails the run and keeps the previous image.
- Schedules are read at startup; changes need a restart. They do not need `mirror_api`.

### Refreshing the most used packages

For packages, the cache learns about a new release only when a client asks for it, and that first install waits on the upstream or fails while it is down. `mirror.refresh` mirrors new releases of the packages clients download most, so they are cached before anyone asks:

```yaml
mirror:
  refresh:
    interval: 24h
    top: 50
    since: 14d
    max_versions: 200
    max_bytes: 2GB
```

| Setting | Env | Description |
|---------|-----|-------------|
| `mirror.refresh.interval` | - | How often the refresh runs, at least `1m` |
| `mirror.refresh.top` | - | Packages per ecosystem to refresh, the ones with the most downloads among those downloaded within `since`. Default: `50` |
| `mirror.refresh.since` | - | How recently a package must have been downloaded, with a `d` suffix for days. Default: `14d` |
| `mirror.refresh.max_versions` | - | Stop a run after mirroring this many new versions. Default: no cap |
| `mirror.refresh.max_bytes` | - | Stop a run once it has downloaded this much, such as `2GB`. It is checked before each version, so the last one can go over it. Default: no cap |

For each of those packages a run lists the releases on the configured upstream and mirrors, for each major line a version is cached on, the newest release of that line. A major line is the major version, or `0.minor` below 1.0. Versions numbered by year, such as certifi's `2025.1.31`, are all one line. Prereleases and yanked, retracted or deprecated releases are skipped, and so are releases cooldown still withholds or the denylist names, so a run mirrors what clients would be served rather than the newest published. A release that leaves cooldown later is mirrored by a later run.

- PyPI, conda and gem versions publish many files. Only the kinds clients fetched of earlier versions are mirrored: wheels with the same python and ABI tags for the same OS and architecture, whatever glibc or macOS version they need (and, for `abi3` wheels, whatever minimum Python version), and the sdist; conda packages of the same subdir, build variant (such as `py312` or `_cpython`) and file type; and gems of the same platform. When some of those files of the newest release are cached and others aren't, say because a run failed on one, the next run fetches the missing ones.
- Only files cached from the default upstream decide which versions and kinds of files are mirrored. Files clients fetched through a [named repository](#named-repositories) are left out, so a package fetched only through one isn't refreshed.
- Debian, Alpine and RPM clients find new versions in repository indexes. A run fetches the `InRelease`, `APKINDEX.tar.gz` and `repomd.xml` files clients fetched within `since` again from upstream, which doesn't count as a client fetching them, reads the `Packages` and primary indexes they point at for the components and architectures of the cached packages, and mirrors the newest file each index lists of a package and architecture when it isn't cached but an older version is. Suites sharing a pool, such as bookworm and trixie, are refreshed each on its own that way. Files are checked against the SHA-256 the index lists, where it lists one. Indexes are found by the URL the metadata cache records with them, which caches from before this release lack until they are next revalidated. An index cached from an upstream that has since been changed or removed is not read. This requires `cache_metadata`; without it the proxy logs a warning at startup and refreshes the other ecosystems only.
- Container images are not refreshed; list the tags to follow in `mirror.schedules`. Arch Linux and FreeBSD packages, Julia packages, which are cached by tree hash, and other ecosystems the mirror can't list versions of are left out too.
- Hit counts are kept per file since it was cached, so `top` ranks by all downloads of the files used within `since`. A file a run mirrored counts as used only once a client downloads it, so a package nobody fetches drops out after `since`.
- Runs are spread and shared between instances like schedules: the first run comes within ten minutes of startup, later ones every `interval` ±10 %, and instances sharing a PostgreSQL database take turns. A run fetches one version at a time.
- What a run mirrors is evicted by `storage.max_size` and retention like any other file. With `max_versions` and `max_bytes` a run stays bounded when many packages release at once.

## Docker

### SQLite with Local Storage

```bash
docker compose up
```

### PostgreSQL with Local Storage

```bash
docker compose --profile postgres up
```

### PostgreSQL with S3 (MinIO)

```bash
docker compose --profile s3 up
```

## Example Configurations

### Minimal (defaults)

```yaml
listen: ":8080"
```

### Production with PostgreSQL and S3

```yaml
listen: ":8080"
base_url: "https://proxy.example.com"

storage:
  url: "s3://my-cache-bucket"
  max_size: "100GB"

database:
  driver: "postgres"
  url: "postgres://proxy:secret@db.example.com:5432/proxy?sslmode=require"

log:
  level: "info"
  format: "json"
```

### Private npm Registry

```yaml
listen: ":8080"
base_url: "http://localhost:8080"

upstream:
  npm: "https://npm.pkg.github.com"
  auth:
    npm:
      type: bearer
      token: "${GITHUB_TOKEN}"
```

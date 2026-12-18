# archived-transcript-server
A Go HTTP server that stores and presents transcripts to all web clients.

## Overview

_System_

- **[Archived Transcript System](#archived-transcript-system)**

_Development_

- **[Tech Used](#tech-used)**
- **[Requirements](#requirements)**
- **[Running Source Code](#running-source-code)**
- **[Configuration](#configuration)**
- **[Limits](#limits)**
- **[Debugging/Logging](#debugginglogging)**

_Docker_
- **[Host Requirements](#host-requirements)**
- **[Version Guide](#version-guide)**
- **[Running with Docker](#running-with-docker)**
- **[Metrics](#metrics)**

## System

### Archived Transcript System

Archived Transcript is a system that contains three programs:

- Data: [dokiscripts-data](https://github.com/duckautomata/dokiscripts-data)
- Server: [archived-transcript-server](https://github.com/duckautomata/archived-transcript-server)
- Client: [archived-transcript](https://github.com/duckautomata/archived-transcript)

All three programs work together to transcribe all streams/videos/content and allows anyone to search through and view them.

- Data will transcribe the content, stores the `.srt` files in git for safekeeping, and uploads the `.srt` files to the server. All of these steps are manually triggered.
- Server (this) will receive `.srt` files from Data and store them into a database. Upon request from the Client, it will search through the data base and return the requested data.
- Client is the UI that renders the transcript for us to use.

### How members transcripts work and are protected

Any transcript with the "Members" stream type will be treated as protected. Stream types are matched case-insensitively on upload and stored in their canonical spelling, so `members` is saved as `Members`. This means that, by default, it will be excluded from retrieval, search results, and graph data.

To use members transcripts, the request will need the `X-Membership-Key` header set to the correct value. Each channel will have its own membership key. This means you can't search two channels membership transcripts at the same time.

Only channels specified in the config will have keys. On startup, expired keys are deleted and a key is generated for any configured channel without an active key. A channel can only have two keys at a time. If a new key is generated, the oldest key will be removed. Keys have a ttl and will auto expire after ttl days have passed. TTL is set in the config and will auto apply to every key when it changes. Expired keys are never returned by the API.

API usage:
All of these except `/membership/verify` require the `X-API-Key` header.

- GET `/membership/{channelName}` will return all active membership keys for the channel.
- POST `/membership/{channelName}` will generate a new membership key for the channel and return it.
- DELETE `/membership/{channelName}` will delete all membership keys for the channel.
- GET `/membership` will return all active membership keys for all channels.
- GET `/membership/verify` will verify the membership key in the `X-Membership-Key` header and return the channel name associated with it. Return 401 if invalid.

## Development

### Tech Used
- Go 1.26 or newer (see `go.mod`)
- SQLite with FTS5, through [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3)

### Requirements
- [Go](https://go.dev/doc/install)
- A C compiler (gcc), because the SQLite driver uses cgo
- Any OS

### Running Source Code

**NOTE**: This is only required to run the source code. If you only want to run it and not develop it, then check out the [Docker seciton](#docker)

1. Download and install Go and a C compiler
2. Referencing `config-example.yaml`, create `config.yaml` and add your specific configurations. `api_key` is required.
3. Download dependencies `go mod download`

When all of that is done, you can run `scripts/run.sh` (or `go run -tags fts5 ./cmd/web/` from the root directory) to start archived-transcript-server. The `fts5` build tag is required for full-text search.

### Configuration

See `config-example.yaml` for every option. The server refuses to start if:

- `api_key` is empty. It protects transcript uploads and membership key management.
- `key_ttl_days` is not positive while `membership` lists any channels.
- A `database` setting isn't a value SQLite accepts.

Database settings apply to every connection in the pool. Keep `mmap_size_bytes` larger than the database file: reads then come straight from the OS file cache, which all connections share and the OS can reclaim, instead of each connection keeping its own copy in its page cache. With the whole file mapped, `cache_size_kb` (KiB, per connection) mostly sets how much a sort may hold in memory before it spills to a temp file. `temp_store: FILE` allows that spill. `MEMORY` keeps every sort in memory with no limit, and with 8 searches running at once it was about half as fast in testing.

`process_resident_memory_bytes` counts the memory-mapped database once for every connection that has read it, so it can show several times the file's size. The container's memory usage (for example `docker stats`) counts it once.

### Limits

- Uploads (`POST /transcript`) may be up to 100 MiB after decompression; larger bodies get `413`. Bodies may be plain or sent with `Content-Encoding: gzip` or `zstd`; anything else gets `415`.
- `streamType` is required on upload and must be one of `Video`, `Stream`, `Members`, `Twitch`, `TwitchVod`, `External`.
- `searchText` may be at most 500 characters.
- A request may spend at most 60 seconds in the database. Past that the query is stopped and the client gets `503`.

### Testing

Tests use the tparse tool to display results. You can install it with `go install github.com/mfridman/tparse@latest`. But it is not required.

`./scripts/test.sh` will run all tests inside the `internal/` folder.
`./scripts/coverage.sh` will run all tests and generate a coverage html report.

Tests should be run before every commit. CI also runs `go vet` and the tests with the race detector (`go test -tags fts5 -race ./...`).

### Debugging/Logging

Logging is set up for the entire program, and everything should be logged. Logs fan out to two sinks:

- **Console** — human-readable text, info and higher (everything but debug).
- **File** — `tmp/_logs/server.log`, structured JSON, debug and higher (the complete record). In the event of an error, check this file to see what went wrong.

The log file rotates once it reaches 1MB. Up to 10 rotated backups (`server-<time>.log`) are kept for 90 days, left uncompressed so the archives stay `grep`/`tail`-able. The active file uses a stable name and is appended to across restarts, so the file is not reset each run. Disk usage for the whole set is capped at roughly 11MB.

Each run is bracketed by `========== SERVER START ==========` and `========== SERVER STOP ==========` banner lines (the stop banner is written on graceful shutdown via SIGINT/SIGTERM), so you can `grep` for run boundaries.


## Docker

### Host Requirements
- Any OS
- Docker

If it has Docker, it can run this.

### Version Guide
Uses an x.y.z major.minor.patch version standard. Each push to `master` that changes the code builds a new patch version; minor and major bumps are chosen when running the deploy workflow by hand.

Major version is used to denote any API/breaking changes.

Minor and patch versions are used to denote any code/dependency changes that do not break anything.

Tags:
- `latest` will always be the most recent release image.
- `x.y.z` will be a specific image.
- `dev` is the most recent image built from the dev deploy workflow (or the latest release).

The major version between Worker and Server _should_ remain consistent.

You can view all tags on [Dockerhub](https://hub.docker.com/r/duckautomata/archived-transcript-server/tags)

### Running with Docker
The easiest way to run the docker image is to
1. clone this repo locally
2. create `config.yaml` from the example config file, adding in your specific configurations.
3. then run `docker compose up -d`

`docker-compose.yml` joins the external `stack-net` network (create it with `docker network create stack-net`, or change the network to match your setup) and mounts `config.yaml` and `tmp/` into the container.

If there are permission errors and the container cannot write to tmp/, then you first need to run `sudo chmod -R 777 tmp` to give the container permissions.

Logs and current state are stored in the `tmp/` folder outside the container. Because of this, state is not lost on restart.

**Note**: the docker container and the source code use the same `tmp/` folder to store runtime data. Because of this, you are required to run either or, but not both. If you want to run both development and a docker image, then use separate folders.

### Metrics
This project uses Prometheus to aggregate server metrics, served at `/metrics`.

| Metric | Labels | What it measures |
| --- | --- | --- |
| `at_http_requests_total` | `route`, `code` | Requests handled. `route` is the matched pattern, such as `GET /transcript/{id}`; `unmatched` and `OPTIONS (preflight)` cover the rest. `code` 499 means the client disconnected. |
| `at_http_request_duration_seconds` | `route` | Request duration histogram. |
| `at_http_requests_in_flight` | | Requests being handled right now. |
| `at_query_timeouts_total` | `route` | Requests cut off by the 60 second query timeout. |
| `at_transcripts` | | Transcripts in the database. |
| `at_database_size_bytes` | | Database file plus write-ahead log. |
| `go_sql_*` | `db_name="transcripts"` | Connection pool usage and waits. |

The standard Go runtime (`go_*`) and process (`process_*`) metrics are exported as well.

Grafana dashboards for these metrics are in `grafana/`. Import them in Grafana (Dashboards → New → Import) and pick your Prometheus data source; the `Job` variable at the top selects the Prometheus job that scrapes this server.

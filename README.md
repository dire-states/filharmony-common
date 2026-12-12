# filharmony-common

> **Experimental.** Built for a private test network. Not audited. It can lose funds and sectors, and nothing about its interfaces is stable. Do not use it on mainnet.

The shared Go library of the filharmony miner assembly, and the `fhctl` CLI. It is the only thing the other repos import from each other, through `replace github.com/dire-states/filharmony-common => ../common` in their `go.mod`: the repos must be checked out next to each other (see the layout in the `filharmony` repo's README).

The assembly is several independent daemons, each in its own repo next to this one:

| Repo | Per miner | Does |
|---|---|---|
| `wdpost` | 1 | Window PoSt for every deadline, fault recovery |
| `winpost` | 1 | Elections and block production |
| `sealer` | 1..n | Sector state machine and fm-* sealing jobs on its host; the admin sealer also creates the miner |
| `nisealer` | 0..n | Seals NI-PoRep sectors on its own and sends nothing to the chain; `filharmony-nicommit` commits them |
| `mcp`, `web` | any | Front ends; hold no miner state |

The proving work is done by the fm-* binaries from `../../filosophy`.

## Packages

| Package | |
|---|---|
| `lotus` | Hand-written Lotus JSON-RPC client and the chain types it decodes |
| `actors` | Actor params (go-state-types `builtin/v19`, network version 29) and method numbers |
| `election` | Ported from Lotus and kept identical; tested against Lotus golden files |
| `fil` | FIL parse/format |
| `config` | Strict TOML loading, path resolution, the `[node]`, `[wait]` and `[control]` sections |
| `chain` | Node checks, push/wait/resume, the target allowlist (the methods a daemon needs on our actor, or the power actor for CreateMiner; never anything else, and never a method that changes the actor's owner, worker or beneficiary) |
| `store` | Atomic JSON files, JSON line logs, the per-state-dir flock |
| `runner` | Runs fm-* binaries and keeps a job record per run. `[tasks] env` in a daemon's config (`config.Tasks`) adds variables to their environment |
| `post` | Sector lookup across sector dirs, PoSt proof decoding, the head watcher, duty switches |
| `control` | Control protocol v1, server and client |
| `testchain` | A fake Lotus node for every repo's tests |

## Control protocol v1

Every daemon serves it, and every front end speaks it.

**Transport.** HTTP over TCP (`listen = "127.0.0.1:8701"`) or a unix socket (`listen = "unix:///path/x.sock"`, mode 0600). It is plain HTTP: listen on another interface only on a network you trust with the token. A front end reaches a daemon over `http://` on loopback, over `https://`, or over `http://` to a private address when its endpoint sets `allow_lan_http = true`.

**Auth.** Every request carries `Authorization: Bearer <token>`. The daemon reads its token from `[control] token_file`; a token file that its group or others can read is refused. A request without the right token gets `401 {"error":"unauthorized"}`. Tokens are never logged or returned.

**Endpoints.**

| Request | Reply |
|---|---|
| `GET /v1/status` | `{"component", "name", "version", "protocol": 1, "listen", "started_at", "uptime", "healthy", "problems": [...], "detail": {...}}` |
| `GET /v1/tools` | `[{"name", "title", "desc", "kind", "destructive", "input_schema"}]` |
| `POST /v1/call/{tool}` with the arguments as a JSON object (≤ 1 MiB) | `200 {"result": ...}`; `404 {"error"}` for an unknown tool; `422 {"error"}` when the tool refused or failed (unknown or malformed arguments included); `413 {"error"}` for arguments over 1 MiB; `400 {"error"}` when the body could not be read |

`kind` is `read` (changes nothing), `local` (the daemon's own state or jobs, nothing on chain) or `spends` (sends a chain message that moves funds; front ends ask first). `destructive` (present when true) marks a tool that deletes files or stops a duty; front ends ask before those too. `input_schema` is a JSON Schema inferred from the tool's Go input type.

**Messages.** A tool that pushes a chain message returns its CID and a status (`included`, `failed`: on chain with a non-zero exit code, `pending`: not seen on chain yet, `dropped`: pushed earlier, but neither on chain nor in the node's message pool any more), never an error, once the message is pushed. Calling it again while pending waits for the recorded message instead of sending a second one; only a dropped message is sent again, by the call after the one that reported it. A push is not abandoned when its caller goes away: the message is pushed and its CID recorded regardless.

**Client errors** (package `control`): `*UnreachableError` (no connection), `*NotConfiguredError` (the front end's config names no such daemon), `*ToolError` (the daemon answered with an error).

## Build and test

Needs Go 1.27.3 or later and Linux (process groups, `/proc`, `flock`). The tests of the other repos also need the fm-* binaries built in `../../filosophy` and its 2 KiB proof params.

```sh
make        # bin/fhctl
make test   # go vet, go test -race
```

## fhctl

```sh
cp conf/ctl.example.toml run/ctl.toml    # then set the URLs, token files and actor
bin/fhctl status                         # every daemon, and the node
bin/fhctl tools                          # what can be called
bin/fhctl sector_list                    # call a tool; arguments as one JSON object
bin/fhctl -yes sector_remove '{"sector": 3}'
```

Tools that spend FIL, delete files or stop a duty ask first; `-yes` (before the tool name) skips the question.

## License

Dual-licensed under MIT or Apache-2.0, at your option. `election` is ported from Lotus; see `NOTICE`.

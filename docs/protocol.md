# The metadata plugin protocol

meta gets its data from **metadata plugins**. A plugin knows one provider (a website, an API, a database dump) and turns what the provider has into records in meta's [entry schema](schema.md). meta stores the records, merges providers, and serves the catalogue.

The protocol is the protobuf package `panelarr.metadata.v1` in [`proto/panelarr/metadata/v1`](../proto/panelarr/metadata/v1). It is Apache-2.0, like the Go SDK, so plugins can use any licence.

## Run modes

The same service, `MetadataPluginService`, is spoken in both modes:

| Mode | Who starts the plugin | Transport | When to use |
|---|---|---|---|
| **Managed** | meta starts the binary as a child process | gRPC on a local socket, after the [go-plugin](https://github.com/hashicorp/go-plugin) handshake | The plugin runs next to meta |
| **Standalone** | You do (`--listen :8903`), e.g. as its own container | **gRPC** over HTTP/2 (cleartext or TLS). Go SDK plugins also answer gRPC-Web and Connect (HTTP/JSON) | The plugin runs elsewhere, or is written in another language |

**Standard gRPC is the canonical protocol.** meta calls remote plugins over gRPC, and a plugin only has to speak gRPC. The Connect protocol (which also works over HTTP/1.1 and makes `curl` easy) is an extra that plugins built with the Go SDK get for free; no host may require it.

In standalone mode, protect the plugin with an API key: callers send `Authorization: Bearer <key>`. `GET /healthz` answers without a key, for container health checks.

Plugins for meta use ports from **8903** up by convention (meta itself uses 8901).

A plugin built with the Go SDK picks its mode by itself: when meta started it, the go-plugin handshake environment is set and it serves managed; otherwise it needs `--listen`.

## What a plugin declares: `GetInfo`

```text
id, name, version, description, homepage
provider        the key used in ExternalId.provider for the plugin's own records
protocols       ["panelarr.metadata.v1"]
ingestions[]    kind, limits, schedule hint, full snapshot?
capabilities[]  "titles", "people", "tags", "covers", "relations", "lookup_by_external_id", ...
common_services[] what the host can offer that the plugin can use
attribution     default attribution for its records
```

### Ingestion types

A plugin gets data to meta in one or more ways. The list is open: hosts ignore kinds they don't know, so new kinds don't break anyone.

| Kind | RPCs | What happens | Triggered by |
|---|---|---|---|
| `lookup` | `Search`, `Get` | Ask a provider API for a few records | meta, on demand (a user action, a stale record) |
| `scrape` | `Search`, `Get` | Same, but by fetching and parsing pages | meta, on demand |
| `dump` | `Sync` | Download a full snapshot, verify it, read it, stream every record | meta's schedule or a manual run |
| `delta` | `Sync` | Stream only what changed since a cursor | meta's schedule, more often than dumps |

`full_snapshot` on an ingestion (and on `SyncStarted`) means the run lists **every** record the provider has. After such a run, meta marks records it didn't see as removed (it keeps them, so links still work).

### Limits

Each ingestion type carries its limits: rate limits per operation (`search`, `get`, `sync`, or `*`) and a concurrency cap. meta enforces them centrally, and plugins should enforce them too. Two layers keep a provider safe even when one is misconfigured.

### Common services

A plugin can list services the host offers that it can use, e.g. `network_profile` or `solver`. The list is open. A plugin must still work without optional services.

### Network profiles (`network_profile`)

A plugin that declares `network_profile` receives a **network profile** with `SetNetworkProfile`: when the host connects to it, and again whenever the admin changes the profile in effect for that provider (see meta's [integrations](integrations.md)). An unset profile means a direct connection with the plugin's own defaults. meta sends one plugin one profile at a time, the newest last, and waits at most 30 seconds for the answer. A call made after a change waits for the plugin to take the new profile, and fails if it doesn't, so nothing runs on the old one. A handover or setup that fails while a call waits fails that call too, even after several changes in a row: it isn't made to wait for another try. Calls and syncs that already run go on. If a handover fails (the plugin rejects the profile or doesn't answer, or meta can't read it), meta doesn't use the plugin: it drops the connection, ends the calls and syncs running on the plugin (such a sync counts as failed), reports the plugin as down with the reason, and connects again later. A plugin must not apply a profile once its `SetNetworkProfile` call has been cancelled or has passed its deadline: meta has given up on it and may already have sent a newer one.

| Field | What the plugin must do |
|---|---|
| `proxy` | Send every request through it: `http://`, `https://` or `socks5://`, with `username`/`password` |
| `solver` | When a site answers with an anti-bot challenge, get clearance from this FlareSolverr/Byparr endpoint (through the same proxy), then retry |
| `rate_limit`, `concurrency` | Go no faster, for the whole provider or per target host |
| `user_agent` | A fixed value, a random desktop browser, or the solver's user agent |
| `headers` | Add them to every request |
| `timeouts` | Connect, read and whole-call timeouts |

The profile can carry a proxy password, so remote plugins should be reached over a private network or TLS. In Go, `sdk/httpx` implements all of it (see [writing a plugin](writing-a-plugin.md#network-profiles)).

## Settings

`GetSettingsSchema` returns a JSON Schema (draft 2020-12). meta stores the values an admin enters and sends them with `SetSettings` after it starts or connects to the plugin, and whenever they change. `SetSettings` validates them, applies defaults and returns what is in effect. The SDK's `sdk/settings` package does the validation.

## Restarts and instances

A plugin keeps the settings and the network profile it was sent in memory, unless it stores them itself. A host can tell that a plugin was restarted and set it up again:

1. `HealthResponse.instance_id` identifies the run of the plugin. It changes whenever the plugin starts and stays the same while it runs.
2. The host names it on its calls in the request header (gRPC metadata) `panelarr-expect-instance`. It takes the ID from `Health`, sends the settings, then the network profile, then its normal calls, all naming that ID.
3. A plugin whose current ID is another refuses the call before doing anything, with `failed_precondition` and a `google.rpc.ErrorInfo` whose reason is `INSTANCE_CHANGED` (domain `panelarr.plugin`).
4. The host then asks `Health`, sets the plugin up again and can repeat the call: the refused one did nothing.

A plugin must follow these rules:

- Fill in `instance_id` in every `Health` answer, with a new random value at every start.
- An ID is 1 to 128 visible ASCII characters (`!` to `~`), without spaces or commas, so that it arrives unchanged as a header value.
- Check the header on every method, unary and streaming, except `Health` and `GetInfo`, which are never checked.
- A call without the header is not checked.
- A call with the header runs only if every value of it is the current ID. An empty value is refused, and so are several values unless all of them are the current ID.
- The current ID is the one in the latest `Health` answer, and only that one: once a new ID has been given, calls naming an older one are refused. When `Health` calls overlap, the answer to a call that began earlier does not replace the ID given to a call that began later.
- A plugin that forwards to a backend, and builds its ID from the backend's, returns the same refusal itself when it notices that the backend restarted, as long as the call has done nothing.

The Go SDK adds a random `instance_id` per process (a plugin that sets its own keeps it, and has to follow the form above) and checks the header before the plugin's code runs. It learns of a new ID only through `Health`, so a forwarding plugin that notices the restart of its backend earlier returns `plugin.ErrInstanceChanged()`. In a host, `client.ExpectInstance(ctx, id)` names the instance and `plugin.IsInstanceChanged(err)` recognises the refusal.

meta does this for every plugin:

- It sets a plugin up in the order above each time it connects, and starts again when the plugin restarts meanwhile. The health it shows is the one the plugin reports after that.
- Every lookup, search and sync names the instance. When a restarted plugin refuses one, meta sets the plugin up again and repeats the call once. Calls that arrive meanwhile wait for the same setup.
- A health check (once a minute) or a profile change that finds another `instance_id` sets the plugin up again too.
- If the setup fails, the provider is reported down with the reason, nothing is sent to it, and lookups and syncs still running on an earlier connection end with an error.
- A plugin that gives no `instance_id` works too, but meta can't tell when it restarts between two connections. It logs a warning when such a plugin is given a proxy.

`Health` has to answer before the settings are sent, with a status rather than an error when they are missing.

Two limits:

- **Several copies of one plugin behind one address are not supported.** Each has its own ID and its own settings and profile.
- **A plugin that takes network profiles makes no requests before the host has sent the network profile.** That includes while it answers `Health` and `GetInfo`, which come before the profile. So nothing leaves it before it has been set up.

## Sync streams

`Sync(SyncRequest{kind, cursor, force})` returns a stream of events:

```text
started      first event: kind, snapshot id/time, expected count, full_snapshot, unchanged
progress     work before or between records (download bytes, ...)
upsert       one ProviderEntry
removed      the provider no longer has a record
merge        the provider merged record A into record B
checkpoint   meta may commit everything before this point; carries a cursor
notice       a warning or error for the admin, recorded with the run
finished     last event: totals and the cursor for the next run
```

Rules (the conformance harness checks them):

1. `started` comes first and `finished` last. Nothing follows `finished`. Work that happens before the first record (a download, a checksum) is reported with `progress` events **after** `started`; a plugin that only learns the record count later sends `expected_count` 0 and gives the count as the `total` of a `read` progress event.
2. Every upsert's `ref.provider` is the plugin's `provider`, its ID is not empty, and it appears once per run.
3. A checkpoint's `count` is the number of record events (upserts, removals, merges) sent so far.
4. `finished` totals match what was sent. `expected_count`, when set, should equal upserts plus skipped records.
5. If the cursor in the request shows nothing changed (e.g. the same dump), the plugin may send `started{unchanged: true}` and `finished` with no records. `force` makes it send everything anyway.

meta commits at each checkpoint. If a run fails, what was committed stays.

## Errors

Errors carry a gRPC/Connect status code. The SDK's `plugin.Error` adds a retry hint (`google.rpc.RetryInfo`) for rate limits:

| Code | Meaning |
|---|---|
| `not_found` | The provider has no such record |
| `invalid_argument` | Bad request or settings |
| `unimplemented` | The plugin doesn't support the call |
| `resource_exhausted` | The provider rate-limited the plugin; retry after the hint |
| `unavailable` | The provider can't be reached right now |
| `failed_precondition` | The plugin isn't configured yet, or the call names another [instance](#restarts-and-instances) (reason `INSTANCE_CHANGED`) |

## Checking a plugin

`sdk/conformance` runs a plugin through `GetInfo`, the settings calls, `Health`, a full `Sync`, and `Get`/`Search` where declared, and reports every rule it breaks. For a plugin that gives an `instance_id` it also checks the ID's form and that every method but `Health` and `GetInfo` refuses a call naming another instance (`Sync` is left out with `SkipSync`; a method the plugin doesn't declare may answer `unimplemented`). Use it from your plugin's tests:

```go
conformance.Run(t, client.InProcess(myPlugin), conformance.Options{})
```

`client.Managed(path, ...)` and `client.Remote(url, ...)` give the same client for a built binary or a running service.

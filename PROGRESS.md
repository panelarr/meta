# Progress

The plan for the first version of meta and its first plugin, [meta-mangabaka](https://github.com/panelarr/meta-mangabaka). Each slice works end to end, has tests, and ends with `make check` green in every repo it touches.

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Scaffold both repos (Makefile, lint, CI with Postgres, community files, docs) | meta, meta-mangabaka | `chore/repo-scaffold` | done |
| 2 | Plugin protocol + meta API protos, Go plugin SDK (managed + standalone), conformance harness | meta | `feat/proto-metadata-v1` | done |
| 3 | Database: goose migrations for the entry schema, sqlc queries, pgx pool, tests on real Postgres | meta | `feat/db-entry-schema` | done |
| 4 | MangaBaka `dump` ingestion: download, checksum, zstd, SQLite read, mapping, merges, checkpoints | meta-mangabaka | `feat/dump-ingest` | done |
| 5 | Ingest: plugin host, scheduler, batched upserts, merged entries, merges, removals, sync runs | meta | `feat/ingest` | done |
| 6 | API: browse, search (Postgres FTS + trigram), get, external lookup, admin, OpenAPI | meta | `feat/api-catalog` | done |
| 7 | MangaBaka `lookup`: search/get through the API within its rate limits | meta-mangabaka | `feat/api-lookup` | done |
| 8 | Images, compose example, quick starts, docs | meta, meta-mangabaka | `feat/image-and-docs` (meta-mangabaka), `feat/image-and-compose` (meta) | done |

## Admin: clients, integrations and admin UI

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Clients and auth: admin token, scoped client keys (`catalog:read`, `admin`), `MetaClientsService` | meta | `feat/admin-clients` | done |
| 2 | Integrations: solvers, network profiles, default, per-provider assignments, secrets encrypted at rest | meta | `feat/admin-integrations` | done |
| 3 | `SetNetworkProfile` in the plugin protocol, SDK HTTP client from a profile, meta-mangabaka uses it | meta, meta-mangabaka | `feat/network-profiles` | done |
| 4 | Admin UI (React SPA) served at `/` | meta | `feat/admin-ui` | done |
| 5 | Observability: Prometheus metrics (syncs, plugin calls, search latency, API requests), off the public port by default; detailed health for the admin | meta | `feat/observability` | done |
| 6 | Image and docs | meta | `feat/image-and-docs` | done |

## Fixes after GOAL-0003

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Tag identity by kind and path, tag filters, filter layout, Panelarr branding | meta, meta-mangabaka | `fix/tag-identity` | done |
| 2 | A full database disk fails a sync with a clear message | meta | `fix/db-size` | done |

## Jobs page (GOAL-0008)

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Jobs API (shared contract), job runs, syncs as jobs, rebuild and stale-refresh jobs, admin Jobs page | meta | `feat/jobs-page` | done |

## Search engines (GOAL-0006)

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Outbox, indexer, rebuild with atomic swap, fallback, conformance suite; Typesense and Meilisearch; facets; admin settings; jobs; compose profiles; docs; benchmarks | meta | `feat/search-outbox` | done |

## Duplicates (GOAL-0004)

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Candidates (title keys, similar titles, shared IDs; scoring), curator merge, review API, optional decision models (OpenAI Decisions, TypeSafe, Clef), job, admin page, docs, scale test | meta | `feat/duplicates-candidates` | done |
| 2 | Job that merges every pair the decision model rated above a chosen percentage (groups, dry run by default); `max_pairs` and `max_tokens` per run of the duplicates job | meta | `feat/meta-merge-rated-duplicates` | in review |

## Network profiles from Panelarr (GOAL-0016)

Most of it was already built: pushed profiles per provider (kept in the database, pushed > assigned > default), `SetNetworkProfile` to plugins that declare `network_profile`, `httpx` in the SDK, and the plugins' common services in `ListProviders` / `ListAssignments`.

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | Read back pushed profiles (redacted) with their time; `doh_url` in profiles and DNS over HTTPS in `httpx`; docs on pushed profiles staying until the host removes them | meta | `feat/integrations-pushed-readback-doh` | done |
| 2 | Pushed profiles in the admin's Integrations page, with "Remove pushed profile"; DNS over HTTPS for meta's own profiles | meta | `feat/admin-pushed-profiles` | done |

## Jobs that can't run now

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | `Job.disabled_reason` (shared jobs contract): RunJob refuses with JOB_DISABLED, the schedule doesn't fire; search index jobs on PostgreSQL alone, stale refresh with no lookup provider; admin shows the reason | meta | `feat/jobs-disabled-reason` | done |

## Restarted plugins

| # | Slice | Repo | Branch | State |
|---|---|---|---|---|
| 1 | `instance_id` in Health and the `panelarr-expect-instance` check in the SDK, client support, conformance, docs | meta | `feat/meta-plugin-instance-check` | done |
| 2 | The host names the instance on every call, sets a restarted plugin up again before the next one, and ends what runs when that fails; the proxy password is hidden whatever the case of its URL escapes | meta | `fix/meta-plugin-restart-setup` | done |

## Next

Waiting for the next goal.

## Notes

- Until meta publishes tagged versions, meta-mangabaka builds against a local meta clone (see its CONTRIBUTING).

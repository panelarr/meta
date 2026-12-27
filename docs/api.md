# The meta API

meta serves one API on one port (default `:8901`) in several protocols:

| Protocol | For | Example |
|---|---|---|
| **REST/JSON** | browsers, scripts, `curl` | `GET /v1/entries?sort=SORT_FIELD_RATING` |
| **gRPC** | services (the canonical protocol between Panelarr services) | `panelarr.meta.v1.MetaService/Browse` |
| gRPC-Web, Connect | web clients | `POST /panelarr.meta.v1.MetaService/Browse` |

The protos are the contract: [`proto/panelarr/meta/v1`](../proto/panelarr/meta/v1). The OpenAPI 3.1 document is generated from them, committed at [`gen/openapi/meta.openapi.yaml`](../gen/openapi/meta.openapi.yaml), and served at `GET /openapi.yaml`. gRPC server reflection is on, so `grpcurl` can list the services.

## Authentication

Every call sends a bearer token: `Authorization: Bearer <token>` (gRPC: `authorization` metadata). `/healthz`, `/readyz` and `/openapi.yaml` need none.

| Credential | Looks like | Access |
|---|---|---|
| **Admin token** | `mta_…` or your own | Everything. From `META_ADMIN_TOKEN`, or generated on first start and printed once (see [configuration](configuration.md#admin-token)) |
| **Client API key** | `mtk_…` | The client's scopes |
| Key from the `api_keys` setting | anything | Everything. **Deprecated**: create clients instead |

### Clients and scopes (`MetaClientsService`)

Each caller (a Panelarr server, a script) gets its own **client** with an API key and scopes. Keys are shown once, when created or rotated, and stored only as hashes.

| Scope | Allows |
|---|---|
| `catalog:read` | `MetaService`: browse, search, entry details, lookups, tags |
| `metrics:read` | `/metrics` when it's served on the API port |
| `admin` | Everything, including `MetaAdminService`, `MetaClientsService` and gRPC reflection |

Anything not listed needs `admin`. A missing or wrong token gets `unauthenticated` (HTTP 401), a missing scope `permission_denied` (403).

| Call | REST | What |
|---|---|---|
| `WhoAmI` | `GET /v1/whoami` | Who the token belongs to (any valid token) |
| `ListClients` | `GET /v1/admin/clients` | Clients with key prefix, created, rotated and last-used times; never keys |
| `CreateClient` | `POST /v1/admin/clients` `{"name", "scopes"}` | Returns the key, once |
| `UpdateClient` | `PATCH /v1/admin/clients/{client_id}` | Rename or change scopes; the key stays |
| `RotateClientKey` | `POST /v1/admin/clients/{client_id}/rotate` | New key, once; the old one stops working at once |
| `DeleteClient` | `DELETE /v1/admin/clients/{client_id}` | The key stops working at once |

```sh
curl -X POST -H "Authorization: Bearer $META_ADMIN_TOKEN" \
  -d '{"name": "library", "scopes": ["catalog:read"]}' http://localhost:8901/v1/admin/clients
```

## Catalogue (`MetaService`)

| Call | REST | What |
|---|---|---|
| `Browse` | `GET /v1/entries` | List entries with filters and a sort order, for discovery pages |
| `Search` | `GET /v1/search?query=…` | Find entries by title (every language, alternative titles) and by people |
| `GetEntry` | `GET /v1/entries/{id}` | Full details with provenance and attribution |
| `LookupExternal` | `GET /v1/lookup/{provider}/{external_id}` | The entry for another site's ID, e.g. `/v1/lookup/anilist/30013` |
| `ListTags` | `GET /v1/tags?genres_only=true` | Tags and genres with entry counts, for filter menus. `query` finds them by name or path, `tags_only` leaves genres out |
| `ListLanguages` | `GET /v1/languages` | Original and title languages in the catalogue with entry counts |

### Filters and sorting

Browse and Search take the same filter. In REST, nested fields use dots and repeated fields repeat the key:

```sh
curl -H "Authorization: Bearer $KEY" \
  'http://localhost:8901/v1/entries?filter.types=ENTRY_TYPE_MANHWA&filter.genres=Romance&filter.statuses=ENTRY_STATUS_COMPLETED&filter.yearFrom=2015&sort=SORT_FIELD_RATING&pageSize=24'
```

| Filter | Matches |
|---|---|
| `genres` | any of the genres |
| `tags` | **all** of the tags |
| `exclude_tags` | none of the tags or genres |
| `types`, `statuses`, `content_ratings` | any of the values |
| `languages` | original language, any of them (`ja`, `ko`, …) |
| `year_from`, `year_to` | start year, inclusive |
| `title_languages` | has a title in one of the languages |
| `include_inactive` | also merged and removed entries |

Genres and tags are given by key or by name. A key names one tag exactly: `genre/fantasy` is the genre, `tag/settings/fantasy` is the tag "Fantasy" under "Settings". A name matches every tag of that name, whatever its parent. `ListTags` and `GetEntry` return each tag's `key` and `path` (its parents, root first).

Sorts: `SORT_FIELD_POPULARITY` (Browse default), `RATING`, `UPDATED`, `YEAR`, `TITLE`, and `RELEVANCE` (Search default). `reverse` flips the order. Paging: `page_size` (1–100, default 24) and the opaque `next_page_token`. `total_size` counts every match. Search considers the best 1,000 title matches and 1,000 name matches.

`language` (BCP 47) picks display titles: an entry with a primary title in that language shows it, others keep their default title.

`facets: true` asks for counts per filter value; `Browse` and `Search` then return `facets` (`field`, and `values` with `value` and `count`, most frequent first) when the search backend has them, and none with PostgreSQL ([search](search.md#browsing-and-facets)).

`no_providers` is true when meta has no metadata plugins configured, so an empty page means "nothing set up yet", not "nothing matched".

### Entries

An entry merges what every provider knows about one work. Alongside the data it carries:

- `sources`: the provider records behind it, each with its **attribution** (shown wherever the data is used), when meta fetched it and when the provider last changed it;
- `field_sources`: which provider each field came from (or `manual` for curator locks);
- `stats`: each provider's numbers, kept apart because they aren't comparable.

IDs of entries that were merged into another keep working: `GetEntry` returns the surviving entry and says so in `redirected_from`. When an entry's provider records are older than `ingest.stale_after`, reading it triggers a background refresh through providers that support lookups.

`LookupExternal` first checks the IDs meta knows. If none matches (or `refresh=true`), it asks the provider's plugin, then any plugin that can resolve other sites' IDs, stores what comes back and returns the entry.

Several entries can carry the same ID, for example two editions that a provider keeps apart and that both name the same record at another site. `entry` is one of them, and `other_entries` lists the other active ones (at most 4; `more_entries` says there are still more). When `other_entries` isn't empty the ID doesn't say which work is meant, so a caller shouldn't pick by itself. Entries that were merged count as the entry they were merged into. This lists what meta has stored: an ID it had to ask a plugin for gives the entries known after storing the answer.

When the ID leads to no stored entry, the error says whether it was looked for:

| Answer | Meaning |
|---|---|
| `not_found` | The provider of the ID answered that it doesn't have it; or every plugin that can look it up did (an invalid or unsupported ID counts); or no plugin can look it up |
| `unavailable` | A plugin that may know the ID couldn't be asked: it is down, stopped, timed out, is rate limiting (with a `google.rpc.RetryInfo` detail when it says how long) or failed. Ask again later |

A plugin says which sites' IDs it resolves only as a whole (the `lookup_by_external_id` capability), not site by site, so while such a plugin is down every unknown ID of another site is `unavailable`. A plugin that meta has never reached could be one, and counts as one.

## Administration (`MetaAdminService`)

| Call | REST | What |
|---|---|---|
| `ListProviders` | `GET /v1/admin/providers` | Plugins, what they support, health, last runs, record counts |
| `RunSync` | `POST /v1/admin/providers/{provider}/sync` with `{"kind": "dump", "force": false}` | Start a sync now; returns the run at once (409 if one is running) |
| `ListSyncRuns` | `GET /v1/admin/sync-runs?provider=…` | Runs, newest first |
| `GetSyncRun` | `GET /v1/admin/sync-runs/{id}` | One run: status, counts, progress, notices, error |
| `GetHealth` | `GET /v1/admin/health` | Database, search backend and every plugin, with status, latency and details ([observability](observability.md)) |
| `RefreshEntry` | `POST /v1/admin/entries/{id}/refresh` | Fetch fresh records for one entry from providers that support lookups |

## Jobs (`MetaJobsService`)

Every background job and its runs, with the same messages and paths as the other Panelarr admins ([jobs contract](https://github.com/panelarr/knowledge/blob/main/contracts/jobs.md)). Admin scope only.

| Call | REST | What |
|---|---|---|
| `ListJobs` | `GET /v1/admin/jobs` | Every job: schedule, running, current run, last run, next run, params, group, and why it can't run now (`disabled_reason`) |
| `GetJob` | `GET /v1/admin/jobs/{job_id}` | One job |
| `ListJobRuns` | `GET /v1/admin/jobs/{job_id}/runs?status=JOB_RUN_STATUS_FAILED&pageSize=20` | A job's runs, newest first |
| `GetJobRun` | `GET /v1/admin/job-runs/{run_id}` | One run with params, counts, notes (at most 200) and progress |
| `RunJob` | `POST /v1/admin/jobs/{job_id}:run` with `{"params": {"force": "true"}}` | Start a run now; returns it at once. 409 `already_exists` with a `JobAlreadyRunning` detail and a `google.rpc.ErrorInfo` (reason `ALREADY_RUNNING`, `metadata.current_run_id`) when it is running; 400 `failed_precondition` with a `google.rpc.ErrorInfo` (reason `JOB_DISABLED`, `metadata.job_id`) when it can't run now. A param with `choices` takes one of them (`string`) or any of them (`string_list`) |
| `CancelJobRun` | `POST /v1/admin/job-runs/{run_id}:cancel` | Stop a run; what it committed stays. 400 `failed_precondition` when the job can't be cancelled or the run isn't running in this meta process |

| Job | Params | What |
|---|---|---|
| `sync.<provider>.<kind>` | `force` | A provider's dump or delta sync. Its runs are the sync runs of `ListSyncRuns`; one sync per provider runs at a time |
| `rebuild-entries` | | Rebuild every entry from the stored records. Runs at startup when an upgrade queued it (trigger `startup`) |
| `search-rebuild` | | Build a new search engine index and swap it in. Runs on its own (trigger `startup` or `system`) on first use, after a document schema change and when too many changes pile up |
| `search-indexer` | | Apply every waiting entry change to the search engine now |
| `duplicates` | `full`, `judge`, `max_pairs` and `max_tokens` (defaults `duplicates.judge.max_pairs` and `.max_tokens`) | Find pairs of entries that are probably the same work; rate the best with the decision model when it is on, within the two limits |
| `merge_duplicates` | `min_same` (50 to 100, default `95`), `dry_run` (default `true`), `expect_merged` (optional) | Merge the open pairs the decision model rated as the same work with at least `min_same` percent, or only count them ([rules and counts](duplicates.md#merging-rated-pairs)). Can't be undone |
| `stale-refresh` | `limit` (default `jobs.stale_refresh.limit`) | Look up again the entries whose records are older than `ingest.stale_after`, oldest first, from providers that support lookups |

Job IDs match `^[a-z0-9][a-z0-9._-]*$`: a `:` would read as the custom verb in `…:run`. Runs record their trigger (`schedule`, `manual`, `startup`, or `system` when meta started the run on its own while running) and, for manual runs, who started them (the admin, a client's name, or `cli`). A scheduled run that finds its job still running is recorded as `skipped`. `duplicates` and `merge_duplicates` never run at the same time: starting one while the other runs answers `ALREADY_RUNNING` with the other's run.

**Jobs that can't run now.** A job with a `disabled_reason` (a sentence for the admin) doesn't apply to the current setup: `RunJob` refuses it with `JOB_DISABLED`, its schedule doesn't fire and `next_run_at` is unset (`schedule` still shows what is configured). meta works the reason out on every request, so it follows the settings at once:

| Job | Can't run while |
|---|---|
| `search-rebuild`, `search-indexer` | PostgreSQL alone answers searches (no Typesense or Meilisearch): there is no index |
| `stale-refresh` | no provider can look records up (every provider dump-only); a provider meta hasn't reached yet counts as one that might |

A run that was already going on when the reason appeared finishes as usual. Each job keeps its newest `jobs.retention` finished runs. A run whose meta process stopped is marked failed ("interrupted") when meta starts again, unless another meta process on the same database still holds it.

## Duplicates (`MetaDuplicatesService`)

| Call | REST | What |
|---|---|---|
| `ListDuplicates` | `GET /v1/admin/duplicates?status=DUPLICATE_STATUS_OPEN&minScore=0.8&judgedOnly=true` | Pairs with both entries' summaries, score, signals and verdict, best first |
| `GetDuplicate` | `GET /v1/admin/duplicates/{id}` | One pair |
| `GetDuplicateRatingFilter`, `SetDuplicateRatingFilter` | `GET`, `PUT /v1/admin/duplicate-rating-filter` with `{"filter": {"maxContentRating": "CONTENT_RATING_EROTIC", "hideUnrated": false}}` | The [rating filter](duplicates.md#rating-filter) of the list and the duplicate jobs |
| `ConfirmDuplicate` | `POST /v1/admin/duplicates/{id}:confirm` with `{"keep": "a"}` | Merge the pair; `keep` is the entry that stays (empty: the more popular). Returns the entry. 503 `unavailable` when something else kept writing the entries for 30 seconds: try again |
| `DismissDuplicate` | `POST /v1/admin/duplicates/{id}:dismiss` with `{"note": "…"}` | Different works, for good |
| `ReopenDuplicate` | `POST /v1/admin/duplicates/{id}:reopen` | Take a dismissal back |
| `GetDecisionJudge`, `PutDecisionJudge`, `TestDecisionJudge`, `ResetDecisionJudge` | `/v1/admin/decision-judge` (`:test`, `:reset`) | The optional decision model; the key is never returned |

Pairs are found by the `duplicates` job; the `merge_duplicates` job confirms rated pairs in bulk, with `decided_by` `automatic (merge_duplicates)`. See [duplicates](duplicates.md).

## Search engine (`MetaIntegrationsService`)

| Call | REST | What |
|---|---|---|
| `GetSearchEngine` | `GET /v1/admin/search-engine` | The backend in force, where its settings come from (`config` or `admin`), and its state: capabilities, reachable, index ready, documents, last build, changes waiting and their lag, errors. The API key is never returned (`has_api_key`) |
| `PutSearchEngine` | `PUT /v1/admin/search-engine` with `{"settings": {"backend": "typesense", "url": "http://typesense:8108", "api_key": "…"}}` | Save settings (they win over the configuration file) and switch at once; an empty `api_key` keeps the stored one. A new index builds in the background |
| `TestSearchEngine` | `POST /v1/admin/search-engine:test` | Reach an engine with the given settings without saving them |
| `ResetSearchEngine` | `POST /v1/admin/search-engine:reset` | Forget the admin's settings and use the configuration file's |

See [search](search.md).

## Errors

Errors use gRPC/Connect codes; REST maps them to HTTP statuses (`invalid_argument` → 400, `unauthenticated` → 401, `not_found` → 404, `already_exists` → 409, `resource_exhausted` → 429, `unavailable` → 503).

When a call fails because a provider's plugin can't be reached (`RunSync`, `RunJob` of a sync job, `LookupExternal` when that plugin may know the ID, see [Entries](#entries)), the answer is `unavailable` with a `google.rpc.ErrorInfo` detail: reason `PROVIDER_UNAVAILABLE`, domain `panelarr.meta`, and the provider in `metadata.provider`. A client can tell it apart from meta itself being unreachable, which gives no answer at all. Before a sync starts, meta asks the plugin for its health (waiting up to 5 seconds), so a plugin that stopped after meta connected to it is refused this way too, and no run is recorded. `RefreshEntry` doesn't fail: it lists each provider that couldn't be asked in `failed`.

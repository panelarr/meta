# Duplicates

meta links a provider record to an entry when they share an ID, and never joins two active records of the **same** provider: that provider says they are different works. Providers do list some works twice, though, and works without IDs in common can't be linked automatically. The **duplicates** job finds entries that are probably the same work but aren't linked, and keeps them for a curator under **Duplicates** in the admin. Nothing is merged until a curator confirms a pair or starts the job that [merges rated pairs](#merging-rated-pairs).

## Finding pairs

The job compares the active entries that changed since its last successful run (every entry with `full`) with their likely partners:

- **Title keys.** A title's key is its normalized words without articles and particles ("the", "a", "no", "de", …), with a plural "s" and doubled vowels of romanizations folded, in sorted order: "The Lantern Keepers" and "lantern keeper", or "Shingeki no Kyoujin" and "Kyojin Shingeki", share a key. An index keeps keys up to date; a key shared by more than 50 titles ("love", "untitled") is too common to pair on.
- **Similar titles.** Runs that look at no more than 5,000 entries (the usual daily run) also compare primary titles by trigram similarity. That costs tens of milliseconds per title in a large catalogue, so large runs (the first one, or `full`) leave it out.
- **IDs at other sites.** Two entries that report the same AniList or MyAnimeList ID, for example.

Each pair is scored from 0 to 1:

| Evidence | Effect |
|---|---|
| Best title similarity (1 for the same normalized title) | up to 0.5 |
| People in common (half of the smaller side is enough) | up to 0.2; none in common when both credit people: −0.15; unknown: neutral |
| Year (same, ±1, ±3) | up to 0.12 |
| Type, original language | up to 0.1 and 0.08; unknown: neutral |
| The same ID at another site | +0.3 |
| Both from the same provider | −0.05, and flagged |

Pairs scoring at least `duplicates.min_score` (0.6) are kept, at most `duplicates.max_per_entry` (5) per entry. Pairs are never kept when the two are known to be different works: they report **different** IDs at another site, or one is a sequel, prequel, adaptation or other relation of the other. With `duplicates.skip_same_provider`, pairs of entries from the same provider only are skipped too (off by default: a provider's own duplicates are what this finds most).

A pair a curator confirmed or dismissed is never changed by later runs. Open pairs are updated as the entries change, and dropped when they no longer qualify or an entry is no longer active.

## Reviewing

**Duplicates** in the admin lists open pairs side by side: covers, titles, type, year, language, genres and sources, with the score and what it is made of. **Confirm** merges the two into one entry: choose the one that stays; every provider record of the other moves over (even of a provider the first already has), the other is retired, and its ID redirects, so links and lookups keep working. Titles of both records stay on the entry. **Dismiss** keeps them apart for good; **Reopen** takes a dismissal back.

## Rating filter

A server in front of meta can keep pairs above a content rating out of sight. `SetDuplicateRatingFilter` stores the highest rating (`safe`, `suggestive`, `erotic` or `pornographic`; none by default) and whether to leave out entries without a known rating. A pair is left out when **either** of its entries is outside the filter:

- `ListDuplicates` doesn't return it; `total_size` doesn't count it and `filtered_size` does. A request may bring its own `rating_filter`, used instead of the stored one.
- The duplicates job doesn't send it to the decision model, and merge_duplicates doesn't merge it. Both read the filter again before each pair they send and each group they merge, so a limit lowered during a run counts at once: a request already sent is answered, but a change waits for a merge that is being made, and nothing it leaves out is merged afterwards. The duplicates job still compares and keeps such pairs, so lifting the limit brings them back without a full run. Nothing is deleted.

`GetDuplicate`, **Confirm** and **Dismiss** by a pair's ID are not filtered: the server in front decides who may use them. Merging other pairs can still make a left-out pair moot, as any merge does.

meta holds a copy of a setting that belongs to whoever set it. If meta can't be reached when the setting changes, it keeps the old filter until that server sends it again, and scheduled runs use the old one until then.

## Decision model (optional)

After each run, a decision model can rate the best open pairs (score at least `duplicates.judge.min_score`, 0.7): the probability that the two are the same work, and whether they are the same work, related works (sequel, spin-off, adaptation) or different. Decision models answer with probabilities, not written reasons. Three APIs are supported:

| Kind | API | Default model |
|---|---|---|
| `openai` | OpenAI Decisions, `POST /v1/decisions` | `gpt-6-luna` |
| `typesafe` | TypeSafe, `POST /v1/systemone` | `jev-latest` |
| `clef` | Cloudflare Workers AI, the model's run URL | `clef` |

It is **off by default**: nothing is sent anywhere until it is turned on, in the configuration (`duplicates.judge`) or under **Duplicates → Decision model** in the admin (with **Test**, which asks about a made-up pair). Each pair sent includes both entries' titles, people, type, status, year, original language and a short description; with `covers`, also their cover images (OpenAI and Clef). The key is stored encrypted and never shown again.

Limits per run: `max_pairs` (200) and `max_tokens` (500,000 input tokens). They come from the configuration, and a run started by hand can set its own with the job's params of the same names, for example to rate a backlog of 5,000 pairs in one run (raise both). Pairs are rated one after the other; a run has no time limit and can be cancelled, and what was rated stays. Requests back off on 429, 503 and 529. When the model fails five times in a row, the run stops rating and says why; the next run goes on with the pairs that have no verdict yet. A model that declines to rate a pair has not failed: the run counts the pair in `judge_refused` (other errors are in `judge_failed`), notes it and goes on. A refused pair has no verdict; the refusal is remembered by the pair's content and the model, like a verdict, so later runs neither ask again nor give it one of their `max_pairs` places until an entry or the model changes. To ask again anyway, delete the rows of `duplicate_refusals`. The run shows how many pairs are done. A verdict is cached by the pair's content and the model, so an unchanged pair is never sent twice; when either entry changes, the pair is rated again.

An answer with no rating in it is a failure: nothing is stored, and a later run asks again. Versions before this one stored some of those as "0 % the same". Upgrading forgets every stored 0 % whose relation is not "different" and the next run asks about those pairs again. A wrongly stored 0 % with the relation "different" can't be told from a real one; to have them all asked again, delete them from the database and run the job:

```sql
DELETE FROM duplicate_verdicts WHERE (verdict->>'same')::float8 = 0;
UPDATE duplicate_candidates SET verdict = NULL WHERE status = 'open' AND (verdict->>'same')::float8 = 0;
```

## Merging rated pairs

The **merge_duplicates** job merges every open pair the decision model rated as the same work with at least a chosen percentage, instead of one by one. It never runs on a schedule. **A merge can't be undone**, so a run is a dry run unless told otherwise.

| Param | Default | What |
|---|---|---|
| `min_same` | `95` | Lowest rating to merge, in whole percent (50 to 100) |
| `dry_run` | `true` | Only count what would be merged; change nothing |
| `expect_merged` | none | The `merged` count of the dry run you agreed to. When a real run would merge another number of entries, it merges nothing and fails with both numbers. A dry run ignores it |

A pair qualifies when the model chose "same work", rated it at `min_same` or more, and neither entry has changed since. Qualifying pairs that share an entry form a group, which becomes one entry: the most popular one stays. The whole group stays open for a person when, for **any** two of its entries, even two that no pair connects:

- a curator dismissed them as different works (also when one of the two has been merged into an entry of the group since);
- they have a rating that doesn't qualify: too low, not "same work", or about an earlier version of an entry;
- they are related, or report different IDs at another site (the rules of [finding pairs](#finding-pairs), `duplicates.skip_same_provider` included);

or when the group has more than 5 entries.

Each group is checked again as part of its merge, with its entries, their provider records and their pairs locked, and merged completely or not at all. So a sync that changes an entry, or a person who dismisses a pair, at the same moment either comes first and counts, or waits for the merge and sees its result (dismissing then answers that the pair was already decided). While something else is writing one of the entries, the merge waits without holding anything, for up to 30 seconds; then the group fails. A group that fails is noted and the job goes on. Cancelling stops between groups; the next run continues with what is still open. The job and the duplicates job never run at the same time. Merged pairs are listed as confirmed, decided by `automatic (merge_duplicates)`, with the rating in the note.

| Count | What |
|---|---|
| `pairs`, `groups` | Qualifying pairs, and the groups they form |
| `merged_groups`, `merged` | Groups that became one entry, and entries merged into another (in a dry run: that would be) |
| `skipped_changed` | Pairs rated high enough whose entries have changed since; the duplicates job rates them again |
| `skipped_dismissed`, `skipped_rated_lower`, `skipped_related`, `skipped_conflicting_ids`, `skipped_same_provider`, `skipped_too_large` | Groups left for a person, by the first reason found; the run's notes name the first 100 |
| `skipped_above_limit` | Groups the [rating filter](#rating-filter) came to leave out while the run was under way. Pairs it left out from the start aren't counted |
| `failed` | Groups that could not be merged |

A real run right after a dry run gives the same counts, unless entries or pairs changed in between or a group fails. Clients that keep their own copies of entries should refresh them after a bulk merge, because the IDs of merged entries now redirect to the entry that stayed.

## Settings

| Key | Default | What |
|---|---|---|
| `duplicates.schedule` | none (manual only) | Cron expression (UTC) for the duplicates job |
| `duplicates.min_score` | `0.6` | Pairs scoring at least this are kept |
| `duplicates.max_per_entry` | `5` | Best pairs kept per entry |
| `duplicates.skip_same_provider` | `false` | Never pair entries of the same provider only |
| `duplicates.judge.enabled`, `.kind`, `.url`, `.model`, `.api_key` (`META_JUDGE_API_KEY`), `.covers` | off | The decision model; settings saved in the admin win |
| `duplicates.judge.min_score`, `.max_pairs`, `.max_tokens` | `0.7`, `200`, `500000` | Which pairs are rated, and caps per run |

## Scale

On a synthetic catalogue of 300,000 entries with 3,000 injected near-duplicates (a laptop, PostgreSQL in Docker), a full run took 17 seconds and an incremental run after 1% of the entries changed about 15 ms per entry. Full runs found the near-duplicates whose titles differ by an article or a plural, and missed those with an added subtitle ("…: Special Edition"), which incremental runs find by similarity.

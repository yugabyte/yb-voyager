# Known issues and limitations for exploratory rounds

The team's shared list of what exploratory rounds already hit, filed or not. A round that meets one records `KNOWN #N` (or `KNOWN, not filed`) and moves on. Every round adds its new findings here through a PR, so the next round by anyone starts from them.

## Open or documented, do not re-report

| Issue | What you will see | Flow |
|---|---|---|
| yb-voyager#3910 (closed as a documented limitation) | `date` / `timestamp` BC and `infinity` values stop `import data` with a date/time out-of-range error | live streaming |
| yb-voyager#3853 (closed, still reproduced on `0rc1.2026.12.1`) | unconstrained `numeric` loses trailing zeros (`1.500` becomes `1.5`); `float` `-0` becomes `0` | offline and live (numeric), live streaming (`-0`) |
| yb-voyager#3968, PR #3286 | assess-migration and analyze-schema report the `vector` extension as unsupported although recent YugabyteDB versions ship it | assess, analyze |

## Found by exploratory rounds

One row per finding. `not filed` means no issue exists yet: put the GitHub issue number or Jira key in when it is filed. When the fix ships, move the row to "Fixed".

| What you will see | Flow | Found | Issue |
|---|---|---|---|
| `timestamp(1)` to `timestamp(3)` values lose their fractional seconds on the target | live streaming | 2026-12-01 | DB-27507 (item 1) |
| `timestamp 'infinity'` is stored as a date in year 294247 | live streaming | 2026-11-30 | DB-27507 (item 2) |
| `numeric` `NaN` / `Infinity` arrive as NULL | live streaming | 2026-11-30 | DB-27507 (item 3) |
| An UPDATE setting a `real` / `double precision` column to `NaN` or `Infinity` stops `import data` with `column "nan" does not exist` | live streaming | 2026-11-30 | DB-27507 (item 5) |
| PostgreSQL 17 `'infinity'::interval` arrives as `00:00:00` | live streaming | 2026-12-01 | DB-27507 (item 4) |
| A `feature not supported` (SQLSTATE 0A000) COPY error is retried 10 times before failing | offline, live snapshot | 2026-11-30 | DB-27507 (item 6) |
| `import data` panics when the target becomes unreachable while it prepares the first INSERT for a table (rare, timing dependent) | live streaming | 2026-12-01 | DB-27507 (item 7) |
| With `--error-policy-snapshot stash-and-continue`, a target outage longer than the retry window stashes whole batches as errored rows | live snapshot | 2026-12-01 | DB-27507 (item 8), needs a developer's ruling on the intended behaviour |

## Fixed

| What it was | Issue | Fixed in |
|---|---|---|

## Not bugs

- `numeric` `NaN` / `Infinity` fail offline and in the live snapshot with a clean YugabyteDB error (`DECIMAL does not support NaN yet`). YugabyteDB limitation.
- PostgreSQL 17 `'infinity'::interval` fails offline and in the live snapshot with a clean `invalid input syntax` error. YugabyteDB is based on PostgreSQL 15.
- Nondeterministic ICU collations are reported by assess-migration and analyze-schema, and import schema then fails with a clean error.
- An XML declaration (`<?xml ...?>`) is dropped from `xml` values. Plain PostgreSQL `COPY` behaviour, the same PG to PG.
- Live migration refuses tables without `REPLICA IDENTITY FULL` and column types it cannot stream, with a message listing them. That is the guardrail working.
- A non-UTF8 source database is warned about at export; import then fails on invalid byte sequences.

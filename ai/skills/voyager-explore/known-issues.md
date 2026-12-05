# Known issues and limitations for exploratory rounds

Issues earlier rounds already hit. A round that meets one records `KNOWN #N` and moves on. Add a line when a round finds another; remove a line when the fix ships.

## Open or documented, do not re-report

| Issue | What you will see | Flow |
|---|---|---|
| yb-voyager#3910 (closed as a documented limitation) | `date` / `timestamp` BC and `infinity` values stop `import data` with a date/time out-of-range error | live streaming |
| yb-voyager#3853 | unconstrained `numeric` loses trailing zeros (`1.500` becomes `1.5`); `float` `-0` becomes `0` | offline and live (numeric), live streaming (`-0`) |
| yb-voyager#3968, PR #3286 | assess-migration and analyze-schema report the `vector` extension as unsupported although recent YugabyteDB versions ship it | assess, analyze |

## Not bugs

- `numeric` `NaN` / `Infinity` fail offline and in the live snapshot with a clean YugabyteDB error (`DECIMAL does not support NaN yet`). YugabyteDB limitation.
- PostgreSQL 17 `'infinity'::interval` fails offline and in the live snapshot with a clean `invalid input syntax` error. YugabyteDB is based on PostgreSQL 15.
- Nondeterministic ICU collations are reported by assess-migration and analyze-schema, and import schema then fails with a clean error.
- An XML declaration (`<?xml ...?>`) is dropped from `xml` values. Plain PostgreSQL `COPY` behaviour, the same PG to PG.
- Live migration refuses tables without `REPLICA IDENTITY FULL` and column types it cannot stream, with a message listing them. That is the guardrail working.
- A non-UTF8 source database is warned about at export; import then fails on invalid byte sequences.

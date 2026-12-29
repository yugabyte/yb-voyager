# The `voyager_core` schema

The `yugabytedb` control plane writes three tables in a schema named
`voyager_core`. Voyager does not create them: whoever runs the control plane
database owns the schema and must create it before a command runs. This is the
shape Voyager expects. The owner may add constraints of its own, such as a
foreign key on `migration_id`.

```sql
CREATE SCHEMA voyager_core;

CREATE TABLE voyager_core.migration_state (
    id            bigserial PRIMARY KEY,
    migration_id  uuid NOT NULL,
    name          text NOT NULL,
    scope         text NOT NULL DEFAULT '',
    value         boolean NOT NULL DEFAULT true,
    detail        jsonb,
    set_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX migration_state_current_idx
    ON voyager_core.migration_state (migration_id, name, scope, set_at DESC, id DESC);

CREATE TABLE voyager_core.metadata (
    id               bigserial PRIMARY KEY,
    migration_id     uuid NOT NULL,
    kind             text NOT NULL,
    payload          jsonb NOT NULL,
    payload_version  text NOT NULL,
    generated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX metadata_current_idx
    ON voyager_core.metadata (migration_id, kind, generated_at DESC, id DESC);

CREATE TABLE voyager_core.table_data_progress (
    migration_id             uuid NOT NULL,
    db_role                  text NOT NULL,
    direction                text NOT NULL,
    schema_name              text NOT NULL,
    table_name               text NOT NULL,
    status                   text NOT NULL DEFAULT 'not_started',
    snapshot_rows_estimated  bigint,
    snapshot_rows            bigint NOT NULL DEFAULT 0,
    snapshot_rows_errored    bigint NOT NULL DEFAULT 0,
    cdc_inserts              bigint NOT NULL DEFAULT 0,
    cdc_updates              bigint NOT NULL DEFAULT 0,
    cdc_deletes              bigint NOT NULL DEFAULT 0,
    details                  jsonb,
    updated_at               timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (migration_id, db_role, direction, schema_name, table_name)
);
```

## `migration_state`

Append-only boolean entries about a migration. The current value of an entry is
its newest row per `(migration_id, name, scope)`, ordered by `set_at`, then
`id`. `id` alone is not enough: sequence values are handed out in cached blocks
per session, so they do not follow write order.

Each command sets one entry when its phase starts and one when it completes:

| Command | Started entry | Done entry |
|---|---|---|
| assess-migration | `assessment.started` | `assessment.completed` |
| export schema | `schema.export_started` | `schema.exported` |
| analyze-schema | `schema.analysis_started` | `schema.analyzed` |
| import schema | `schema.import_started` | `schema.imported` |
| export data | `data.snapshot_export_started` | `data.snapshot_exported` |
| import data | `data.snapshot_import_started` | `data.snapshot_imported` |
| finalize-schema-post-data-import | `schema.finalize_started` | `schema.finalized` |
| archive changes | `archive_changes.started` | `archive_changes.completed` |
| end migration | `migration.end_started` | `migration.ended` |
| initiate cutover to target | `cutover.initiate_started` | `cutover.initiated` |
| export data, live (source exporter) | `data.changes_export_started` | `data.changes_exported` |
| import data, live (target importer) | `data.changes_import_started` | `data.changes_imported` |
| cutover to target, export data (source exporter) | `cutover.export_processing_started` | `cutover.export_processed` |
| cutover to target, import data (target importer) | `cutover.import_processing_started` | `cutover.import_processed` |

Export and import process cutover independently, so either side's
`cutover.*_processed` can be written first. Cutover is complete when both are
true.

`import schema --post-snapshot-import` is finalize-schema-post-data-import and
writes the finalize entries, not the import schema ones.

A live `export data` (`--export-type snapshot-and-changes`) writes these
entries:

- PostgreSQL: the snapshot entries bracket the pg_dump snapshot, as offline.
  `data.changes_export_started` is written when Debezium starts streaming.
- Other sources (Debezium takes the snapshot): only
  `data.changes_export_started` is written, when Debezium starts streaming.
  Their snapshot is not reported yet.
- `--export-type changes-only` writes only `data.changes_export_started`.
- A resumed export (no `--start-clean`) is already streaming. It re-writes
  `data.changes_export_started`, which is already true.
- Cutover to target: when the source exporter detects it, one statement
  writes `cutover.export_processing_started` and `data.changes_exported`, and
  unsets `cutover.export_processed` if it is currently true. After the slot
  and publication are dropped and the exporter has marked cutover processed,
  `cutover.export_processed` is written.
- A resume that finds cutover detected but not processed re-sends the
  detected statement, then writes `cutover.export_processed` when it marks
  cutover processed.
- A re-run that finds cutover already processed re-sends only the done entries
  (`data.changes_exported`, `cutover.export_processed`), which is a no-op when
  they are already true.
- Only the source exporter writes these; `export data from target` does not.

A live `import data` (`--export-type snapshot-and-changes`) writes these
entries:

- The snapshot entries bracket the snapshot load, as offline:
  `data.snapshot_import_started` when it starts and `data.snapshot_imported`
  when it finishes.
- `data.changes_import_started` is written when streaming starts.
- `--export-type changes-only` writes only `data.changes_import_started`.
- A resumed import (no `--start-clean`) whose snapshot is already loaded
  re-writes only `data.snapshot_imported`, so a lost first write is repaired;
  it never re-writes the started entry, which would unset it. It re-writes
  `data.changes_import_started`, which is already true.
- Cutover to target: when the target importer detects it, one statement
  writes `cutover.import_processing_started` and `data.changes_imported`, and
  unsets `cutover.import_processed` if it is currently true.
  `cutover.import_processed` is written after post-cutover processing and the
  importer's own mark, before it waits for the exporter.
- A resume that finds cutover detected but not processed re-sends the
  detected statement, then writes `cutover.import_processed` when it marks
  cutover processed.
- A re-run that finds cutover already processed re-sends only the done entries
  (`data.changes_imported`, `cutover.import_processed`), which is a no-op when
  they are already true.
- Only the target importer writes these; `import data to source` and
  `import data to source-replica` do not.

Both writes of a command carry the step execution of the command. Cutover to
target is complete when both `cutover.export_processed` and
`cutover.import_processed` are set.

`archive changes` runs during a live migration. It writes its started entry
when archiving begins and its done entry when it stops successfully: after the
final cutover (including the last iteration), or when `end migration` stops
it. By then every processed segment has been archived or deleted, per
`--policy`.

`end migration` writes `migration.end_started` once the user confirms, and
`migration.ended` after the source, target and export-dir cleanup finished, as
the last step (for a migration with iterations, after the last one). Declining
the prompt or failing writes no done entry. It never deletes `migration_state`
rows, and the control plane connection does not depend on the export dir, so
the write survives the cleanup.

`initiate cutover to target` writes `cutover.initiate_started` when it starts
and `cutover.initiated` once the cutover request is recorded in the migration
status record, including when an earlier run already recorded it. Such a
re-run does not write the started entry, which would unset
`cutover.initiated`; it only re-writes the done entry. A refused cutover or a
declined prompt writes no done entry.

Starting a command whose done entry is currently true appends that entry as
false, so a re-run is not read as done while it is in progress. Nothing is
written when a command fails.

Voyager writes `scope` as `''` and leaves `detail` NULL.

## `metadata`

Append-only documents a command produces. The current document of a kind is its
newest row per `(migration_id, kind)`, ordered by `generated_at`, then `id`.

| `kind` | Written by | `payload` |
|---|---|---|
| `assessment` | assess-migration, on completion | the assessment report |
| `schema_analysis` | analyze-schema, on completion | the schema analysis report |
| `cdc_resources` | live source export data, when it creates the replication slot and publication, and on each resume | the CDC resources Voyager created on the source |

`payload_version` is the version of the document's format.

`cdc_resources` payload (`payload_version` `1.0`), so a platform can show and
clean up what a live export leaves on the source:

```json
{"source_db_type": "postgresql", "replication_slot": "voyager_<uuid>", "publication": "voyager_dbz_publication_<uuid>"}
```

- PostgreSQL sources only. Oracle live exports create the LogMiner flush
  table (`VOYAGER_LOG_MINING_FLUSH_<uuid>`), which this document does not
  report; MySQL creates nothing.
- Written once the slot and publication are created and their names are
  stored in the migration status record, before the snapshot is exported.
  Written again on each resume after the snapshot, with the stored names. A
  repeat is a new row with the same names; the newest row is current.
- Not written for the fall-back and fall-forward exporters or an offline
  `export data`.
- Like the other documents, it carries the held `step_execution_id`, and a
  write with no open attempt is an error when step claiming is on. A failed
  write is logged and never fails the export.

## `table_data_progress`

One row per table per stream, upserted in place while a command runs.

| Command | `db_role` | `direction` |
|---|---|---|
| export data | `source` | `export` |
| import data | `target` | `import` |

- `status`: `not_started`, `in_progress`, `done` or `completed`.
- `snapshot_rows_estimated`: the table's total row count as Voyager estimates it.
- `snapshot_rows`: rows exported or imported so far.

- `cdc_inserts`, `cdc_updates`, `cdc_deletes`: changes counted per table
  during live migration, cumulative over every run of the migration.
  - `source`/`export`: changes the live source `export data` has exported to
    its queue. Written by the source exporter only.
  - `target`/`import`: changes the live `import data` to target has applied.
    Written by the target importer only.
  - Written every 5 s while streaming as complete totals for every table, so
    `updated_at` moves each tick, and once more when streaming stops. The
    write is synchronous. A failed write is logged, and the next tick writes
    newer totals.
  - The write sets only these three columns and `updated_at`. A row it creates
    (changes-only, or a snapshot that wrote no row) keeps the defaults for
    `status` and the `snapshot_*` columns.
  - `--start-clean` restarts the counts from 0. On export, every exported
    table is written, so a table with no change since the restart reads 0.

The live backlog of a table is `source`/`export` minus `target`/`import`, per
count. The two rows are written independently, so the difference can briefly
be negative. A missing row counts as 0.

- `step_execution_id` (nullable, platform-created, see below): the step
  execution that last wrote the row's numbers. Every upsert Voyager makes sets
  it: snapshot row counts and CDC counts, export and import. It is a
  last-writer stamp, not history: a retry overwrites it, and a row the retry
  has not touched keeps the earlier stamp. Set only with step claiming on; with
  it off the column is left out of the statement and stays NULL. With it on, a
  write with no held step execution is refused (logged, never fails the
  command).
- A platform must add the column before it runs a Voyager build that stamps it:
  with step claiming on, `Init` fails without it, and with it off nothing
  reads it.

Voyager does not write `snapshot_rows_errored` or `details`.

## Step claiming tables (platform-owned)

Only used when `VOYAGER_OPERATION_ID` is set. The platform creates these;
Voyager checks they exist at `Init` and never issues DDL. Design:
[`design-specs/cp-step-claiming.md`](../../../design-specs/cp-step-claiming.md).

```sql
CREATE TABLE voyager_core.operation (
    id uuid PRIMARY KEY, migration_id uuid, sequence_id bigint, issued_by text,
    name text, config jsonb, idempotency_key text,
    created_at timestamptz DEFAULT now()
);
CREATE TABLE voyager_core.operation_step (
    id bigserial PRIMARY KEY, operation_id uuid, step text, ordinal int,
    UNIQUE (operation_id, step)
);
CREATE TABLE voyager_core.step_execution (
    id                bigserial PRIMARY KEY,
    migration_id      uuid NOT NULL,
    operation_step_id bigint NOT NULL,
    step              text NOT NULL,
    executor_ref      jsonb,
    started_at        timestamptz DEFAULT now(),
    last_heartbeat_at timestamptz DEFAULT now(),
    status            text DEFAULT 'running'
                      CHECK (status IN ('running','succeeded','failed','stopped')),
    reason            text,
    error_message     text,
    finished_at       timestamptz
);
CREATE UNIQUE INDEX one_running_per_step
    ON voyager_core.step_execution (migration_id, step) WHERE status = 'running';
ALTER TABLE voyager_core.migration_state ADD COLUMN step_execution_id bigint;
ALTER TABLE voyager_core.metadata ADD COLUMN step_execution_id bigint;
ALTER TABLE voyager_core.table_data_progress ADD COLUMN step_execution_id bigint;
```

What Voyager does with them:

- Reads `operation` and `operation_step`: the step must be planned for the
  operation, and the operation must belong to this migration.
- Inserts a `running` `step_execution` row when a command starts (the claim),
  heartbeats `last_heartbeat_at` every 10 s, and closes the row.
  `executor_ref` is the `EXECUTOR_REF` env var, as-is.
- Before the claim, closes a row a killed process left `running` at the same
  step, as `failed` with an `error_message`: this operation's when its heartbeat
  is over 2 minutes old (`reason` `lease_expired`), and any of an operation in
  `VOYAGER_REPLACES_OPERATION_IDS` (`reason` `operation_replaced`). Any other
  `running` row makes the claim fail.
- Close: `succeeded`, or `failed` with `error_message`. `stopped` is never
  written by Voyager.
- A child process joined to its parent's step execution (internal
  `VOYAGER_STEP_EXECUTION_ID`) only checks the row is `running` and belongs to
  its migration, and stamps its rows. It never inserts, heartbeats or closes it.
- While an attempt is open, `migration_state`, `metadata` and
  `table_data_progress` rows carry its id in `step_execution_id`. With step claiming on, a write with no open
  attempt is an error. With it off, the column is NULL and Voyager does not
  name it in its statements.

Command to step:

| Command | Step |
|---|---|
| assess-migration | `assess-migration` |
| export schema | `export-schema` |
| analyze-schema | `analyze-schema` |
| import schema | `import-schema` |
| export data (source exporter) | `export-data-from-source` |
| import data (target importer) | `import-data-to-target` |
| finalize-schema-post-data-import, `import schema --post-snapshot-import` | `finalize-schema` |
| archive changes | `archive-changes` |
| end migration | `end-migration` |
| initiate cutover to target | `initiate-cutover` |

A phase's done entry and its `metadata` document are an ordinary stamped
write; they never close the attempt. It is closed once, when the command ends.
If the write of the step's own done entry failed, that close is `failed`.

# yugabytedb control plane

Reports a migration into the `voyager_core` tables of a YugabyteDB/PostgreSQL
database. The tables and what Voyager writes to them are in
[`voyager_core_schema.md`](voyager_core_schema.md). Voyager creates none of
them; `Init` fails if one is missing or not writable.

When `VOYAGER_OPERATION_ID` is set, a command also records its run in the
platform's `step_execution` table; see [Step claiming](#step-claiming).

The type is internal: it is not in the config templates or in the
`control-plane-type` error message.

## Step claiming

A platform that launches Voyager sets `VOYAGER_OPERATION_ID` (and optionally
`EXECUTOR_REF`). Each command then owns one `step_execution` row for its run.
Full design: `design-specs/cp-step-claiming.md`.

- **Voyager touches only its own row.** It never expires, closes or otherwise
  modifies another process's row. Cancelling, expiring and rerunning a step
  belong to the platform's controller.
- **A claim is an insert, nothing more.** If the step already has a `running`
  row, live or stale, the claim fails with "already running". The controller
  resolves it.
- **The row stays open for the whole command.** It is closed once, at command
  end: `succeeded` from `PersistentPostRun`, `failed` with the error from the
  exit handler. Phase done events never close it.
- **A done event that fails to write fails the step.** The write error is kept,
  and the end-of-command close records `failed` with it.
- **Every row written while claiming is on is stamped** with the step
  execution id. A write with no active step execution is an error, not an
  unstamped row.
- **The heartbeat signals liveness only.** It runs every 10 s. A failed
  heartbeat is logged and retried and never stops the command. A heartbeat
  that updates 0 rows means the controller closed the row (a cancel), and the
  command stops.
- **Fencing is the controller's job.** A process cut off from the control
  plane keeps running, so before rerunning a step whose row is still `running`
  the controller must stop the old process (for example, delete its Job).
- **cmd talks only to the `cp.ControlPlane` interface.** Step claiming methods
  are on the interface; control planes without step claiming implement them as
  no-ops. cmd never type-asserts a concrete control plane.
- **Child Voyager processes never claim.** They get their environment from the
  control plane's child-env method, with `VOYAGER_OPERATION_ID` removed. A
  child that works for the parent's step (the assessment `export schema` runs)
  also gets `VOYAGER_STEP_EXECUTION_ID` and joins: it stamps rows with that id
  and never claims, heartbeats or closes. The variable is internal: only
  Voyager sets it, for its own children. Setting both variables is an `Init`
  error.
- **`Init` fails fast** when claiming is on and a table or column it uses is
  missing. With both variables unset, no query or statement differs from a run
  without claiming.
- **Offline commands only.** Live, fall-back and fall-forward are not
  supported under `VOYAGER_OPERATION_ID` (see Known gaps).

## Scenario tests and the timeline script

- `controlPlaneScenarios_test.go` drives each command's lifecycle only
  through `cp.ControlPlane` and asserts what lands in `voyager_core`. Each
  scenario logs its migration's timeline. Needs Docker:

  ```bash
  go test -v -count=1 -tags integration -run TestControlPlaneScenarios ./src/cp/yugabytedb/
  ```

- `src/testlivemigration/live_migration_control_plane_integration_test.go`
  runs a live migration without fall-back as real commands (export data,
  import data, archive changes, initiate cutover to target, end migration),
  each with its operation's `VOYAGER_OPERATION_ID`, and asserts the same
  tables. It needs
  what every live migration test needs: Docker, `yb-voyager` built from this
  tree first on `PATH`, a Debezium dist, and a `pg_dump` no older than the
  source container's PostgreSQL:

  ```bash
  go test -v -count=1 -tags integration_live_migration -timeout 45m \
    -run TestLiveMigrationWithYugabyteDBControlPlaneAndStepClaiming ./src/testlivemigration/
  ```

- `cptest` holds the `voyager_core` DDL, planned operations and the timeline
  renderer for both tests.

- `scripts/cp-timeline.sh` prints the same timeline for any migration
  (`cptest/timeline.sql`). Needs `psql` and the step claiming tables:

  ```bash
  scripts/cp-timeline.sh 'postgresql://yugabyte@host:5433/db' latest   # or a migration uuid
  ```

## Known gaps

- **A failed `end migration` leaves `migration.end_started` as the newest
  entry.** `migration.ended` is only written on success.
- **Step claiming: live flows are unsupported.** `export data` and `import
  data` claim whatever the export type. At cutover they hand off with
  `syscall.Exec`, which runs no exit handler, so the step execution stays
  `running`. The exec'd command claims nothing, so its control plane writes
  are refused.
- **Step claiming: a done event dropped before the publisher is lost.** A full
  event channel, a non-string assessment report or a marshal failure drops it
  before it is sent, so the step closes `succeeded` with no done entry.
- **Step claiming: a killed process leaves its row `running`.** Nothing in
  Voyager closes it, so a rerun fails with "already running" until the
  controller closes it. Exit paths that bypass `atexit` (`os.Exit` in a
  signal-free goroutine) are the same.
- **Step claiming: a failed done-event write exits 0.** The step execution is
  closed `failed`, but the command's exit status is unchanged, since the
  write is async.
- **No connect deadline on the control plane pools.** Both pings use no
  timeout; an unresponsive host fails the command only after the OS connect
  timeout (about 2 minutes).

- **Partitioned tables (PostgreSQL source).** Leaf partitions' data files are
  renamed to the root table, so several import tasks share one
  `table_data_progress` key. A batch holding the same key twice fails with
  `ON CONFLICT DO UPDATE command cannot affect row a second time` (21000), so
  the initial `not_started` batch of such an import is dropped. Later updates
  each carry one leaf's counts and overwrite the root's row.
- **`table_data_progress.step_execution_id` is last-writer only.** It keeps no
  history, so a retry overwrites the earlier step execution's stamp, and a table
  the retry has not written yet keeps the old one.
- **Import resume resets progress.** On resume, `import data` first reports
  every pending table as `not_started` with 0 rows, and the upsert overwrites
  the row. It is correct again after the table's next progress update.
- **Live migration is partly covered.** A live source `export data` writes
  `data.changes_export_started`; when cutover to target is detected it writes
  `cutover.export_processing_started` and `data.changes_exported` in one
  statement (`CompletesPhase`), and `cutover.export_processed` once it is
  processed. Only the
  pg_dump snapshot (PostgreSQL) writes snapshot entries and `source`/`export`
  rows; a Debezium snapshot (non-PostgreSQL sources) writes neither. A `--start-clean`
  re-run leaves `data.changes_export_started` true during its new snapshot.
  A live `import data` to target writes the snapshot entries around the
  snapshot load and `data.changes_import_started`; on cutover it writes
  `cutover.import_processing_started` with `data.changes_imported` in one
  statement, then `cutover.import_processed`; a `--start-clean` re-run leaves
  `data.changes_import_started` true during its new snapshot. A resume after
  the snapshot finished and a changes-only import write no snapshot entries.
  Both exit paths for an already-processed cutover re-send the done entries
  (`data.changes_*` and `cutover.*_processed`) first, so the command still
  exits non-zero. Cutover is complete when both `cutover.*_processed` are set.
  `target`/`import` is the only other stream written; the
  fall-back and fall-forward legs report nothing, and there is no iteration
  column. Both streams also get the `cdc_*` counts.
- **CDC counts can lag or be lost.** An unchanged count is not re-sent, so a
  failed write stays stale until the count changes or streaming stops. The
  final write is queued, and a cutover that hands off with `syscall.Exec`
  does not wait for it.
- **Exported CDC counts survive an export `--start-clean`.** Only tables
  with a change since the restart are re-sent, so a quiet table keeps its
  old `source`/`export` counts and shows a backlog that is not there.
- **`cdc_resources` is rewritten on each live export start.** A resume
  appends another row with the same names. The write is not retried past
  `exec`'s attempts and a failure is only logged; a platform that never sees
  the document cannot list the slot and publication for cleanup.
- **Every failed write is retried.** `exec` makes 5 attempts for any error,
  including ones the server will reject each time, reconnecting between
  attempts, with no connect or statement timeout. `Finalize` waits for every
  queued event, so an unreachable control plane delays the command's exit.
  A long live stream can fill the CDC counts queue (200 batches) during an
  outage, and `Finalize` drains all of it.
- **A panic in a publisher hangs `Finalize`.** The publisher goroutine exits
  without marking its event done, and later events queue with no reader.
- **`snapshot_rows_estimated` is never NULL for "unknown".** On export it is
  0 until the source's estimate is read, and that estimate can itself be -1
  (PostgreSQL 14+ `reltuples` for a table never vacuumed or analyzed). 0
  therefore also reads as an empty table, and -1 makes a progress percentage
  meaningless.
- **`done` and `completed` are both written as table statuses.** `done` is
  export only and transient: the table's data is dumped but its final row
  count is not in yet. `completed` is the terminal status for both
  directions. The schema doc lists both without saying so.
- **`SCHEMA_ANALYSIS_PAYLOAD_VERSION` is bumped by hand** when
  `utils.SchemaReport` changes shape; nothing checks it.

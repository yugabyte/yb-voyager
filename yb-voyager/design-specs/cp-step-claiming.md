# Control plane step claiming (`yugabytedb` control plane)

|  |  |
| :---- | :---- |
| **Status** | Draft |
| **Author** | Shivansh Gahlot |
| **Scope** | `src/cp/yugabytedb`, `cmd/` hooks. Active only for the `yugabytedb` control plane with `VOYAGER_OPERATION_ID` set. |

## 1. Context

- The `yugabytedb` control plane writes `voyager_core.migration_state`, `metadata` and `table_data_progress` for a migration. See `src/cp/yugabytedb/voyager_core_schema.md`.
- A platform (AMP) launches a Job per operation. An **operation** is an ordered list of **steps** (for example "export-schema", then "import-schema"). One Job runs several Voyager commands in sequence.
- Before this change, nothing stops two Jobs (or a Job and a retry) from running the same step of the same migration at once, and nothing records which attempt wrote which row.
- This design adds **step claiming**: a Voyager command claims its step before doing work, keeps the claim alive, and closes it when it ends.

**Terms**

- **Migration**: identified by `YB_VOYAGER_MIGRATION_UUID` (the `migration_id` column everywhere).
- **Operation**: a row in `voyager_core.operation`, identified by the uuid in `VOYAGER_OPERATION_ID`.
- **Planned step**: a row in `voyager_core.operation_step` (`operation_id`, `step`). The platform writes it before launching the Job. It says "this operation expects this step to run".
- **Attempt**: a row in `voyager_core.step_execution` for one run of one step. Status is `running`, `succeeded`, `failed` or `stopped`.
- **Lease**: an attempt is alive while its `last_heartbeat_at` is newer than 2 minutes. After that it is **stale**.
- **Replaced operation**: an earlier operation of the same migration that has ended, named in `VOYAGER_REPLACES_OPERATION_IDS`.
- **Claim**: inserting a `running` attempt.

**Non-goals**

- Voyager never creates or alters these tables. The platform owns the DDL (as for the existing three tables).
- No change to command behaviour or output when step claiming is off.
- `stopped` is written by the platform, not by Voyager.
- Voyager modifies another process's attempt only at a claim, in the two cases of section 5.1. Cancelling and rerunning a step belong to the platform's controller.
- Fall-back, fall-forward and iterations are not supported under `VOYAGER_OPERATION_ID`. At cutover their `export data` and `import data` hand off with `syscall.Exec`, which runs no exit handler, so the step execution stays `running`. They need their own claiming design. Live migration without them is supported: every command exits normally and closes its step execution.

## 2. When it is active

- Active only when the control plane type is `yugabytedb` **and** `VOYAGER_OPERATION_ID` is set.
- Otherwise behaviour is unchanged: no new queries, no new columns in any statement, no goroutine.
- Contract with the platform: with `VOYAGER_OPERATION_ID` set, the platform runs only commands that map to a step (section 4).

**Modes** (chosen at `Init` from the two env vars)

- Off: neither var set. Behaviour as above.
- Claim: `VOYAGER_OPERATION_ID` set. Claims, heartbeats and closes its own step execution (sections 5 to 7).
- Join: `VOYAGER_STEP_EXECUTION_ID` set. Runs inside a step execution held by its parent process:
  - `Init` runs the same table checks as claim mode.
  - Where claim mode would claim (section 5), the step execution must exist, be `running` and have this migration's `migration_id`. Any mismatch fails the command before work.
  - Rows are stamped with the id. No claim, no heartbeat, no close: `CloseStep` does nothing and no done event closes it.
- Both vars set: `Init` fails.
- Child processes: `export schema` starts `assess-migration` with `VOYAGER_OPERATION_ID` removed and `VOYAGER_STEP_EXECUTION_ID` set to its own step execution id (nothing is set when it holds none). Every other child Voyager process gets both removed, whatever the parent's control plane (`assess-migration-bulk` children are different migrations).

**Environment**

- `VOYAGER_OPERATION_ID`: required to activate. Must parse as a uuid, else `Init` fails.
- `VOYAGER_STEP_EXECUTION_ID`: internal, set only by Voyager for its own child process. Not part of the platform contract, and not forwarded into docker. Must parse as a positive integer, else `Init` fails.
- `VOYAGER_REPLACES_OPERATION_IDS`: optional, a comma-separated list of operation uuids (section 5.1). `Init` fails if an entry is not a uuid, if the list contains `VOYAGER_OPERATION_ID`, or if `VOYAGER_OPERATION_ID` is not set. Removed from every child process, like `VOYAGER_OPERATION_ID`.
- `EXECUTOR_REF`: optional. If set it must parse as a JSON object, else `Init` fails. Stored as-is in `step_execution.executor_ref`. If unset the column is NULL.

## 3. Data model (owned by the platform)

```sql
voyager_core.operation_step  (id bigserial PK, operation_id uuid, step text, ordinal int, UNIQUE (operation_id, step))
voyager_core.operation       (id uuid PK, migration_id uuid, ...)
voyager_core.step_execution  (id bigserial PK, migration_id uuid NOT NULL, operation_step_id bigint NOT NULL,
                              step text NOT NULL, executor_ref jsonb, started_at, last_heartbeat_at,
                              status text DEFAULT 'running' CHECK (status IN ('running','succeeded','failed','stopped')),
                              reason text, error_message text, finished_at)
UNIQUE INDEX one_running_per_step ON step_execution (migration_id, step) WHERE status = 'running'
migration_state.step_execution_id bigint NULL
metadata.step_execution_id        bigint NULL
table_data_progress.step_execution_id bigint NULL
```

- Voyager reads `operation` and `operation_step`; inserts and updates `step_execution`; writes `step_execution_id` on `migration_state`, `metadata` and `table_data_progress`.
- `one_running_per_step` is what makes a claim exclusive: at most one running attempt per `(migration_id, step)`.

## 4. Step registry

Fixed in Voyager. Keyed by command (and role where a command has several):

| Command | Step |
|---|---|
| assess-migration | `assess-migration` |
| export schema | `export-schema` |
| analyze-schema | `analyze-schema` |
| import schema | `import-schema` |
| export data, export data from source | `export-data-from-source` |
| import data, import data to target | `import-data-to-target` |
| finalize-schema-post-data-import | `finalize-schema` |
| archive changes | `archive-changes` |
| end migration | `end-migration` |
| initiate cutover to target | `initiate-cutover` |

- Any other command does not claim, including `export data from target`, `import data to source`, `import data to source-replica` and `import data file`.
- The step comes from the command path and the already-parsed `--post-snapshot-import` flag only, because the exporter and importer roles are not set yet when the claim runs (section 5).
- `import schema --post-snapshot-import` is the same code as `finalize-schema-post-data-import`, so it claims `finalize-schema`.
- It also reports as finalize rather than import schema: its events have event type `FINALIZE SCHEMA` and write `schema.finalize_started` / `schema.finalized`, never `schema.import_started` / `schema.imported` (see `src/cp/yugabytedb/voyager_core_schema.md`). Other control planes still receive these as import schema events.

### Cutover

- `initiate cutover to target` claims `initiate-cutover` like any other command (section 5).
- It writes `cutover.initiate_started` when it starts and `cutover.initiated` once the cutover request is recorded (`CutoverToTargetRequested` set in the migration status record).
- A re-run after the request was recorded skips `cutover.initiate_started`, which would unset `cutover.initiated`, and only re-writes `cutover.initiated`.
- A refused cutover (a failed pre-check) writes `cutover.initiate_started` without `cutover.initiated`, and the attempt closes failed with the reason.
- There are no drain steps. `export data` and `import data` keep their own steps through cutover and report it with `cutover.export_processing_started` → `cutover.export_processed` and `cutover.import_processing_started` → `cutover.import_processed` (section 7).

## 5. Claim

- When: once per process, in the root command's `PersistentPreRun`, after the control plane is set up and before any of the command's own code (so before `export schema`'s early returns and its `--start-clean` wipe). `assess-migration-bulk` does not claim.
- Migration id: the migration UUID in the migration status record when the metaDB already exists, else `YB_VOYAGER_MIGRATION_UUID`, else none. With no id, a claim fails with "migration id unknown: YB_VOYAGER_MIGRATION_UUID is not set and the migration has no status record". Join mode resolves the id the same way (the child shares the export dir, so the record exists). The id is resolved only in claim or join mode, so a bad `YB_VOYAGER_MIGRATION_UUID` changes nothing when step claiming is off.
- Step: the registry (section 4), from the command path and flags.
- The claim goes through the `cp.ControlPlane` interface (`ClaimStep`); control planes other than `yugabytedb`, and `yugabytedb` with claiming off, do nothing.
- One transaction:
  1. Find the planned step: `operation_step` joined to `operation` where `operation_id = $op AND step = $step`.
  2. If there is none, or `operation.migration_id` differs from this migration's UUID: fail the command with a clear error. No attempt row is written.
  3. Close the attempts at this step that a killed process left `running` (section 5.1).
  4. Insert a `running` attempt `(migration_id, operation_step_id, step, executor_ref)` and take its `id`.
- If the insert hits `one_running_per_step`, the step still has a `running` attempt that section 5.1 does not cover: fail fast with a "step already running" error and leave that attempt as it is.
- A claim failure fails the command through the normal error path before it does any work, and closes nothing: the closes are in the same transaction.

### 5.1 Attempts left running by a killed process

A killed process (SIGKILL, out of memory, node loss) cannot close its attempt, and `one_running_per_step` then refuses every later claim of that step. The next claim closes it in two cases:

| The `running` attempt belongs to | When | Closed if | `reason` |
|---|---|---|---|
| this operation | the platform restarted the command | its heartbeat is stale | `lease_expired` |
| a replaced operation | the platform started a new operation to redo or continue it | always | `operation_replaced` |

- Both close as `failed`, with an `error_message` saying the attempt was left running, and `finished_at = now()`.
- Only attempts at the step being claimed are closed, and only this migration's.
- **This operation needs the stale check** because Voyager cannot tell a killed process from a second live copy. A restart inside the 2 minutes is refused, and the platform's next restart gets in. Voyager does not wait.
- **A replaced operation does not**, because the platform vouches for it: it lists an operation only after stopping everything that ran it. The list holds every earlier operation that may still have a `running` attempt, not only the latest, since an operation can fail before it claims anything.
- Two claims racing to close the same attempt: one inserts, the other fails.
- A process that was only cut off, not killed, finds its attempt closed at its next successful heartbeat and stops (section 6).

## 6. Heartbeat

- A goroutine runs `UPDATE step_execution SET last_heartbeat_at = now() WHERE id = $id AND status = 'running'` every 10 s.
- The heartbeat reports liveness; it never decides on its own to stop the command.
- 0 rows updated means the attempt was closed by the controller (a cancel) or by a later claim (section 5.1): stop the command.
- Each heartbeat `UPDATE` has a 10 s timeout. A failed heartbeat is logged and retried on the next tick; the command keeps running however long the control plane is unreachable.
- Fencing is the controller's job: a process cut off from the control plane keeps running, so before rerunning a step whose attempt is still `running` the controller must stop the old process (for example, delete its Job).
- "Stop the command" is `utils.ErrExit` with a clear message, so the existing exit path (child cleanup, exit handler) runs. The goroutine itself never panics.
- The goroutine ends when the attempt closes.
- Heartbeats use their own connection pool, so they are not queued behind event writes.

## 7. Close

- Success: `status='succeeded'`, `finished_at=now()`.
- Failure (error exit, signal, or any non-success exit): `status='failed'`, `error_message=<error>`, `finished_at=now()`.
- Every close is guarded by `WHERE id = $id AND status = 'running'`. If it matches 0 rows the attempt was already closed by someone else and Voyager does not overwrite it.

- The step execution stays `running` for the whole command. A phase's done entry (assessment.completed, schema.exported, schema.analyzed, schema.imported, data.snapshot_exported, data.snapshot_imported, schema.finalized, archive_changes.completed, data.changes_exported, data.changes_imported, cutover.export_processed, cutover.import_processed, migration.ended, cutover.initiated) and its `metadata` document are an ordinary stamped write and never close it, because commands keep working after sending their done event.
- Cutover to target writes two entry pairs per command, under the step execution the command already holds (no new step is claimed). The source exporter belongs to `export data` and the target importer to `import data`:
  - `cutover.export_processing_started` / `cutover.export_processed` (source exporter) and `cutover.import_processing_started` / `cutover.import_processed` (target importer).
  - When the command detects cutover it writes `*_processing_started` and the command's `data.changes_exported` / `data.changes_imported` entry in one statement; that statement also unsets `*_processed` if it is currently true. A failed write of that statement is a failed done-event write for the step (the `data.changes_*` entry is the done event).
  - When the command marks cutover processed (source exporter: after the slot and publication are dropped; target importer: after post-cutover processing, before it waits for the exporter) it writes `*_processed`.
  - A resume that finds cutover detected but not processed takes the skip-streaming path and re-sends the detected statement there, once; the processed entry follows when the command marks cutover processed. A re-run that finds cutover already processed re-sends only the done entries (`data.changes_*` and `*_processed`) before exiting; that run still exits non-zero.
  - Cutover is complete when both `cutover.export_processed` and `cutover.import_processed` are set.
- If the write of the held step's own done event fails (after retries, because its payload is invalid, or because the event was dropped on a full event queue), the error is kept. The end-of-command close is then `failed` with "recording the step's completion in the control plane failed: <error>", unless the command itself failed, in which case that error is recorded. The platform therefore does not read a missing done entry as success.
- If the controller closes the attempt mid-command (a cancel), the heartbeat notices and stops the command (section 6). Voyager does not check the status before writing a done entry.
- The assessment that `export schema` may run first is a child process (`assess-migration`) that joins the parent's step execution (section 2): its rows are stamped with the parent's id, and it never claims, heartbeats or closes. The parent's heartbeat keeps the lease.
- For a step with no done entry (none today), and for a success exit where the done event was never sent (for example `export schema` finding the schema already exported), the close is the same: `succeeded` at command end.
- Close sites, all through `ControlPlane.CloseStep`:
  - Success: `PersistentPostRun`, which runs only when the command returned normally. It calls `finalizeAndCloseStep`: `Finalize` first so every queued event is written, then `CloseStep(nil)`, or `CloseStep("interrupted by a signal")` when a SIGINT/SIGTERM was received, since an interrupted command can also return normally.
  - Failure: an exit handler registered right after a successful claim. It closes with the command's error, or "command was interrupted before it completed" when there is none. It is a handler of its own, not part of the callhome handler, so its position among the exit handlers does not matter: `CloseStep` is idempotent, and on a successful run `PersistentPostRun` has already closed.
  - `export data` finding no tables to export: it exits with `os.Exit(0)`, which skips `PersistentPostRun` and the exit handlers, so it calls `finalizeAndCloseStep` itself.

## 8. Stamping

- While an attempt is active, every `migration_state`, `metadata` and `table_data_progress` row Voyager writes carries `step_execution_id = <attempt id>`.
- With step claiming on (claim or join mode) and no active attempt (before the claim, after the close, or a command that did not claim), such a write is an error and writes nothing: "<event type> not recorded: step claiming is on but no step execution is held". There are no unstamped rows.
- With step claiming off, statements are exactly today's statements, so the column need not exist.
- `table_data_progress` is one row per table per stream, upserted in place, so its stamp is the step execution that last wrote the row's numbers (snapshot and CDC counts alike). It keeps no history: a retry overwrites it, and tables the retry has not touched keep the earlier stamp.

## 9. Init checks

- When `VOYAGER_OPERATION_ID` is set, `Init` also fails fast if any of these is missing or not usable by the connecting role:
  - `operation` (SELECT), `operation_step` (SELECT).
  - `step_execution` (INSERT, SELECT, UPDATE).
  - Columns `migration_state.step_execution_id`, `metadata.step_execution_id` and `table_data_progress.step_execution_id`.
- Same style as the existing table check.

## 10. Failure modes

| Case | Result |
|---|---|
| Planned step missing, or operation belongs to another migration | Command fails before work, no attempt row |
| Stale running attempt of this operation | Closed `failed` (`lease_expired`), and the claim goes ahead |
| Running attempt of a replaced operation | Closed `failed` (`operation_replaced`), and the claim goes ahead |
| Any other running attempt | Command fails before work ("step already running"); the attempt is left as it is |
| Control plane DB unreachable at claim | Command fails before work |
| Heartbeat failing | Logged and retried; the command keeps running |
| Attempt closed under us (controller cancel) | Command stops with an error exit |
| Process killed (SIGKILL, node loss) | No close. The attempt stays `running` (its lease reads expired) until a later claim closes it (section 5.1) |
| Command exits with error | Attempt closed `failed` with the error text |
| Done event write fails or is dropped on a full queue (command otherwise succeeds) | Attempt closed `failed` with "recording the step's completion in the control plane failed: ..." |
| `migration_state`/`metadata`/`table_data_progress` write with claiming on and no attempt held | The write returns an error; no row is written |

## 11. Tests

- Integration (`integration` tag, same style as `yugabytedb_test.go`, which creates the tables itself):
  - claim, heartbeat and stamped done entry: the done event leaves the attempt `running`, and `CloseStep` then closes it `succeeded`;
  - a failed write of the step's own done event makes the end-of-command close `failed` with the "recording the step's completion" message;
  - a write with claiming on and no attempt held fails and writes no row;
  - an attempt closed by the controller is reported by the heartbeat (`onLost`);
  - failure closes `failed` with the error;
  - this operation: a stale attempt is closed and the step claimed; a fresh one makes the claim fail and is left unchanged;
  - a replaced operation: its attempt is closed and the step claimed, however fresh; its attempts at other steps are left unchanged;
  - an earlier operation that is not listed: its attempt makes the claim fail and is left unchanged, even when stale;
  - a claim that fails closes nothing;
  - of two claims racing for a stale attempt, exactly one succeeds;
  - failing heartbeats do not stop the command;
  - a missing planned step, or a foreign operation, fails fast and writes nothing;
  - env var unset: no new queries, no rows;
  - `step_execution_id` stamped on `migration_state`, `metadata` and `table_data_progress` rows.
- Unit: step registry mapping, env parsing.

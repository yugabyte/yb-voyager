//go:build integration

/*
Copyright (c) YugabyteDB, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package yugabytedb

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cp "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	testcontainers "github.com/yugabyte/yb-voyager/yb-voyager/test/containers"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

//go:embed timeline.sql
var scTimelineSQL string

// TestControlPlaneScenarios drives the yugabytedb control plane only through
// cp.ControlPlane, one instance per command as cmd creates it (Init, ClaimStep,
// events, Finalize, CloseStep), and asserts only what lands in voyager_core.
// Each scenario has its own migration and logs its timeline at the end.
func TestControlPlaneScenarios(t *testing.T) {
	ctx := context.Background()
	container := testcontainers.NewTestContainer("yugabytedb", nil)
	require.NoError(t, container.Start(ctx), "Failed to start yugabytedb container")

	// A database of its own: TestYugabyteDBControlPlaneWrites expects the
	// default database to have no voyager_core schema.
	adminDB, err := sql.Open("pgx", container.GetConnectionString())
	require.NoError(t, err)
	defer adminDB.Close()
	require.NoError(t, testutils.WaitForDBToBeReady(adminDB))
	_, err = adminDB.Exec(`DROP DATABASE IF EXISTS cp_scenarios`)
	require.NoError(t, err)
	_, err = adminDB.Exec(`CREATE DATABASE cp_scenarios`)
	require.NoError(t, err)
	dsnURL, err := url.Parse(container.GetConnectionString())
	require.NoError(t, err)
	dsnURL.Path = "/cp_scenarios"
	db, err := sql.Open("pgx", dsnURL.String())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, testutils.WaitForDBToBeReady(db))
	for _, ddl := range append(append([]string{}, controlPlaneSchemaDDL...), stepClaimSchemaDDL...) {
		_, err = db.Exec(ddl)
		require.NoError(t, err, ddl)
	}

	t.Setenv(DB_CONN_STRING_ENV_VAR, dsnURL.String())
	t.Setenv(OPERATION_ID_ENV_VAR, "")
	t.Setenv(STEP_EXECUTION_ID_ENV_VAR, "")
	t.Setenv(EXECUTOR_REF_ENV_VAR, "")

	t.Run("offline migration", func(t *testing.T) { scOfflineMigration(t, db) })
	t.Run("offline command without step claiming", func(t *testing.T) { scWithoutStepClaiming(t, db) })
	t.Run("live migration through cutover", func(t *testing.T) { scLiveMigration(t, db) })
	t.Run("resumed live export", func(t *testing.T) { scResumedExport(t, db) })
	t.Run("resumed live import", func(t *testing.T) { scResumedImport(t, db) })
	t.Run("resumed live import cutover", func(t *testing.T) { scResumedImportCutover(t, db) })
	t.Run("child process joins the parent's step execution", func(t *testing.T) { scChildJoinsParent(t, db) })
	t.Run("done entry that cannot be written fails the step", func(t *testing.T) { scDoneWriteFails(t, db) })
	for _, side := range []func(*scenario) scCutoverSide{scExportCutover, scImportCutover} {
		name := side(nil).name
		t.Run(name+" re-run after it processed cutover, before the other side has", func(t *testing.T) {
			scRerunAfterOwnSideProcessedCutover(t, db, side)
		})
		t.Run(name+" cutover statement that cannot be written fails the step", func(t *testing.T) {
			scCutoverWriteFails(t, db, side)
		})
		t.Run(name+" cutover processed entry that cannot be written fails the step", func(t *testing.T) {
			scCutoverProcessedWriteFails(t, db, side)
		})
	}
	t.Run("step execution stopped by the controller, then claimed again", func(t *testing.T) { scStoppedThenClaimedAgain(t, db) })
	t.Run("command error fails the step", func(t *testing.T) { scCommandError(t, db) })
	t.Run("no step execution held: writes refused", func(t *testing.T) { scNoStepExecutionHeld(t, db) })
	t.Run("second claim of a running step fails", func(t *testing.T) { scSecondClaim(t, db) })
}

// ---- harness ----

type scenario struct {
	t           *testing.T
	db          *sql.DB
	migrationID uuid.UUID
	// stateRows is how many migration_state rows the scenario expects so far;
	// waiting for it orders writes of control planes that are open at once.
	stateRows int
}

func newScenario(t *testing.T, db *sql.DB) *scenario {
	s := &scenario{t: t, db: db, migrationID: uuid.New()}
	t.Cleanup(func() {
		t.Log("timeline of migration " + s.migrationID.String() + "\n" + scTimeline(t, db, s.migrationID))
	})
	return s
}

// plan registers an operation of the migration with the given planned steps.
func (s *scenario) plan(steps ...string) uuid.UUID {
	id := uuid.New()
	_, err := s.db.Exec(`INSERT INTO voyager_core.operation (id, migration_id) VALUES ($1, $2)`, id, s.migrationID)
	require.NoError(s.t, err)
	for i, step := range steps {
		_, err := s.db.Exec(`INSERT INTO voyager_core.operation_step (operation_id, step, ordinal) VALUES ($1, $2, $3)`, id, step, i)
		require.NoError(s.t, err)
	}
	return id
}

// command is one Voyager command's control plane.
type command struct {
	s       *scenario
	cp      cp.ControlPlane
	step    string
	attempt int64
}

// initCommand creates and inits a control plane with VOYAGER_OPERATION_ID set
// to operationID (unset when uuid.Nil). The variable is read only by Init.
func (s *scenario) initCommand(operationID uuid.UUID) cp.ControlPlane {
	if operationID != uuid.Nil {
		s.t.Setenv(OPERATION_ID_ENV_VAR, operationID.String())
	}
	var controlPlane cp.ControlPlane = New(s.t.TempDir())
	err := controlPlane.Init()
	s.t.Setenv(OPERATION_ID_ENV_VAR, "")
	require.NoError(s.t, err)
	// A command closed through fail never calls Finalize; its pool would
	// otherwise stay open on the database.
	s.t.Cleanup(controlPlane.Finalize)
	return controlPlane
}

func (s *scenario) migrationUUID() (uuid.UUID, error) { return s.migrationID, nil }

// start runs a command's start-up: Init, then the claim of its step.
func (s *scenario) start(operationID uuid.UUID, step string) *command {
	controlPlane := s.initCommand(operationID)
	require.NoError(s.t, controlPlane.ClaimStep(s.migrationUUID, step, func(err error) {
		s.t.Errorf("step %s lost: %v", step, err)
	}))
	c := &command{s: s, cp: controlPlane, step: step}
	if operationID != uuid.Nil {
		require.NoError(s.t, s.db.QueryRow(`SELECT id FROM voyager_core.step_execution
			WHERE migration_id = $1 AND step = $2 AND status = 'running'`, s.migrationID, step).Scan(&c.attempt))
	}
	return c
}

// emit sends an event and waits until its addedRows migration_state rows land.
func (c *command) emit(addedRows int, send func(cp.ControlPlane)) {
	send(c.cp)
	c.s.stateRows += addedRows
	c.s.waitFor(fmt.Sprintf("%d migration_state rows", c.s.stateRows), func() bool {
		return c.s.count("migration_state") == c.s.stateRows
	})
}

// succeed is the end of a command that returned normally (PersistentPostRun).
func (c *command) succeed() {
	c.cp.Finalize()
	require.NoError(c.s.t, c.cp.CloseStep(nil))
}

// fail is the exit handler of a command that failed with runErr.
func (c *command) fail(runErr error) {
	require.NoError(c.s.t, c.cp.CloseStep(runErr))
}

func (c *command) on(name string) scEntry {
	return scEntry{Name: name, Value: true, Attempt: c.attempt}
}
func (c *command) off(name string) scEntry {
	return scEntry{Name: name, Value: false, Attempt: c.attempt}
}

func (c *command) succeeded() scAttempt {
	return scAttempt{ID: c.attempt, Step: c.step, Status: "succeeded"}
}
func (c *command) failed(msg string) scAttempt {
	return scAttempt{ID: c.attempt, Step: c.step, Status: "failed", Error: sql.NullString{String: msg, Valid: true}}
}

func (s *scenario) waitFor(what string, cond func() bool) {
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		require.True(s.t, time.Now().Before(deadline), "timed out waiting for %s", what)
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *scenario) count(table string) int {
	var n int
	require.NoError(s.t, s.db.QueryRow(`SELECT count(*) FROM voyager_core.`+table+` WHERE migration_id = $1`, s.migrationID).Scan(&n))
	return n
}

func (s *scenario) base(eventType string) cp.BaseEvent {
	return cp.BaseEvent{EventType: eventType, MigrationUUID: s.migrationID, DBType: "postgresql",
		DatabaseName: "app", SchemaNames: []string{"public"}, DBIP: []string{"10.0.0.1"}, Port: 5432, DBVersion: "17.2"}
}

func (s *scenario) rowCount(eventType, table, status string, total, done int64) cp.BaseUpdateRowCountEvent {
	return cp.BaseUpdateRowCountEvent{BaseEvent: s.base(eventType), TableName: table, Status: status,
		TotalRowCount: total, CompletedRowCount: done}
}

func (s *scenario) cdcCounts(eventType, table string, inserts, updates, deletes int64, final bool) *cp.UpdateCDCEventCountsEvent {
	return &cp.UpdateCDCEventCountsEvent{BaseEvent: s.base(eventType), TableName: table,
		Inserts: inserts, Updates: updates, Deletes: deletes, Final: final}
}

// ---- observed state ----

type scEntry struct {
	Name    string
	Value   bool
	Attempt int64 // 0: not stamped
}

// log is migration_state grouped by set_at: one group per statement, since the
// rows of one statement share its transaction's now(). Each group is sorted by
// name; ids are not used, as cached sequence blocks do not follow write order.
func (s *scenario) log() [][]scEntry {
	rows, err := s.db.Query(`SELECT name, value, coalesce(step_execution_id, 0), set_at
		FROM voyager_core.migration_state WHERE migration_id = $1 ORDER BY set_at, name, value`, s.migrationID)
	require.NoError(s.t, err)
	defer rows.Close()
	var groups [][]scEntry
	var last time.Time
	for rows.Next() {
		var e scEntry
		var setAt time.Time
		require.NoError(s.t, rows.Scan(&e.Name, &e.Value, &e.Attempt, &setAt))
		if len(groups) == 0 || !setAt.Equal(last) {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], e)
		last = setAt
	}
	require.NoError(s.t, rows.Err())
	return groups
}

func sortedGroups(groups [][]scEntry) [][]scEntry {
	for _, g := range groups {
		sort.Slice(g, func(i, j int) bool {
			if g[i].Name != g[j].Name {
				return g[i].Name < g[j].Name
			}
			return !g[i].Value && g[j].Value
		})
	}
	return groups
}

func (s *scenario) assertLog(want ...[]scEntry) {
	assert.Equal(s.t, sortedGroups(want), s.log(), "migration_state, grouped by statement in set_at order")
}

// current is the newest value of each entry, with its stamp.
func (s *scenario) current() map[string]scEntry {
	rows, err := s.db.Query(`SELECT DISTINCT ON (name) name, value, coalesce(step_execution_id, 0)
		FROM voyager_core.migration_state WHERE migration_id = $1
		ORDER BY name, set_at DESC, id DESC`, s.migrationID)
	require.NoError(s.t, err)
	defer rows.Close()
	result := map[string]scEntry{}
	for rows.Next() {
		var e scEntry
		require.NoError(s.t, rows.Scan(&e.Name, &e.Value, &e.Attempt))
		result[e.Name] = e
	}
	require.NoError(s.t, rows.Err())
	return result
}

func currentOf(entries ...scEntry) map[string]scEntry {
	result := map[string]scEntry{}
	for _, e := range entries {
		result[e.Name] = e
	}
	return result
}

type scAttempt struct {
	ID     int64
	Step   string
	Status string
	Error  sql.NullString
}

func (s *scenario) attempts() []scAttempt {
	rows, err := s.db.Query(`SELECT id, step, status, error_message FROM voyager_core.step_execution
		WHERE migration_id = $1 ORDER BY started_at, id`, s.migrationID)
	require.NoError(s.t, err)
	defer rows.Close()
	var result []scAttempt
	for rows.Next() {
		var a scAttempt
		require.NoError(s.t, rows.Scan(&a.ID, &a.Step, &a.Status, &a.Error))
		result = append(result, a)
	}
	require.NoError(s.t, rows.Err())
	return result
}

type scProgress struct {
	Status                    string
	Estimated                 sql.NullInt64
	Rows                      int64
	Inserts, Updates, Deletes int64
	Attempt                   int64
}

// progress is table_data_progress keyed by "role/direction schema.table".
func (s *scenario) progress() map[string]scProgress {
	rows, err := s.db.Query(`SELECT db_role || '/' || direction || ' ' || schema_name || '.' || table_name,
			status, snapshot_rows_estimated, snapshot_rows, cdc_inserts, cdc_updates, cdc_deletes,
			coalesce(step_execution_id, 0)
		FROM voyager_core.table_data_progress WHERE migration_id = $1`, s.migrationID)
	require.NoError(s.t, err)
	defer rows.Close()
	result := map[string]scProgress{}
	for rows.Next() {
		var key string
		var p scProgress
		require.NoError(s.t, rows.Scan(&key, &p.Status, &p.Estimated, &p.Rows, &p.Inserts, &p.Updates, &p.Deletes, &p.Attempt))
		result[key] = p
	}
	require.NoError(s.t, rows.Err())
	return result
}

type scDocument struct {
	Payload map[string]any
	Version string
	Attempt int64
}

// documents is every metadata row of kind, oldest first.
func (s *scenario) documents(kind string) []scDocument {
	rows, err := s.db.Query(`SELECT payload::text, payload_version, coalesce(step_execution_id, 0)
		FROM voyager_core.metadata WHERE migration_id = $1 AND kind = $2 ORDER BY generated_at, id`, s.migrationID, kind)
	require.NoError(s.t, err)
	defer rows.Close()
	var result []scDocument
	for rows.Next() {
		var d scDocument
		var payload string
		require.NoError(s.t, rows.Scan(&payload, &d.Version, &d.Attempt))
		require.NoError(s.t, json.Unmarshal([]byte(payload), &d.Payload))
		result = append(result, d)
	}
	require.NoError(s.t, rows.Err())
	return result
}

// rejectEntry makes every write of entry name for this migration fail, until
// the scenario ends.
func (s *scenario) rejectEntry(name string) {
	constraint := "sc_reject_" + strings.ReplaceAll(s.migrationID.String(), "-", "_")
	_, err := s.db.Exec(fmt.Sprintf(`ALTER TABLE voyager_core.migration_state ADD CONSTRAINT %s
		CHECK (NOT (migration_id = '%s'::uuid AND name = '%s'))`, constraint, s.migrationID, name))
	require.NoError(s.t, err)
	s.t.Cleanup(func() {
		_, err := s.db.Exec(`ALTER TABLE voyager_core.migration_state DROP CONSTRAINT ` + constraint)
		assert.NoError(s.t, err)
	})
}

// scTimeline renders timeline.sql for a migration, one table per query.
func scTimeline(t *testing.T, db *sql.DB, migrationID uuid.UUID) string {
	var out strings.Builder
	for _, block := range strings.Split(scTimelineSQL, `\echo `)[1:] {
		title, query, _ := strings.Cut(block, "\n")
		query = strings.TrimSuffix(strings.TrimSpace(query), ";")
		out.WriteString("\n== " + title + " ==\n")
		rows, err := db.Query(query, migrationID)
		if err != nil {
			out.WriteString(err.Error() + "\n")
			continue
		}
		columns, err := rows.Columns()
		require.NoError(t, err)
		w := tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, strings.Join(columns, "\t"))
		values := make([]sql.NullString, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		for rows.Next() {
			require.NoError(t, rows.Scan(pointers...))
			cells := make([]string, len(values))
			for i, v := range values {
				cells[i] = v.String
			}
			fmt.Fprintln(w, strings.Join(cells, "\t"))
		}
		require.NoError(t, rows.Err())
		rows.Close()
		require.NoError(t, w.Flush())
	}
	return out.String()
}

// ---- scenarios ----

// Every offline command, in order, each a claimed step that closes succeeded.
func scOfflineMigration(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_ASSESS_MIGRATION, cp.STEP_EXPORT_SCHEMA, cp.STEP_ANALYZE_SCHEMA, cp.STEP_IMPORT_SCHEMA,
		cp.STEP_EXPORT_DATA_FROM_SOURCE, cp.STEP_IMPORT_DATA_TO_TARGET, cp.STEP_FINALIZE_SCHEMA, cp.STEP_END_MIGRATION)

	assess := s.start(op, cp.STEP_ASSESS_MIGRATION)
	assess.emit(1, func(c cp.ControlPlane) {
		c.MigrationAssessmentStarted(&cp.MigrationAssessmentStartedEvent{BaseEvent: s.base("ASSESS MIGRATION")})
	})
	assess.emit(1, func(c cp.ControlPlane) {
		c.MigrationAssessmentCompleted(&cp.MigrationAssessmentCompletedEvent{BaseEvent: s.base("ASSESS MIGRATION"),
			Report: `{"PayloadVersion":"1.8","MigrationComplexity":"LOW"}`})
	})
	assess.succeed()

	exportSchema := s.start(op, cp.STEP_EXPORT_SCHEMA)
	exportSchema.emit(1, func(c cp.ControlPlane) {
		c.ExportSchemaStarted(&cp.ExportSchemaStartedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	})
	exportSchema.emit(1, func(c cp.ControlPlane) {
		c.ExportSchemaCompleted(&cp.ExportSchemaCompletedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	})
	exportSchema.succeed()

	analyze := s.start(op, cp.STEP_ANALYZE_SCHEMA)
	analyze.emit(1, func(c cp.ControlPlane) {
		c.SchemaAnalysisStarted(&cp.SchemaAnalysisStartedEvent{BaseEvent: s.base("ANALYZE SCHEMA")})
	})
	analyze.emit(1, func(c cp.ControlPlane) {
		c.SchemaAnalysisIterationCompleted(&cp.SchemaAnalysisIterationCompletedEvent{BaseEvent: s.base("ANALYZE SCHEMA"),
			AnalysisReport: utils.SchemaReport{VoyagerVersion: "2026.12.1"}})
	})
	analyze.succeed()

	importSchema := s.start(op, cp.STEP_IMPORT_SCHEMA)
	importSchema.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaStarted(&cp.ImportSchemaStartedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	importSchema.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaCompleted(&cp.ImportSchemaCompletedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	importSchema.succeed()

	exportData := s.start(op, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	exportData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportStarted(&cp.SnapshotExportStartedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	exportData.cp.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "IN PROGRESS", 100, 40)},
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "items", "NOT STARTED", 0, 0)},
	})
	exportData.cp.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "COMPLETED", 100, 100)},
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "items", "COMPLETED", 5, 5)},
	})
	exportData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportCompleted(&cp.SnapshotExportCompletedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	exportData.succeed()

	importData := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	importData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotImportStarted(&cp.SnapshotImportStartedEvent{BaseEvent: s.base("IMPORT DATA")})
	})
	importData.cp.UpdateImportedRowCount([]*cp.UpdateImportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "orders", "IN PROGRESS", 100, 60)},
	})
	importData.cp.UpdateImportedRowCount([]*cp.UpdateImportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "orders", "COMPLETED", 100, 100)},
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "items", "COMPLETED", 5, 5)},
	})
	importData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotImportCompleted(&cp.SnapshotImportCompletedEvent{BaseEvent: s.base("IMPORT DATA")})
	})
	importData.succeed()

	finalize := s.start(op, cp.STEP_FINALIZE_SCHEMA)
	finalize.emit(1, func(c cp.ControlPlane) {
		c.FinalizeSchemaStarted(&cp.FinalizeSchemaStartedEvent{BaseEvent: s.base("FINALIZE SCHEMA")})
	})
	finalize.emit(1, func(c cp.ControlPlane) {
		c.FinalizeSchemaCompleted(&cp.FinalizeSchemaCompletedEvent{BaseEvent: s.base("FINALIZE SCHEMA")})
	})
	finalize.succeed()

	end := s.start(op, cp.STEP_END_MIGRATION)
	end.emit(1, func(c cp.ControlPlane) {
		c.MigrationEndStarted(&cp.MigrationEndStartedEvent{BaseEvent: s.base("END MIGRATION")})
	})
	end.emit(1, func(c cp.ControlPlane) { c.MigrationEnded(&cp.MigrationEndedEvent{BaseEvent: s.base("END MIGRATION")}) })
	end.succeed()

	s.assertLog(
		[]scEntry{assess.on("assessment.started")}, []scEntry{assess.on("assessment.completed")},
		[]scEntry{exportSchema.on("schema.export_started")}, []scEntry{exportSchema.on("schema.exported")},
		[]scEntry{analyze.on("schema.analysis_started")}, []scEntry{analyze.on("schema.analyzed")},
		[]scEntry{importSchema.on("schema.import_started")}, []scEntry{importSchema.on("schema.imported")},
		[]scEntry{exportData.on("data.snapshot_export_started")}, []scEntry{exportData.on("data.snapshot_exported")},
		[]scEntry{importData.on("data.snapshot_import_started")}, []scEntry{importData.on("data.snapshot_imported")},
		[]scEntry{finalize.on("schema.finalize_started")}, []scEntry{finalize.on("schema.finalized")},
		[]scEntry{end.on("migration.end_started")}, []scEntry{end.on("migration.ended")},
	)
	assert.Equal(t, []scAttempt{assess.succeeded(), exportSchema.succeeded(), analyze.succeeded(), importSchema.succeeded(),
		exportData.succeeded(), importData.succeeded(), finalize.succeeded(), end.succeeded()}, s.attempts())
	assert.Equal(t, map[string]scProgress{
		"source/export public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 100, Valid: true}, Rows: 100, Attempt: exportData.attempt},
		"source/export public.items":  {Status: "completed", Estimated: sql.NullInt64{Int64: 5, Valid: true}, Rows: 5, Attempt: exportData.attempt},
		"target/import public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 100, Valid: true}, Rows: 100, Attempt: importData.attempt},
		"target/import public.items":  {Status: "completed", Estimated: sql.NullInt64{Int64: 5, Valid: true}, Rows: 5, Attempt: importData.attempt},
	}, s.progress())
	assessment := s.documents("assessment")
	require.Len(t, assessment, 1)
	assert.Equal(t, scDocument{Payload: map[string]any{"PayloadVersion": "1.8", "MigrationComplexity": "LOW"},
		Version: "1.8", Attempt: assess.attempt}, assessment[0])
	analysis := s.documents("schema_analysis")
	require.Len(t, analysis, 1)
	assert.Equal(t, "1.0", analysis[0].Version)
	assert.Equal(t, analyze.attempt, analysis[0].Attempt)
	assert.Equal(t, "2026.12.1", analysis[0].Payload["VoyagerVersion"])
}

// With VOYAGER_OPERATION_ID unset, ClaimStep and CloseStep do nothing and rows
// are written unstamped.
func scWithoutStepClaiming(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	exportData := s.start(uuid.Nil, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	exportData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportStarted(&cp.SnapshotExportStartedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	exportData.cp.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	exportData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportCompleted(&cp.SnapshotExportCompletedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	exportData.succeed()

	s.assertLog([]scEntry{{Name: "data.snapshot_export_started", Value: true}}, []scEntry{{Name: "data.snapshot_exported", Value: true}})
	assert.Empty(t, s.attempts())
	assert.Equal(t, map[string]scProgress{
		"source/export public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 10, Valid: true}, Rows: 10},
	}, s.progress())
}

// A live migration with cutover to target as cmd drives it: export, import and
// archive changes run at once; initiate cutover, then each side processes it.
// Export and import here return normally after cutover; with fall-back,
// fall-forward or a next iteration cmd instead hands off with syscall.Exec
// (a known gap).
func scLiveMigration(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	migrateData := s.plan(cp.STEP_EXPORT_DATA_FROM_SOURCE, cp.STEP_IMPORT_DATA_TO_TARGET, cp.STEP_ARCHIVE_CHANGES)
	cutover := s.plan(cp.STEP_INITIATE_CUTOVER)
	endOp := s.plan(cp.STEP_END_MIGRATION)

	export := s.start(migrateData, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	require.True(t, export.cp.WantsCDCEventCounts())
	export.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportStarted(&cp.SnapshotExportStartedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	export.cp.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "IN PROGRESS", 10, 4)},
	})
	export.cp.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	export.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportCompleted(&cp.SnapshotExportCompletedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	export.cp.ReportCDCResources(&cp.CDCResourcesEvent{BaseEvent: s.base("CDC RESOURCES"),
		ReplicationSlot: "voyager_slot_1", Publication: "voyager_dbz_publication_1"})
	s.waitFor("cdc_resources", func() bool { return s.count("metadata") == 1 })
	export.emit(1, func(c cp.ControlPlane) {
		c.ChangesExportStarted(&cp.ChangesExportStartedEvent{BaseEvent: s.base("EXPORT CHANGES")})
	})

	importData := s.start(migrateData, cp.STEP_IMPORT_DATA_TO_TARGET)
	importData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotImportStarted(&cp.SnapshotImportStartedEvent{BaseEvent: s.base("IMPORT DATA")})
	})
	importData.cp.UpdateImportedRowCount([]*cp.UpdateImportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	importData.emit(1, func(c cp.ControlPlane) {
		c.SnapshotImportCompleted(&cp.SnapshotImportCompletedEvent{BaseEvent: s.base("IMPORT DATA")})
	})
	importData.emit(1, func(c cp.ControlPlane) {
		c.ChangesImportStarted(&cp.ChangesImportStartedEvent{BaseEvent: s.base("IMPORT CHANGES")})
	})

	archive := s.start(migrateData, cp.STEP_ARCHIVE_CHANGES)
	archive.emit(1, func(c cp.ControlPlane) {
		c.ArchiveChangesStarted(&cp.ArchiveChangesStartedEvent{BaseEvent: s.base("ARCHIVE CHANGES")})
	})

	// Streaming ticks. The first counts per table are written; a changed count
	// within CDC_COUNTS_MIN_INTERVAL of that write is skipped, or replaces the
	// first counts if they are not written yet. Either way only the final
	// counts below decide the end state.
	export.cp.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{
		s.cdcCounts("EXPORT CHANGES", "orders", 3, 1, 0, false),
		s.cdcCounts("EXPORT CHANGES", "customers", 1, 0, 0, false),
	})
	export.cp.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{s.cdcCounts("EXPORT CHANGES", "orders", 4, 2, 0, false)})
	importData.cp.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{s.cdcCounts("IMPORT CHANGES", "orders", 2, 1, 0, false)})

	initiate := s.start(cutover, cp.STEP_INITIATE_CUTOVER)
	initiate.emit(1, func(c cp.ControlPlane) {
		c.CutoverInitiateStarted(&cp.CutoverInitiateStartedEvent{BaseEvent: s.base("INITIATE CUTOVER")})
	})
	initiate.emit(1, func(c cp.ControlPlane) {
		c.CutoverInitiated(&cp.CutoverInitiatedEvent{BaseEvent: s.base("INITIATE CUTOVER")})
	})
	initiate.succeed()

	export.cp.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{
		s.cdcCounts("EXPORT CHANGES", "orders", 5, 2, 1, true),
		s.cdcCounts("EXPORT CHANGES", "customers", 2, 0, 1, true),
	})
	export.emit(2, func(c cp.ControlPlane) {
		c.CutoverExportProcessingStarted(&cp.CutoverExportProcessingStartedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
	})
	export.emit(1, func(c cp.ControlPlane) {
		c.CutoverExportProcessed(&cp.CutoverExportProcessedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
	})
	export.succeed()

	importData.cp.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{
		s.cdcCounts("IMPORT CHANGES", "orders", 5, 2, 1, true),
		s.cdcCounts("IMPORT CHANGES", "customers", 2, 0, 1, true),
	})
	importData.emit(2, func(c cp.ControlPlane) {
		c.CutoverImportProcessingStarted(&cp.CutoverImportProcessingStartedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
	})
	importData.emit(1, func(c cp.ControlPlane) {
		c.CutoverImportProcessed(&cp.CutoverImportProcessedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
	})
	importData.succeed()

	archive.emit(1, func(c cp.ControlPlane) {
		c.ArchiveChangesCompleted(&cp.ArchiveChangesCompletedEvent{BaseEvent: s.base("ARCHIVE CHANGES")})
	})
	archive.succeed()

	end := s.start(endOp, cp.STEP_END_MIGRATION)
	end.emit(1, func(c cp.ControlPlane) {
		c.MigrationEndStarted(&cp.MigrationEndStartedEvent{BaseEvent: s.base("END MIGRATION")})
	})
	end.emit(1, func(c cp.ControlPlane) { c.MigrationEnded(&cp.MigrationEndedEvent{BaseEvent: s.base("END MIGRATION")}) })
	end.succeed()

	s.assertLog(
		[]scEntry{export.on("data.snapshot_export_started")},
		[]scEntry{export.on("data.snapshot_exported")},
		[]scEntry{export.on("data.changes_export_started")},
		[]scEntry{importData.on("data.snapshot_import_started")},
		[]scEntry{importData.on("data.snapshot_imported")},
		[]scEntry{importData.on("data.changes_import_started")},
		[]scEntry{archive.on("archive_changes.started")},
		[]scEntry{initiate.on("cutover.initiate_started")},
		[]scEntry{initiate.on("cutover.initiated")},
		// One statement: detecting cutover completes the changes phase.
		[]scEntry{export.on("cutover.export_processing_started"), export.on("data.changes_exported")},
		[]scEntry{export.on("cutover.export_processed")},
		[]scEntry{importData.on("cutover.import_processing_started"), importData.on("data.changes_imported")},
		[]scEntry{importData.on("cutover.import_processed")},
		[]scEntry{archive.on("archive_changes.completed")},
		[]scEntry{end.on("migration.end_started")},
		[]scEntry{end.on("migration.ended")},
	)
	current := s.current()
	assert.True(t, current["cutover.export_processed"].Value && current["cutover.import_processed"].Value, "cutover complete")
	assert.Equal(t, []scAttempt{export.succeeded(), importData.succeeded(), archive.succeeded(), initiate.succeeded(),
		end.succeeded()}, s.attempts())
	// The live backlog (export minus import counts) is zero for every table.
	assert.Equal(t, map[string]scProgress{
		"source/export public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 10, Valid: true}, Rows: 10,
			Inserts: 5, Updates: 2, Deletes: 1, Attempt: export.attempt},
		"source/export public.customers": {Status: "not_started", Inserts: 2, Deletes: 1, Attempt: export.attempt},
		"target/import public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 10, Valid: true}, Rows: 10,
			Inserts: 5, Updates: 2, Deletes: 1, Attempt: importData.attempt},
		"target/import public.customers": {Status: "not_started", Inserts: 2, Deletes: 1, Attempt: importData.attempt},
	}, s.progress())
	assert.Equal(t, []scDocument{{Payload: map[string]any{"source_db_type": "postgresql",
		"replication_slot": "voyager_slot_1", "publication": "voyager_dbz_publication_1"}, Version: "1.0", Attempt: export.attempt}},
		s.documents("cdc_resources"))
}

// Re-runs of the live export: a resume re-sends its started entries, a run
// that failed after detecting cutover re-sends the detection and then processes it,
// and a run that finds cutover processed re-sends only the done entries.
func scResumedExport(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_EXPORT_DATA_FROM_SOURCE)
	changesStarted := func(c cp.ControlPlane) {
		c.ChangesExportStarted(&cp.ChangesExportStartedEvent{BaseEvent: s.base("EXPORT CHANGES")})
	}
	processingStarted := func(c cp.ControlPlane) {
		c.CutoverExportProcessingStarted(&cp.CutoverExportProcessingStartedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
	}
	processed := func(c cp.ControlPlane) {
		c.CutoverExportProcessed(&cp.CutoverExportProcessedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
	}

	first := s.start(op, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	first.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportStarted(&cp.SnapshotExportStartedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	first.emit(1, func(c cp.ControlPlane) {
		c.SnapshotExportCompleted(&cp.SnapshotExportCompletedEvent{BaseEvent: s.base("EXPORT DATA")})
	})
	cdcResources := func(c cp.ControlPlane) {
		c.ReportCDCResources(&cp.CDCResourcesEvent{BaseEvent: s.base("CDC RESOURCES"),
			ReplicationSlot: "voyager_slot_1", Publication: "voyager_dbz_publication_1"})
	}
	cdcResources(first.cp)
	s.waitFor("cdc_resources", func() bool { return s.count("metadata") == 1 })
	first.emit(1, changesStarted)
	first.fail(errors.New("debezium exited"))

	// Resume: already streaming, so changes_export_started is re-sent and stays
	// true, and the slot and publication are reported again.
	second := s.start(op, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	cdcResources(second.cp)
	s.waitFor("cdc_resources of the resume", func() bool { return s.count("metadata") == 2 })
	second.emit(1, changesStarted)
	assert.Equal(t, second.on("data.changes_export_started"), s.current()["data.changes_export_started"])
	second.emit(2, processingStarted)
	second.fail(errors.New("processing cutover failed"))

	// Cutover detected but not processed: the detection is re-sent, then
	// processed.
	third := s.start(op, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	third.emit(2, processingStarted)
	third.emit(1, processed)
	third.succeed()
	settled := s.current()

	// Cutover already processed: only the done entries are re-sent, and the
	// command exits non-zero.
	fourth := s.start(op, cp.STEP_EXPORT_DATA_FROM_SOURCE)
	fourth.emit(1, func(c cp.ControlPlane) {
		c.ChangesExportCompleted(&cp.ChangesExportCompletedEvent{BaseEvent: s.base("EXPORT CHANGES")})
	})
	fourth.emit(1, processed)
	fourth.fail(errors.New("cutover already processed"))

	s.assertLog(
		[]scEntry{first.on("data.snapshot_export_started")},
		[]scEntry{first.on("data.snapshot_exported")},
		[]scEntry{first.on("data.changes_export_started")},
		[]scEntry{second.on("data.changes_export_started")},
		[]scEntry{second.on("cutover.export_processing_started"), second.on("data.changes_exported")},
		[]scEntry{third.on("cutover.export_processing_started"), third.on("data.changes_exported")},
		[]scEntry{third.on("cutover.export_processed")},
		[]scEntry{fourth.on("data.changes_exported")},
		[]scEntry{fourth.on("cutover.export_processed")},
	)
	values := func(m map[string]scEntry) map[string]bool {
		result := map[string]bool{}
		for name, e := range m {
			result[name] = e.Value
		}
		return result
	}
	assert.Equal(t, values(settled), values(s.current()), "re-sent done entries change no value")
	assert.Equal(t, map[string]bool{"data.snapshot_export_started": true, "data.snapshot_exported": true,
		"data.changes_export_started": true, "data.changes_exported": true,
		"cutover.export_processing_started": true, "cutover.export_processed": true}, values(s.current()))
	assert.Equal(t, []scAttempt{first.failed("debezium exited"), second.failed("processing cutover failed"),
		third.succeeded(), fourth.failed("cutover already processed")}, s.attempts())
	resources := map[string]any{"source_db_type": "postgresql",
		"replication_slot": "voyager_slot_1", "publication": "voyager_dbz_publication_1"}
	assert.Equal(t, []scDocument{{Payload: resources, Version: "1.0", Attempt: first.attempt},
		{Payload: resources, Version: "1.0", Attempt: second.attempt}}, s.documents("cdc_resources"))
}

// Re-runs of the live import: a --start-clean re-run's snapshot start unsets
// snapshot_imported until the snapshot is loaded again; a resume with nothing
// to load re-sends only snapshot_imported, which repairs a lost first write.
func scResumedImport(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_IMPORT_DATA_TO_TARGET)
	snapshotStarted := func(c cp.ControlPlane) {
		c.SnapshotImportStarted(&cp.SnapshotImportStartedEvent{BaseEvent: s.base("IMPORT DATA")})
	}
	snapshotImported := func(c cp.ControlPlane) {
		c.SnapshotImportCompleted(&cp.SnapshotImportCompletedEvent{BaseEvent: s.base("IMPORT DATA")})
	}
	changesStarted := func(c cp.ControlPlane) {
		c.ChangesImportStarted(&cp.ChangesImportStartedEvent{BaseEvent: s.base("IMPORT CHANGES")})
	}

	first := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	first.emit(1, snapshotStarted)
	first.cp.UpdateImportedRowCount([]*cp.UpdateImportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	first.emit(1, snapshotImported)
	first.emit(1, changesStarted)
	// Lets the progress writes land before the close; a write after it is refused.
	first.cp.Finalize()
	first.fail(errors.New("target unreachable"))

	second := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	second.emit(2, snapshotStarted)
	assert.Equal(t, second.off("data.snapshot_imported"), s.current()["data.snapshot_imported"])
	second.cp.UpdateImportedRowCount([]*cp.UpdateImportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("IMPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	second.emit(1, snapshotImported)
	second.emit(1, changesStarted)
	second.cp.Finalize()
	second.fail(errors.New("interrupted"))

	third := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	third.emit(1, snapshotImported)
	third.emit(1, changesStarted)
	third.succeed()

	s.assertLog(
		[]scEntry{first.on("data.snapshot_import_started")},
		[]scEntry{first.on("data.snapshot_imported")},
		[]scEntry{first.on("data.changes_import_started")},
		[]scEntry{second.on("data.snapshot_import_started"), second.off("data.snapshot_imported")},
		[]scEntry{second.on("data.snapshot_imported")},
		[]scEntry{second.on("data.changes_import_started")},
		[]scEntry{third.on("data.snapshot_imported")},
		[]scEntry{third.on("data.changes_import_started")},
	)
	assert.Equal(t, currentOf(second.on("data.snapshot_import_started"), third.on("data.snapshot_imported"),
		third.on("data.changes_import_started")), s.current())
	assert.Equal(t, []scAttempt{first.failed("target unreachable"), second.failed("interrupted"), third.succeeded()}, s.attempts())
	// Last-writer stamp: the resume wrote no snapshot progress.
	assert.Equal(t, map[string]scProgress{
		"target/import public.orders": {Status: "completed", Estimated: sql.NullInt64{Int64: 10, Valid: true}, Rows: 10, Attempt: second.attempt},
	}, s.progress())
}

// The import side of cutover re-runs: a run that failed after detecting cutover
// re-sends the detection and then processes it, and a run that finds cutover
// processed re-sends only the done entries.
func scResumedImportCutover(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_IMPORT_DATA_TO_TARGET)
	processingStarted := func(c cp.ControlPlane) {
		c.CutoverImportProcessingStarted(&cp.CutoverImportProcessingStartedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
	}
	processed := func(c cp.ControlPlane) {
		c.CutoverImportProcessed(&cp.CutoverImportProcessedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
	}

	first := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	first.emit(1, func(c cp.ControlPlane) {
		c.ChangesImportStarted(&cp.ChangesImportStartedEvent{BaseEvent: s.base("IMPORT CHANGES")})
	})
	first.emit(2, processingStarted)
	first.fail(errors.New("post-cutover processing failed"))

	second := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	second.emit(2, processingStarted)
	second.emit(1, processed)
	second.succeed()

	third := s.start(op, cp.STEP_IMPORT_DATA_TO_TARGET)
	third.emit(1, func(c cp.ControlPlane) {
		c.ChangesImportCompleted(&cp.ChangesImportCompletedEvent{BaseEvent: s.base("IMPORT CHANGES")})
	})
	third.emit(1, processed)
	third.fail(errors.New("cutover already processed"))

	s.assertLog(
		[]scEntry{first.on("data.changes_import_started")},
		[]scEntry{first.on("cutover.import_processing_started"), first.on("data.changes_imported")},
		[]scEntry{second.on("cutover.import_processing_started"), second.on("data.changes_imported")},
		[]scEntry{second.on("cutover.import_processed")},
		[]scEntry{third.on("data.changes_imported")},
		[]scEntry{third.on("cutover.import_processed")},
	)
	assert.Equal(t, currentOf(first.on("data.changes_import_started"), second.on("cutover.import_processing_started"),
		third.on("data.changes_imported"), third.on("cutover.import_processed")), s.current())
	assert.Equal(t, []scAttempt{first.failed("post-cutover processing failed"), second.succeeded(),
		third.failed("cutover already processed")}, s.attempts())
}

// export schema runs assess-migration as a child process with the env from
// ChildProcessEnv: the child joins the parent's step execution, stamps its rows
// with it and never closes it.
func scChildJoinsParent(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_EXPORT_SCHEMA)
	exportSchema := s.start(op, cp.STEP_EXPORT_SCHEMA)
	exportSchema.emit(1, func(c cp.ControlPlane) {
		c.ExportSchemaStarted(&cp.ExportSchemaStartedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	})

	var joinID string
	for _, kv := range exportSchema.cp.ChildProcessEnv([]string{OPERATION_ID_ENV_VAR + "=" + op.String()}, true) {
		name, value, _ := strings.Cut(kv, "=")
		require.NotEqual(t, OPERATION_ID_ENV_VAR, name, "the child must not claim")
		if name == STEP_EXECUTION_ID_ENV_VAR {
			joinID = value
		}
	}
	require.Equal(t, fmt.Sprint(exportSchema.attempt), joinID)

	t.Setenv(STEP_EXECUTION_ID_ENV_VAR, joinID)
	child := &command{s: s, cp: s.initCommand(uuid.Nil), step: cp.STEP_ASSESS_MIGRATION, attempt: exportSchema.attempt}
	t.Setenv(STEP_EXECUTION_ID_ENV_VAR, "")
	require.NoError(t, child.cp.ClaimStep(s.migrationUUID, cp.STEP_ASSESS_MIGRATION, func(error) {}))
	child.emit(1, func(c cp.ControlPlane) {
		c.MigrationAssessmentStarted(&cp.MigrationAssessmentStartedEvent{BaseEvent: s.base("ASSESS MIGRATION")})
	})
	child.emit(1, func(c cp.ControlPlane) {
		c.MigrationAssessmentCompleted(&cp.MigrationAssessmentCompletedEvent{BaseEvent: s.base("ASSESS MIGRATION"),
			Report: `{"PayloadVersion":"1.8"}`})
	})
	child.cp.Finalize()
	require.NoError(t, child.cp.CloseStep(nil))
	assert.Equal(t, []scAttempt{{ID: exportSchema.attempt, Step: cp.STEP_EXPORT_SCHEMA, Status: "running"}}, s.attempts())

	exportSchema.emit(1, func(c cp.ControlPlane) {
		c.ExportSchemaCompleted(&cp.ExportSchemaCompletedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	})
	exportSchema.succeed()

	s.assertLog(
		[]scEntry{exportSchema.on("schema.export_started")},
		[]scEntry{exportSchema.on("assessment.started")},
		[]scEntry{exportSchema.on("assessment.completed")},
		[]scEntry{exportSchema.on("schema.exported")},
	)
	assert.Equal(t, []scAttempt{exportSchema.succeeded()}, s.attempts())
	assessment := s.documents("assessment")
	require.Len(t, assessment, 1)
	assert.Equal(t, exportSchema.attempt, assessment[0].Attempt)
}

const scRecordingFailed = "recording the step's completion in the control plane failed: "

// The command succeeds but its done entry cannot be written: the step closes
// failed, so the platform does not read the missing entry as success.
func scDoneWriteFails(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_EXPORT_SCHEMA)
	exportSchema := s.start(op, cp.STEP_EXPORT_SCHEMA)
	exportSchema.emit(1, func(c cp.ControlPlane) {
		c.ExportSchemaStarted(&cp.ExportSchemaStartedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	})
	s.rejectEntry("schema.exported")
	exportSchema.cp.ExportSchemaCompleted(&cp.ExportSchemaCompletedEvent{BaseEvent: s.base("EXPORT SCHEMA")})
	exportSchema.succeed()

	assert.Equal(t, currentOf(exportSchema.on("schema.export_started")), s.current())
	attempts := s.attempts()
	require.Len(t, attempts, 1)
	assert.Equal(t, "failed", attempts[0].Status)
	assert.True(t, strings.HasPrefix(attempts[0].Error.String, scRecordingFailed), attempts[0].Error.String)
}

// scCutoverSide is one side of cutover to target: the live export or the live
// import, with its events and the entries they write.
type scCutoverSide struct {
	name string
	step string

	changesStarted, processingStarted, processed func(cp.ControlPlane)

	changesStartedEntry, changesDoneEntry, processingStartedEntry, processedEntry string
}

func scExportCutover(s *scenario) scCutoverSide {
	return scCutoverSide{
		name: "export",
		step: cp.STEP_EXPORT_DATA_FROM_SOURCE,
		changesStarted: func(c cp.ControlPlane) {
			c.ChangesExportStarted(&cp.ChangesExportStartedEvent{BaseEvent: s.base("EXPORT CHANGES")})
		},
		processingStarted: func(c cp.ControlPlane) {
			c.CutoverExportProcessingStarted(&cp.CutoverExportProcessingStartedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
		},
		processed: func(c cp.ControlPlane) {
			c.CutoverExportProcessed(&cp.CutoverExportProcessedEvent{BaseEvent: s.base("EXPORT CUTOVER")})
		},
		changesStartedEntry: "data.changes_export_started", changesDoneEntry: "data.changes_exported",
		processingStartedEntry: "cutover.export_processing_started", processedEntry: "cutover.export_processed",
	}
}

func scImportCutover(s *scenario) scCutoverSide {
	return scCutoverSide{
		name: "import",
		step: cp.STEP_IMPORT_DATA_TO_TARGET,
		changesStarted: func(c cp.ControlPlane) {
			c.ChangesImportStarted(&cp.ChangesImportStartedEvent{BaseEvent: s.base("IMPORT CHANGES")})
		},
		processingStarted: func(c cp.ControlPlane) {
			c.CutoverImportProcessingStarted(&cp.CutoverImportProcessingStartedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
		},
		processed: func(c cp.ControlPlane) {
			c.CutoverImportProcessed(&cp.CutoverImportProcessedEvent{BaseEvent: s.base("IMPORT CUTOVER")})
		},
		changesStartedEntry: "data.changes_import_started", changesDoneEntry: "data.changes_imported",
		processingStartedEntry: "cutover.import_processing_started", processedEntry: "cutover.import_processed",
	}
}

// A side that processed cutover is re-run before the other side has. Cutover is
// not complete, so the command does not exit early: it goes through detection
// again, and the re-sent detection unsets the side's processed entry until it
// is processed again.
func scRerunAfterOwnSideProcessedCutover(t *testing.T, db *sql.DB, sideOf func(*scenario) scCutoverSide) {
	s := newScenario(t, db)
	side := sideOf(s)
	op := s.plan(side.step)

	first := s.start(op, side.step)
	first.emit(1, side.changesStarted)
	first.emit(2, side.processingStarted)
	first.emit(1, side.processed)
	first.succeed()

	second := s.start(op, side.step)
	second.emit(3, side.processingStarted)
	assert.Equal(t, second.off(side.processedEntry), s.current()[side.processedEntry])
	second.emit(1, side.processed)
	second.succeed()

	s.assertLog(
		[]scEntry{first.on(side.changesStartedEntry)},
		[]scEntry{first.on(side.processingStartedEntry), first.on(side.changesDoneEntry)},
		[]scEntry{first.on(side.processedEntry)},
		[]scEntry{second.on(side.processingStartedEntry), second.on(side.changesDoneEntry), second.off(side.processedEntry)},
		[]scEntry{second.on(side.processedEntry)},
	)
	assert.Equal(t, currentOf(first.on(side.changesStartedEntry), second.on(side.processingStartedEntry),
		second.on(side.changesDoneEntry), second.on(side.processedEntry)), s.current())
	assert.Equal(t, []scAttempt{first.succeeded(), second.succeeded()}, s.attempts())
}

// The cutover detection statement carries the side's changes done entry: when
// it cannot be written, neither of its entries is, and the step closes failed.
func scCutoverWriteFails(t *testing.T, db *sql.DB, sideOf func(*scenario) scCutoverSide) {
	s := newScenario(t, db)
	side := sideOf(s)
	op := s.plan(side.step)
	command := s.start(op, side.step)
	command.emit(1, side.changesStarted)
	s.rejectEntry(side.changesDoneEntry)
	side.processingStarted(command.cp)
	command.succeed()

	assert.Equal(t, currentOf(command.on(side.changesStartedEntry)), s.current())
	attempts := s.attempts()
	require.Len(t, attempts, 1)
	assert.Equal(t, "failed", attempts[0].Status)
	assert.True(t, strings.HasPrefix(attempts[0].Error.String, scRecordingFailed), attempts[0].Error.String)
}

// Cutover is processed but its processed entry cannot be written: the step
// closes failed, so the platform does not wait on an entry that never comes.
func scCutoverProcessedWriteFails(t *testing.T, db *sql.DB, sideOf func(*scenario) scCutoverSide) {
	s := newScenario(t, db)
	side := sideOf(s)
	op := s.plan(side.step)
	command := s.start(op, side.step)
	command.emit(1, side.changesStarted)
	command.emit(2, side.processingStarted)
	s.rejectEntry(side.processedEntry)
	side.processed(command.cp)
	command.succeed()

	assert.Equal(t, currentOf(command.on(side.changesStartedEntry), command.on(side.processingStartedEntry),
		command.on(side.changesDoneEntry)), s.current())
	attempts := s.attempts()
	require.Len(t, attempts, 1)
	assert.Equal(t, "failed", attempts[0].Status)
	assert.True(t, strings.HasPrefix(attempts[0].Error.String, scRecordingFailed), attempts[0].Error.String)
}

// The controller stops a running step execution (a cancel). The command's own
// close then changes nothing and reports it, and a new run claims the step as
// a new attempt.
func scStoppedThenClaimedAgain(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_IMPORT_SCHEMA)
	first := s.start(op, cp.STEP_IMPORT_SCHEMA)
	first.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaStarted(&cp.ImportSchemaStartedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	_, err := db.Exec(`UPDATE voyager_core.step_execution SET status = 'stopped', finished_at = now() WHERE id = $1`, first.attempt)
	require.NoError(t, err)
	assert.ErrorContains(t, first.cp.CloseStep(errors.New("control plane step lost")), "it is no longer running")

	second := s.start(op, cp.STEP_IMPORT_SCHEMA)
	second.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaStarted(&cp.ImportSchemaStartedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	second.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaCompleted(&cp.ImportSchemaCompletedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	second.succeed()

	s.assertLog(
		[]scEntry{first.on("schema.import_started")},
		[]scEntry{second.on("schema.import_started")},
		[]scEntry{second.on("schema.imported")},
	)
	assert.Equal(t, []scAttempt{{ID: first.attempt, Step: cp.STEP_IMPORT_SCHEMA, Status: "stopped"}, second.succeeded()}, s.attempts())
}

// A failed command sends no done event, and its exit handler closes the step
// failed with the command's error.
func scCommandError(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_IMPORT_SCHEMA)
	importSchema := s.start(op, cp.STEP_IMPORT_SCHEMA)
	importSchema.emit(1, func(c cp.ControlPlane) {
		c.ImportSchemaStarted(&cp.ImportSchemaStartedEvent{BaseEvent: s.base("IMPORT SCHEMA")})
	})
	importSchema.fail(errors.New(`import schema: relation "orders" already exists`))

	assert.Equal(t, currentOf(importSchema.on("schema.import_started")), s.current())
	assert.Equal(t, []scAttempt{importSchema.failed(`import schema: relation "orders" already exists`)}, s.attempts())
}

// With step claiming on, every write needs a held step execution; without one
// nothing is written.
func scNoStepExecutionHeld(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_EXPORT_DATA_FROM_SOURCE)
	controlPlane := s.initCommand(op)
	controlPlane.SnapshotExportStarted(&cp.SnapshotExportStartedEvent{BaseEvent: s.base("EXPORT DATA")})
	controlPlane.UpdateExportedRowCount([]*cp.UpdateExportedRowCountEvent{
		{BaseUpdateRowCountEvent: s.rowCount("EXPORT DATA", "orders", "COMPLETED", 10, 10)},
	})
	controlPlane.ReportCDCResources(&cp.CDCResourcesEvent{BaseEvent: s.base("CDC RESOURCES"),
		ReplicationSlot: "voyager_slot_1", Publication: "voyager_dbz_publication_1"})
	controlPlane.UpdateCDCEventCounts([]*cp.UpdateCDCEventCountsEvent{s.cdcCounts("EXPORT CHANGES", "orders", 1, 0, 0, true)})
	controlPlane.SnapshotExportCompleted(&cp.SnapshotExportCompletedEvent{BaseEvent: s.base("EXPORT DATA")})
	controlPlane.Finalize()
	require.NoError(t, controlPlane.CloseStep(nil))

	for _, table := range []string{"migration_state", "metadata", "table_data_progress", "step_execution"} {
		assert.Zero(t, s.count(table), table)
	}
}

// One running attempt per step: a second claim fails and leaves the first
// attempt running.
func scSecondClaim(t *testing.T, db *sql.DB) {
	s := newScenario(t, db)
	op := s.plan(cp.STEP_ARCHIVE_CHANGES)
	archive := s.start(op, cp.STEP_ARCHIVE_CHANGES)

	second := s.initCommand(op)
	err := second.ClaimStep(s.migrationUUID, cp.STEP_ARCHIVE_CHANGES, func(error) {})
	assert.ErrorContains(t, err, "already running")
	second.Finalize()
	assert.Equal(t, []scAttempt{{ID: archive.attempt, Step: cp.STEP_ARCHIVE_CHANGES, Status: "running"}}, s.attempts())

	archive.emit(1, func(c cp.ControlPlane) {
		c.ArchiveChangesStarted(&cp.ArchiveChangesStartedEvent{BaseEvent: s.base("ARCHIVE CHANGES")})
	})
	archive.emit(1, func(c cp.ControlPlane) {
		c.ArchiveChangesCompleted(&cp.ArchiveChangesCompletedEvent{BaseEvent: s.base("ARCHIVE CHANGES")})
	})
	archive.succeed()
	assert.Equal(t, []scAttempt{archive.succeeded()}, s.attempts())
}

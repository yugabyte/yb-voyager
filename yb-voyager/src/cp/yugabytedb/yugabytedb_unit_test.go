//go:build unit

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
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

// A phase with no step never fails its step when its done entry fails to write.
func TestEveryMigrationPhaseHasAStep(t *testing.T) {
	for eventType := range migrationPhases {
		assert.Contains(t, stepForEventType, eventType)
	}
}

func TestArchiveChangesPhase(t *testing.T) {
	phase := migrationPhases["ARCHIVE CHANGES"]
	assert.Equal(t, "archive_changes.started", phase.startedEntry)
	assert.Equal(t, "archive_changes.completed", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_ARCHIVE_CHANGES, stepForEventType["ARCHIVE CHANGES"])
}

func TestExportChangesPhase(t *testing.T) {
	phase := migrationPhases["EXPORT CHANGES"]
	assert.Equal(t, "data.changes_export_started", phase.startedEntry)
	assert.Equal(t, "data.changes_exported", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_EXPORT_DATA_FROM_SOURCE, stepForEventType["EXPORT CHANGES"])
}

func TestImportChangesPhase(t *testing.T) {
	phase := migrationPhases["IMPORT CHANGES"]
	assert.Equal(t, "data.changes_import_started", phase.startedEntry)
	assert.Equal(t, "data.changes_imported", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_IMPORT_DATA_TO_TARGET, stepForEventType["IMPORT CHANGES"])
}

func TestEndMigrationPhase(t *testing.T) {
	phase := migrationPhases["END MIGRATION"]
	assert.Equal(t, "migration.end_started", phase.startedEntry)
	assert.Equal(t, "migration.ended", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_END_MIGRATION, stepForEventType["END MIGRATION"])
}

func TestCutoverPhases(t *testing.T) {
	export := migrationPhases["EXPORT CUTOVER"]
	assert.Equal(t, "cutover.export_processing_started", export.startedEntry)
	assert.Equal(t, "cutover.export_processed", export.doneEntry)
	assert.Equal(t, "", export.metadataKind)
	assert.Equal(t, controlPlane.STEP_EXPORT_DATA_FROM_SOURCE, stepForEventType["EXPORT CUTOVER"])

	imp := migrationPhases["IMPORT CUTOVER"]
	assert.Equal(t, "cutover.import_processing_started", imp.startedEntry)
	assert.Equal(t, "cutover.import_processed", imp.doneEntry)
	assert.Equal(t, "", imp.metadataKind)
	assert.Equal(t, controlPlane.STEP_IMPORT_DATA_TO_TARGET, stepForEventType["IMPORT CUTOVER"])
}

func TestCutoverProcessingStartedCompletesTheChangesPhase(t *testing.T) {
	id := uuid.New()
	ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 2)}
	ydb.CutoverExportProcessingStarted(&controlPlane.CutoverExportProcessingStartedEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CUTOVER", MigrationUUID: id}})
	ydb.CutoverImportProcessingStarted(&controlPlane.CutoverImportProcessingStartedEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: "IMPORT CUTOVER", MigrationUUID: id}})
	exportEvent := <-ydb.eventChan
	importEvent := <-ydb.eventChan
	ydb.waitGroup.Done()
	ydb.waitGroup.Done()
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "EXPORT CUTOVER", Status: STATUS_IN_PROGRESS, CompletesPhase: "EXPORT CHANGES"}, exportEvent)
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "IMPORT CUTOVER", Status: STATUS_IN_PROGRESS, CompletesPhase: "IMPORT CHANGES"}, importEvent)
}

func TestCutoverProcessedCompletesNoPhase(t *testing.T) {
	id := uuid.New()
	ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 2)}
	ydb.CutoverExportProcessed(&controlPlane.CutoverExportProcessedEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CUTOVER", MigrationUUID: id}})
	ydb.CutoverImportProcessed(&controlPlane.CutoverImportProcessedEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: "IMPORT CUTOVER", MigrationUUID: id}})
	exportEvent := <-ydb.eventChan
	importEvent := <-ydb.eventChan
	ydb.waitGroup.Done()
	ydb.waitGroup.Done()
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "EXPORT CUTOVER", Status: STATUS_COMPLETED}, exportEvent)
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "IMPORT CUTOVER", Status: STATUS_COMPLETED}, importEvent)
}

func TestPhaseStartedStatementPlaceholders(t *testing.T) {
	placeholder := regexp.MustCompile(`\$(\d+)`)
	stepExecutionID := int64(7)
	changes := migrationPhases["EXPORT CHANGES"]
	for _, tc := range []struct {
		completed *migrationPhase
		stamp     *int64
	}{{nil, nil}, {nil, &stepExecutionID}, {&changes, nil}, {&changes, &stepExecutionID}} {
		name := fmt.Sprintf("completed=%t stamped=%t", tc.completed != nil, tc.stamp != nil)
		cmd, args := phaseStartedStatement("m", migrationPhases["EXPORT CUTOVER"], tc.completed, tc.stamp)
		highest := 0
		for _, m := range placeholder.FindAllStringSubmatch(cmd, -1) {
			n, err := strconv.Atoi(m[1])
			require.NoError(t, err)
			highest = max(highest, n)
		}
		assert.Equal(t, len(args), highest, name)
		assert.Equal(t, []any{"m", "cutover.export_processing_started", "cutover.export_processed"}, args[:3], name)
		if tc.completed != nil {
			assert.Equal(t, "data.changes_exported", args[3], name)
			assert.Contains(t, cmd, "completed AS", name)
		} else {
			assert.NotContains(t, cmd, "completed AS", name)
		}
		if tc.stamp != nil {
			assert.Equal(t, stepExecutionID, args[len(args)-1], name)
			assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN, name)
		} else {
			assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN, name)
		}
	}
}

func TestADroppedDoneEventFailsItsStep(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name     string
		send     func(ydb *YugabyteDB)
		recorded bool
	}{
		{"done event of the held step", func(ydb *YugabyteDB) {
			ydb.CutoverExportProcessed(&controlPlane.CutoverExportProcessedEvent{
				BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CUTOVER", MigrationUUID: id}})
		}, true},
		{"started event that completes the held step's phase", func(ydb *YugabyteDB) {
			ydb.CutoverExportProcessingStarted(&controlPlane.CutoverExportProcessingStartedEvent{
				BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CUTOVER", MigrationUUID: id}})
		}, true},
		{"plain started event", func(ydb *YugabyteDB) {
			ydb.ChangesExportStarted(&controlPlane.ChangesExportStartedEvent{
				BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CHANGES", MigrationUUID: id}})
		}, false},
		{"done event of another step", func(ydb *YugabyteDB) {
			ydb.CutoverImportProcessed(&controlPlane.CutoverImportProcessedEvent{
				BaseEvent: controlPlane.BaseEvent{EventType: "IMPORT CUTOVER", MigrationUUID: id}})
		}, false},
	} {
		held := &stepExecution{step: controlPlane.STEP_EXPORT_DATA_FROM_SOURCE}
		ydb := &YugabyteDB{eventChan: make(chan MigrationEvent), stepExecution: held}
		tc.send(ydb)
		if tc.recorded {
			assert.ErrorContains(t, held.doneErr, "event queue is full", tc.name)
		} else {
			assert.NoError(t, held.doneErr, tc.name)
		}
	}
}

func cdcEvent(eventType, table string, inserts, updates, deletes int64, final bool) *controlPlane.UpdateCDCEventCountsEvent {
	return &controlPlane.UpdateCDCEventCountsEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: eventType, SchemaNames: []string{"public"}},
		TableName: table, Inserts: inserts, Updates: updates, Deletes: deletes, Final: final,
	}
}

func TestCDCCountsDue(t *testing.T) {
	now := time.Now()
	sent := func(ago time.Duration, inserts int64) sentCDCCounts {
		return sentCDCCounts{at: now.Add(-ago), inserts: inserts}
	}
	key := cdcCountsKey(TableCDCCounts{EventType: "EXPORT CHANGES", SchemaName: "public", TableName: "orders"})
	for _, tc := range []struct {
		name  string
		last  map[string]sentCDCCounts
		event *controlPlane.UpdateCDCEventCountsEvent
		want  bool
	}{
		{"never written", map[string]sentCDCCounts{}, cdcEvent("EXPORT CHANGES", "orders", 0, 0, 0, false), true},
		{"changed, interval passed", map[string]sentCDCCounts{key: sent(6*time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 2, 0, 0, false), true},
		{"changed, within interval", map[string]sentCDCCounts{key: sent(2*time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 2, 0, 0, false), false},
		{"unchanged, interval passed", map[string]sentCDCCounts{key: sent(time.Minute, 1)}, cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, false), false},
		{"final, within interval and unchanged", map[string]sentCDCCounts{key: sent(time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, true), true},
		{"other stream not throttled", map[string]sentCDCCounts{key: sent(time.Second, 1)}, cdcEvent("IMPORT CHANGES", "orders", 2, 0, 0, false), true},
	} {
		due := cdcCountsDue(tc.last, []*controlPlane.UpdateCDCEventCountsEvent{tc.event}, now)
		assert.Equal(t, tc.want, len(due) == 1, tc.name)
	}
}

func TestCDCCountsDueWritesATableListedTwiceOnce(t *testing.T) {
	due := cdcCountsDue(map[string]sentCDCCounts{}, []*controlPlane.UpdateCDCEventCountsEvent{
		cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, false),
		cdcEvent("EXPORT CHANGES", "items", 5, 0, 0, false),
		cdcEvent("EXPORT CHANGES", "orders", 3, 2, 1, false),
	}, time.Now())
	require.Len(t, due, 2)
	assert.Equal(t, "orders", due[0].TableName)
	assert.Equal(t, []int64{3, 2, 1}, []int64{due[0].Inserts, due[0].Updates, due[0].Deletes})
	assert.Equal(t, "items", due[1].TableName)
}

func TestCDCCountsStatementSetsOnlyTheCDCColumns(t *testing.T) {
	id := uuid.New()
	cmd, args, err := cdcCountsStatement([]TableCDCCounts{
		{MigrationUUID: id, EventType: "EXPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 3, Updates: 2, Deletes: 1},
		{MigrationUUID: id, EventType: "IMPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 1},
	}, nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)

	insertColumns := regexp.MustCompile(`(?s)INSERT INTO \S+ \((.*?)\)`).FindStringSubmatch(cmd)
	require.Len(t, insertColumns, 2)
	assert.Equal(t, []string{"migration_id", "db_role", "direction", "schema_name", "table_name",
		"cdc_inserts", "cdc_updates", "cdc_deletes", "updated_at"}, splitColumns(insertColumns[1]))

	_, setClause, found := strings.Cut(cmd, "DO UPDATE SET")
	require.True(t, found)
	var assigned []string
	for _, assignment := range strings.Split(setClause, ",") {
		column, _, _ := strings.Cut(assignment, "=")
		assigned = append(assigned, strings.TrimSpace(column))
	}
	assert.Equal(t, []string{"cdc_inserts", "cdc_updates", "cdc_deletes", "updated_at"}, assigned)

	// names are bound, never spliced
	assert.NotContains(t, cmd, "orders")
	assert.Equal(t, []any{
		[]string{id.String(), id.String()},
		[]string{"source", "target"},
		[]string{"export", "import"},
		[]string{"public", "public"},
		[]string{"orders", "orders"},
		[]int64{3, 1},
		[]int64{2, 0},
		[]int64{1, 0},
	}, args)
}

func splitColumns(list string) []string {
	var columns []string
	for _, column := range strings.Split(list, ",") {
		columns = append(columns, strings.TrimSpace(column))
	}
	return columns
}

func TestCDCCountsStatementRejectsAnUnknownStream(t *testing.T) {
	_, _, err := cdcCountsStatement([]TableCDCCounts{{EventType: "EXPORT DATA", TableName: "orders"}}, nil)
	assert.ErrorContains(t, err, `unknown CDC counts event type "EXPORT DATA"`)
}

// cdcCountsTestDB has no publisher running: tests write the pending counts
// themselves, through writes, which records each write and returns the next
// error from errs (nil once errs is used up).
func cdcCountsTestDB(errs ...error) (*YugabyteDB, *[][]TableCDCCounts) {
	var writes [][]TableCDCCounts
	ydb := &YugabyteDB{
		pendingCDCCounts: map[string]TableCDCCounts{},
		lastCDCCounts:    map[string]sentCDCCounts{},
		cdcCountsWake:    make(chan struct{}, 1),
	}
	ydb.writeCDCCounts = func(countsList []TableCDCCounts) error {
		writes = append(writes, countsList)
		if len(errs) == 0 {
			return nil
		}
		err := errs[0]
		errs = errs[1:]
		return err
	}
	return ydb, &writes
}

func updateCDCCounts(ydb *YugabyteDB, inserts int64, final bool) {
	ydb.UpdateCDCEventCounts([]*controlPlane.UpdateCDCEventCountsEvent{cdcEvent("IMPORT CHANGES", "orders", inserts, 0, 0, final)})
}

func TestUpdateCDCEventCountsCoalescesToTheNewestCounts(t *testing.T) {
	ydb, writes := cdcCountsTestDB()
	updateCDCCounts(ydb, 1, false)
	// within the interval, but the table is pending, so it takes these counts
	updateCDCCounts(ydb, 2, false)
	assert.Len(t, ydb.cdcCountsWake, 1)

	ydb.writePendingCDCCounts()

	require.Len(t, *writes, 1)
	require.Len(t, (*writes)[0], 1)
	assert.Equal(t, int64(2), (*writes)[0][0].Inserts)
	assert.Empty(t, ydb.pendingCDCCounts)
	assert.Equal(t, int64(2), ydb.lastCDCCounts[cdcCountsKey((*writes)[0][0])].inserts)
}

func TestUpdateCDCEventCountsThrottlesAWrittenTableButNotFinal(t *testing.T) {
	ydb, writes := cdcCountsTestDB()
	updateCDCCounts(ydb, 1, false)
	ydb.writePendingCDCCounts()

	// changed, but written within the interval
	updateCDCCounts(ydb, 2, false)
	assert.Empty(t, ydb.pendingCDCCounts)

	updateCDCCounts(ydb, 2, true)
	ydb.writePendingCDCCounts()

	require.Len(t, *writes, 2)
	assert.Equal(t, int64(2), (*writes)[1][0].Inserts)
}

func TestFailedCDCCountsWriteIsRetriedWithTheNewestCounts(t *testing.T) {
	ydb, writes := cdcCountsTestDB(errors.New("control plane unreachable"))
	updateCDCCounts(ydb, 1, false)
	ydb.writePendingCDCCounts()
	assert.Empty(t, ydb.lastCDCCounts)
	require.Len(t, ydb.pendingCDCCounts, 1)

	updateCDCCounts(ydb, 5, false)
	ydb.writePendingCDCCounts()

	require.Len(t, *writes, 2)
	assert.Equal(t, int64(5), (*writes)[1][0].Inserts)
	assert.Empty(t, ydb.pendingCDCCounts)
	assert.Equal(t, int64(5), ydb.lastCDCCounts[cdcCountsKey((*writes)[1][0])].inserts)
}

func TestFailedCDCCountsWriteKeepsCountsThatSupersededIt(t *testing.T) {
	ydb, _ := cdcCountsTestDB()
	updateCDCCounts(ydb, 1, false)
	ydb.writeCDCCounts = func([]TableCDCCounts) error {
		// arrives while the write is in flight
		updateCDCCounts(ydb, 7, false)
		return errors.New("control plane unreachable")
	}
	ydb.writePendingCDCCounts()

	require.Len(t, ydb.pendingCDCCounts, 1)
	for _, counts := range ydb.pendingCDCCounts {
		assert.Equal(t, int64(7), counts.Inserts)
	}
	assert.Empty(t, ydb.lastCDCCounts)
}

func TestFinalizeWritesPendingFinalCDCCounts(t *testing.T) {
	ydb, writes := cdcCountsTestDB()
	updateCDCCounts(ydb, 1, false)
	ydb.writePendingCDCCounts()
	updateCDCCounts(ydb, 3, true)

	ydb.Finalize()

	require.Len(t, *writes, 2)
	assert.Equal(t, int64(3), (*writes)[1][0].Inserts)
	assert.Empty(t, ydb.pendingCDCCounts)
}

func TestYugabyteDBWantsCDCEventCounts(t *testing.T) {
	assert.True(t, (&YugabyteDB{}).WantsCDCEventCounts())
}

func TestCDCResourcesPayload(t *testing.T) {
	payload, err := cdcResourcesPayload(&controlPlane.CDCResourcesEvent{
		BaseEvent:       controlPlane.BaseEvent{DBType: "postgresql"},
		ReplicationSlot: "voyager_abc", Publication: "voyager_dbz_publication_abc",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"source_db_type":"postgresql","replication_slot":"voyager_abc","publication":"voyager_dbz_publication_abc"}`, payload)

	payload, err = cdcResourcesPayload(&controlPlane.CDCResourcesEvent{
		BaseEvent: controlPlane.BaseEvent{DBType: "postgresql"}, ReplicationSlot: "voyager_abc",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"source_db_type":"postgresql","replication_slot":"voyager_abc"}`, payload)

	_, err = cdcResourcesPayload(&controlPlane.CDCResourcesEvent{BaseEvent: controlPlane.BaseEvent{DBType: "postgresql"}})
	assert.Error(t, err)
}

func TestReportCDCResourcesQueuesAMetadataOnlyEvent(t *testing.T) {
	ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 1)}
	id := uuid.New()
	ydb.ReportCDCResources(&controlPlane.CDCResourcesEvent{
		BaseEvent:       controlPlane.BaseEvent{EventType: CDC_RESOURCES_EVENT_TYPE, MigrationUUID: id, DBType: "postgresql"},
		ReplicationSlot: "s", Publication: "p",
	})
	ev := <-ydb.eventChan
	assert.Equal(t, CDC_RESOURCES_EVENT_TYPE, ev.EventType)
	assert.Equal(t, id, ev.MigrationUUID)
	assert.JSONEq(t, `{"source_db_type":"postgresql","replication_slot":"s","publication":"p"}`, ev.Payload)
	assert.NotContains(t, migrationPhases, CDC_RESOURCES_EVENT_TYPE)

	// nothing to report: nothing queued, and no panic
	ydb.ReportCDCResources(&controlPlane.CDCResourcesEvent{BaseEvent: controlPlane.BaseEvent{MigrationUUID: id}})
	assert.Empty(t, ydb.eventChan)
}

func TestMetadataDocumentStatementStampsOnlyWithAStepExecution(t *testing.T) {
	cmd, args := metadataDocumentStatement("m", "cdc_resources", "{}", "1.0", nil)
	assert.Equal(t, []any{"m", "cdc_resources", "{}", "1.0"}, args)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)

	id := int64(7)
	cmd, args = metadataDocumentStatement("m", "cdc_resources", "{}", "1.0", &id)
	assert.Equal(t, []any{"m", "cdc_resources", "{}", "1.0", int64(7)}, args)
	assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN)
	assert.Contains(t, cmd, "$5::bigint")
}

func stampedProgress() []TableProgress {
	return []TableProgress{{MigrationUUID: uuid.New(), EventType: "EXPORT DATA", SchemaName: "public",
		TableName: "orders", Status: STATUS_IN_PROGRESS, TotalRowCount: 10, CompletedRowCount: 3}}
}

func TestTableDataProgressStatementStampsOnlyWithAStepExecution(t *testing.T) {
	cmd, args, err := tableDataProgressStatement(stampedProgress(), nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)
	assert.NotContains(t, cmd, "$9")
	assert.Len(t, args, 8)

	id := int64(7)
	cmd, args, err = tableDataProgressStatement(stampedProgress(), &id)
	require.NoError(t, err)
	require.Len(t, args, 9)
	assert.Equal(t, int64(7), args[8])
	assert.Contains(t, cmd, "updated_at, "+STEP_EXECUTION_ID_COLUMN+"\n")
	assert.Contains(t, cmd, "now(), $9::bigint")
	assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN+" = EXCLUDED."+STEP_EXECUTION_ID_COLUMN)
}

func TestCDCCountsStatementStampsOnlyWithAStepExecution(t *testing.T) {
	counts := []TableCDCCounts{{MigrationUUID: uuid.New(), EventType: "IMPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 1}}
	cmd, args, err := cdcCountsStatement(counts, nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)
	assert.Len(t, args, 8)

	id := int64(7)
	cmd, args, err = cdcCountsStatement(counts, &id)
	require.NoError(t, err)
	require.Len(t, args, 9)
	assert.Equal(t, int64(7), args[8])
	assert.Contains(t, cmd, "now(), $9::bigint")
	assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN+" = EXCLUDED."+STEP_EXECUTION_ID_COLUMN)
}

func TestProgressWritesAreRefusedWithoutAHeldStepExecution(t *testing.T) {
	ydb := &YugabyteDB{claimingEnv: stepClaimingEnv{mode: stepClaimingClaim, operationID: uuid.New()}}
	assert.ErrorContains(t, ydb.sendTableDataProgress(stampedProgress()),
		"table data progress not recorded: step claiming is on but no step execution is held")
	assert.ErrorContains(t, ydb.sendTableCDCCounts([]TableCDCCounts{{EventType: "EXPORT CHANGES", TableName: "orders"}}),
		"table CDC counts not recorded: step claiming is on but no step execution is held")

	// With claiming off nothing is refused and nothing is stamped.
	off := &YugabyteDB{}
	id, err := off.stepExecutionForProgress("table data progress")
	require.NoError(t, err)
	assert.Nil(t, id)
}

func TestInitiateCutoverPhase(t *testing.T) {
	phase := migrationPhases["INITIATE CUTOVER"]
	assert.Equal(t, "cutover.initiate_started", phase.startedEntry)
	assert.Equal(t, "cutover.initiated", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_INITIATE_CUTOVER, stepForEventType["INITIATE CUTOVER"])
}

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
	"fmt"
	"regexp"
	"strconv"
	"testing"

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

func TestInitiateCutoverPhase(t *testing.T) {
	phase := migrationPhases["INITIATE CUTOVER"]
	assert.Equal(t, "cutover.initiate_started", phase.startedEntry)
	assert.Equal(t, "cutover.initiated", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_INITIATE_CUTOVER, stepForEventType["INITIATE CUTOVER"])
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

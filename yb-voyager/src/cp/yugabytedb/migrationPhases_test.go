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
	assert.Equal(t, "data.snapshot_imported", migrationPhases[SNAPSHOT_IMPORT_EVENT_TYPE].doneEntry)
}

func TestChangesImportStartedCompletesTheSnapshotOnlyWhenOneWasImported(t *testing.T) {
	for _, snapshotImported := range []bool{true, false} {
		ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 1)}
		id := uuid.New()
		ydb.ChangesImportStarted(&controlPlane.ChangesImportStartedEvent{
			BaseEvent:        controlPlane.BaseEvent{EventType: "IMPORT CHANGES", MigrationUUID: id},
			SnapshotImported: snapshotImported,
		})
		event := <-ydb.eventChan
		ydb.waitGroup.Done()
		want := ""
		if snapshotImported {
			want = "IMPORT DATA"
		}
		assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "IMPORT CHANGES", Status: STATUS_IN_PROGRESS, CompletesPhase: want}, event)
	}
}

func TestSnapshotImportStartedIsNotRecordedWithoutASnapshotToImport(t *testing.T) {
	ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 2)}
	id := uuid.New()
	base := controlPlane.BaseEvent{EventType: "IMPORT DATA", MigrationUUID: id}
	ydb.SnapshotImportStarted(&controlPlane.SnapshotImportStartedEvent{BaseEvent: base, NoSnapshotToImport: true})
	ydb.SnapshotImportStarted(&controlPlane.SnapshotImportStartedEvent{BaseEvent: base})
	require.Len(t, ydb.eventChan, 1)
	event := <-ydb.eventChan
	ydb.waitGroup.Done()
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "IMPORT DATA", Status: STATUS_IN_PROGRESS}, event)
}

func TestChangesExportStartedCompletesNoPhase(t *testing.T) {
	ydb := &YugabyteDB{eventChan: make(chan MigrationEvent, 1)}
	id := uuid.New()
	ydb.ChangesExportStarted(&controlPlane.ChangesExportStartedEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: "EXPORT CHANGES", MigrationUUID: id},
	})
	event := <-ydb.eventChan
	ydb.waitGroup.Done()
	assert.Equal(t, MigrationEvent{MigrationUUID: id, EventType: "EXPORT CHANGES", Status: STATUS_IN_PROGRESS}, event)
}

func TestPhaseStartedStatementPlaceholders(t *testing.T) {
	placeholder := regexp.MustCompile(`\$(\d+)`)
	stepExecutionID := int64(7)
	snapshot := migrationPhases["EXPORT DATA"]
	for _, tc := range []struct {
		completed *migrationPhase
		stamp     *int64
	}{{nil, nil}, {nil, &stepExecutionID}, {&snapshot, nil}, {&snapshot, &stepExecutionID}} {
		name := fmt.Sprintf("completed=%t stamped=%t", tc.completed != nil, tc.stamp != nil)
		cmd, args := phaseStartedStatement("m", migrationPhases["EXPORT CHANGES"], tc.completed, tc.stamp)
		highest := 0
		for _, m := range placeholder.FindAllStringSubmatch(cmd, -1) {
			n, err := strconv.Atoi(m[1])
			require.NoError(t, err)
			highest = max(highest, n)
		}
		assert.Equal(t, len(args), highest, name)
		assert.Equal(t, []any{"m", "data.changes_export_started", "data.changes_exported"}, args[:3], name)
		if tc.completed != nil {
			assert.Equal(t, "data.snapshot_exported", args[3], name)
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

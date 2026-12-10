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
package cmd

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/noopcp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

type liveImportEventRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.ChangesImportStartedEvent
}

func (r *liveImportEventRecorder) ChangesImportStarted(e *cp.ChangesImportStartedEvent) {
	r.events = append(r.events, *e)
}

type liveImportCompletedRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.ChangesImportCompletedEvent
}

func (r *liveImportCompletedRecorder) ChangesImportCompleted(e *cp.ChangesImportCompletedEvent) {
	r.events = append(r.events, *e)
}

type liveImportCutoverRecorder struct {
	*noopcp.NoopControlPlane
	kinds  []string
	events []cp.BaseEvent
}

func (r *liveImportCutoverRecorder) ChangesImportCompleted(e *cp.ChangesImportCompletedEvent) {
	r.kinds = append(r.kinds, "changes completed")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveImportCutoverRecorder) ImportCutoverProcessingStarted(e *cp.ImportCutoverProcessingStartedEvent) {
	r.kinds = append(r.kinds, "cutover processing started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveImportCutoverRecorder) ImportCutoverProcessed(e *cp.ImportCutoverProcessedEvent) {
	r.kinds = append(r.kinds, "cutover processed")
	r.events = append(r.events, e.BaseEvent)
}

func TestImportCutoverEvents(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveImportCutoverRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendImportCutoverProcessingStartedEvent()
	sendImportCutoverProcessedEvent()

	assert.Equal(t, []string{"cutover processing started", "cutover processed"}, recorder.kinds)
	for _, event := range recorder.events {
		assert.Equal(t, "IMPORT CUTOVER", event.EventType)
		assert.Equal(t, migrationUUID, event.MigrationUUID)
	}
}

func TestReportChangesImportCompletedBeforeExitResendsOnlyTheDoneEntries(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveImportCutoverRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	reportChangesImportCompletedBeforeExit()

	assert.Equal(t, []string{"changes completed", "cutover processed"}, recorder.kinds)
}

func TestChangesImportCompletedEvent(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveImportCompletedRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendChangesImportCompletedEvent()

	assert.Len(t, recorder.events, 1)
	assert.Equal(t, "IMPORT CHANGES", recorder.events[0].EventType)
	assert.Equal(t, migrationUUID, recorder.events[0].MigrationUUID)
}

func TestChangesImportStartedEvent(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveImportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendChangesImportStartedEvent()

	assert.Len(t, recorder.events, 1)
	assert.Equal(t, "IMPORT CHANGES", recorder.events[0].EventType)
	assert.Equal(t, migrationUUID, recorder.events[0].MigrationUUID)
}

func TestLiveImportHasNoSnapshotToImport(t *testing.T) {
	tasks := []*ImportFileTask{{FilePath: "a"}, {FilePath: "b"}}
	states := func(byFile map[string]FileImportState) func(string, sqlname.NameTuple) (FileImportState, error) {
		return func(filePath string, _ sqlname.NameTuple) (FileImportState, error) {
			return byFile[filePath], nil
		}
	}
	allDone := states(map[string]FileImportState{"a": FILE_IMPORT_COMPLETED, "b": FILE_IMPORT_COMPLETED_WITH_ERRORS})
	oneInProgress := states(map[string]FileImportState{"a": FILE_IMPORT_COMPLETED, "b": FILE_IMPORT_IN_PROGRESS})
	noneStarted := states(map[string]FileImportState{"a": FILE_IMPORT_NOT_STARTED, "b": FILE_IMPORT_NOT_STARTED})
	unreadable := func(string, sqlname.NameTuple) (FileImportState, error) {
		return FILE_IMPORT_STATE_UNKNOWN, errors.New("state dir unreadable")
	}
	for _, tc := range []struct {
		name, importType string
		startClean       bool
		tasks            []*ImportFileTask
		fileImportState  func(string, sqlname.NameTuple) (FileImportState, error)
		want             bool
	}{
		{"first run of a live import", SNAPSHOT_AND_CHANGES, false, tasks, noneStarted, false},
		{"resumed mid-snapshot", SNAPSHOT_AND_CHANGES, false, tasks, oneInProgress, false},
		{"resumed after the snapshot", SNAPSHOT_AND_CHANGES, false, tasks, allDone, true},
		{"start-clean after the snapshot", SNAPSHOT_AND_CHANGES, true, tasks, allDone, false},
		{"state unreadable", SNAPSHOT_AND_CHANGES, false, tasks, unreadable, false},
		{"no tables", SNAPSHOT_AND_CHANGES, false, nil, allDone, false},
		{"changes only", CHANGES_ONLY, false, nil, noneStarted, true},
		{"offline resumed after the snapshot", SNAPSHOT_ONLY, false, tasks, allDone, false},
	} {
		got := liveImportHasNoSnapshotToImport(tc.importType, tc.startClean, tc.tasks, tc.fileImportState)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestSnapshotImportEventsAreSent(t *testing.T) {
	tasks := []*ImportFileTask{{FilePath: "a"}}
	state := func(s FileImportState) func(string, sqlname.NameTuple) (FileImportState, error) {
		return func(string, sqlname.NameTuple) (FileImportState, error) { return s, nil }
	}
	for _, tc := range []struct {
		name, importType string
		fileState        FileImportState
		want             bool
	}{
		{"live first run", SNAPSHOT_AND_CHANGES, FILE_IMPORT_NOT_STARTED, true},
		{"live resumed mid-snapshot", SNAPSHOT_AND_CHANGES, FILE_IMPORT_IN_PROGRESS, true},
		{"live resumed after the snapshot", SNAPSHOT_AND_CHANGES, FILE_IMPORT_COMPLETED, false},
		{"live changes only", CHANGES_ONLY, FILE_IMPORT_NOT_STARTED, false},
		{"offline", SNAPSHOT_ONLY, FILE_IMPORT_NOT_STARTED, true},
		{"offline resumed after the snapshot", SNAPSHOT_ONLY, FILE_IMPORT_COMPLETED, true},
	} {
		got := snapshotImportEventsAreSent(tc.importType, false, tasks, state(tc.fileState))
		assert.Equal(t, tc.want, got, tc.name)
	}
}

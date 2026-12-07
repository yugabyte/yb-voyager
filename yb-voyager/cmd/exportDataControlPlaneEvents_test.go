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
)

type liveExportEventRecorder struct {
	*noopcp.NoopControlPlane
	kinds  []string
	events []cp.BaseEvent
}

func (r *liveExportEventRecorder) LiveSnapshotExportStarted(e *cp.LiveSnapshotExportStartedEvent) {
	r.kinds = append(r.kinds, "snapshot started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveExportEventRecorder) ChangesExportStarted(e *cp.ChangesExportStartedEvent) {
	kind := "changes started"
	if e.SnapshotExported {
		kind = "snapshot exported, changes started"
	}
	r.kinds = append(r.kinds, kind)
	r.events = append(r.events, e.BaseEvent)
}

func TestLiveExportControlPlaneEvents(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendLiveSnapshotExportStartedEvent()
	sendChangesExportStartedEvent(true)
	sendChangesExportStartedEvent(false)

	assert.Equal(t, []string{"snapshot started", "snapshot exported, changes started", "changes started"}, recorder.kinds)
	assert.Equal(t, []string{"EXPORT DATA", "EXPORT CHANGES", "EXPORT CHANGES"},
		[]string{recorder.events[0].EventType, recorder.events[1].EventType, recorder.events[2].EventType})
	for _, event := range recorder.events {
		assert.Equal(t, migrationUUID, event.MigrationUUID)
	}
}

func TestLiveSnapshotExportStartIsReported(t *testing.T) {
	notExported := func() (bool, error) { return false, nil }
	exported := func() (bool, error) { return true, nil }
	unreadable := func() (bool, error) { return false, errors.New("metadb unavailable") }
	for _, tc := range []struct {
		name, role, exportType, snapshotMode string
		alreadyExported                      func() (bool, error)
		want                                 bool
	}{
		{"debezium snapshot of a live export", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_AND_CHANGES, "initial", notExported, true},
		{"resumed after the snapshot", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_AND_CHANGES, "initial", exported, false},
		{"state unreadable", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_AND_CHANGES, "initial", unreadable, false},
		{"pg_dump took the snapshot", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_AND_CHANGES, "never", notExported, false},
		{"changes only", SOURCE_DB_EXPORTER_ROLE, CHANGES_ONLY, "never", notExported, false},
		{"offline debezium snapshot", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_ONLY, "initial_only", notExported, false},
		{"export from target", TARGET_DB_EXPORTER_FB_ROLE, SNAPSHOT_AND_CHANGES, "initial", notExported, false},
	} {
		got := liveSnapshotExportStartIsReported(tc.role, tc.exportType, tc.snapshotMode, tc.alreadyExported)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

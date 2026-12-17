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
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/noopcp"
)

type liveExportEventRecorder struct {
	*noopcp.NoopControlPlane
	kinds  []string
	events []cp.BaseEvent
}

func (r *liveExportEventRecorder) ChangesExportStarted(e *cp.ChangesExportStartedEvent) {
	r.kinds = append(r.kinds, "changes started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveExportEventRecorder) ChangesExportCompleted(e *cp.ChangesExportCompletedEvent) {
	r.kinds = append(r.kinds, "changes completed")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveExportEventRecorder) CutoverExportProcessingStarted(e *cp.CutoverExportProcessingStartedEvent) {
	r.kinds = append(r.kinds, "cutover processing started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *liveExportEventRecorder) CutoverExportProcessed(e *cp.CutoverExportProcessedEvent) {
	r.kinds = append(r.kinds, "cutover processed")
	r.events = append(r.events, e.BaseEvent)
}

func TestExportCutoverEvents(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendCutoverExportProcessingStartedEvent()
	sendCutoverExportProcessedEvent()

	assert.Equal(t, []string{"cutover processing started", "cutover processed"}, recorder.kinds)
	for _, event := range recorder.events {
		assert.Equal(t, "EXPORT CUTOVER", event.EventType)
		assert.Equal(t, migrationUUID, event.MigrationUUID)
	}
}

func TestResendCutoverExportDoneEntries(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	resendCutoverExportDoneEntries()

	assert.Equal(t, []string{"changes completed", "cutover processed"}, recorder.kinds)
}

func TestSendCutoverExportProcessingStartedIfLiveSourceExport(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	savedRole, savedType := exporterRole, exportType
	t.Cleanup(func() {
		controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID
		exporterRole, exportType = savedRole, savedType
	})
	migrationUUID = uuid.New()
	for _, tc := range []struct {
		name, role, exportType string
		want                   int
	}{
		{"live source export", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_AND_CHANGES, 1},
		{"changes-only source export", SOURCE_DB_EXPORTER_ROLE, CHANGES_ONLY, 1},
		{"snapshot-only Debezium export", SOURCE_DB_EXPORTER_ROLE, SNAPSHOT_ONLY, 0},
		{"export from target", TARGET_DB_EXPORTER_FB_ROLE, SNAPSHOT_AND_CHANGES, 0},
	} {
		recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
		controlPlane, exporterRole, exportType = recorder, tc.role, tc.exportType
		sendCutoverExportProcessingStartedIfLiveSourceExport()
		assert.Len(t, recorder.events, tc.want, tc.name)
	}
}

func TestChangesExportCompletedEvent(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendChangesExportCompletedEvent()

	assert.Equal(t, []string{"changes completed"}, recorder.kinds)
	assert.Equal(t, "EXPORT CHANGES", recorder.events[0].EventType)
	assert.Equal(t, migrationUUID, recorder.events[0].MigrationUUID)
}

func TestLiveExportControlPlaneEvents(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &liveExportEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()

	sendChangesExportStartedEvent()

	assert.Equal(t, []string{"changes started"}, recorder.kinds)
	assert.Equal(t, "EXPORT CHANGES", recorder.events[0].EventType)
	for _, event := range recorder.events {
		assert.Equal(t, migrationUUID, event.MigrationUUID)
	}
}

type cdcResourcesRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.CDCResourcesEvent
}

func (r *cdcResourcesRecorder) ReportCDCResources(e *cp.CDCResourcesEvent) {
	r.events = append(r.events, *e)
}

func useCDCResourcesRecorder(t *testing.T) *cdcResourcesRecorder {
	savedControlPlane, savedMigrationUUID, savedSource := controlPlane, migrationUUID, source
	t.Cleanup(func() { controlPlane, migrationUUID, source = savedControlPlane, savedMigrationUUID, savedSource })
	recorder := &cdcResourcesRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	migrationUUID = uuid.New()
	source.DBType = POSTGRESQL
	source.Host = "localhost"
	return recorder
}

func TestReportCDCResourcesFiresOnceForTheSourceExporter(t *testing.T) {
	recorder := useCDCResourcesRecorder(t)
	reportCDCResources(SOURCE_DB_EXPORTER_ROLE, POSTGRESQL, "voyager_slot", "voyager_dbz_publication_pub")

	require.Len(t, recorder.events, 1)
	e := recorder.events[0]
	assert.Equal(t, "voyager_slot", e.ReplicationSlot)
	assert.Equal(t, "voyager_dbz_publication_pub", e.Publication)
	assert.Equal(t, POSTGRESQL, e.DBType)
	assert.Equal(t, migrationUUID, e.MigrationUUID)
}

func TestReportCDCResourcesSkipsOtherExportersAndSources(t *testing.T) {
	recorder := useCDCResourcesRecorder(t)
	reportCDCResources(TARGET_DB_EXPORTER_FB_ROLE, POSTGRESQL, "s", "p")
	reportCDCResources(TARGET_DB_EXPORTER_FF_ROLE, POSTGRESQL, "s", "p")
	reportCDCResources(SOURCE_DB_EXPORTER_ROLE, ORACLE, "s", "p")
	reportCDCResources(SOURCE_DB_EXPORTER_ROLE, YUGABYTEDB, "s", "p")
	assert.Empty(t, recorder.events)
}

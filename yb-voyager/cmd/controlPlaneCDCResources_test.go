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

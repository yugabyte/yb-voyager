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
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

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

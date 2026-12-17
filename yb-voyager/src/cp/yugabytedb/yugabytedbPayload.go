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
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

type MigrationEvent struct {
	MigrationUUID uuid.UUID `json:"migration_uuid"`
	EventType     string    `json:"event_type"`
	Payload       string    `json:"payload"`
	Status        string    `json:"status"`
	// With STATUS_IN_PROGRESS: the event type of a phase whose done entry is
	// written in the same statement as this phase's started entry.
	CompletesPhase string `json:"completes_phase,omitempty"`
}

type TableProgress struct {
	MigrationUUID     uuid.UUID
	EventType         string
	SchemaName        string
	TableName         string
	Status            string
	TotalRowCount     int64
	CompletedRowCount int64
}

// The cdc_resources metadata document. Empty fields are left out.
type CDCResourcesPayload struct {
	SourceDBType    string `json:"source_db_type"`
	ReplicationSlot string `json:"replication_slot,omitempty"`
	Publication     string `json:"publication,omitempty"`
}

// One table's cumulative CDC event counts, as written to table_data_progress.
type TableCDCCounts struct {
	MigrationUUID uuid.UUID
	EventType     string
	SchemaName    string
	TableName     string
	Inserts       int64
	Updates       int64
	Deletes       int64
}

func cdcResourcesPayload(event *controlPlane.CDCResourcesEvent) (string, error) {
	if event.ReplicationSlot == "" && event.Publication == "" {
		return "", errors.New("no replication slot or publication name")
	}
	b, err := json.Marshal(CDCResourcesPayload{
		SourceDBType:    event.DBType,
		ReplicationSlot: event.ReplicationSlot,
		Publication:     event.Publication,
	})
	if err != nil {
		return "", fmt.Errorf("marshal: %w", err)
	}
	return string(b), nil
}

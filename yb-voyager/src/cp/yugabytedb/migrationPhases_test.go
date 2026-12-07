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

	"github.com/stretchr/testify/assert"

	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

// A phase with no step never fails its step when its done entry fails to write.
func TestEveryMigrationPhaseHasAStep(t *testing.T) {
	for eventType := range migrationPhases {
		assert.Contains(t, stepForEventType, eventType)
	}
}

func TestFinalizeSchemaPhase(t *testing.T) {
	phase := migrationPhases["FINALIZE SCHEMA"]
	assert.Equal(t, "schema.finalize_started", phase.startedEntry)
	assert.Equal(t, "schema.finalized", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_FINALIZE_SCHEMA, stepForEventType["FINALIZE SCHEMA"])
}

func TestArchiveChangesPhase(t *testing.T) {
	phase := migrationPhases["ARCHIVE CHANGES"]
	assert.Equal(t, "data.changes_archive_started", phase.startedEntry)
	assert.Equal(t, "data.changes_archived", phase.doneEntry)
	assert.Equal(t, "", phase.metadataKind)
	assert.Equal(t, controlPlane.STEP_ARCHIVE_CHANGES, stepForEventType["ARCHIVE CHANGES"])
}

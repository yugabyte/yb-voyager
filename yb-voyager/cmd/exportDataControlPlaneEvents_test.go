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

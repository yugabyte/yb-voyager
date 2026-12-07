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

type archiveEventRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.BaseEvent
	kinds  []string
}

func (r *archiveEventRecorder) ArchiveChangesStarted(e *cp.ArchiveChangesStartedEvent) {
	r.kinds = append(r.kinds, "started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *archiveEventRecorder) ArchiveChangesCompleted(e *cp.ArchiveChangesCompletedEvent) {
	r.kinds = append(r.kinds, "completed")
	r.events = append(r.events, e.BaseEvent)
}

func TestArchiveChangesControlPlaneEvents(t *testing.T) {
	savedControlPlane := controlPlane
	t.Cleanup(func() { controlPlane = savedControlPlane })
	recorder := &archiveEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder

	id := uuid.New()
	sendArchiveChangesStartedEvent(id)
	sendArchiveChangesCompletedEvent(id)

	assert.Equal(t, []string{"started", "completed"}, recorder.kinds)
	for _, event := range recorder.events {
		assert.Equal(t, "ARCHIVE CHANGES", event.EventType)
		assert.Equal(t, id, event.MigrationUUID)
	}
}

func TestArchiveChangesSkipsEventsWithoutAValidMigrationUUID(t *testing.T) {
	savedControlPlane := controlPlane
	t.Cleanup(func() { controlPlane = savedControlPlane })
	recorder := &archiveEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder

	for _, raw := range []string{"", "not-a-uuid"} {
		id := parseArchiveMigrationUUID(raw)
		assert.Equal(t, uuid.Nil, id)
		sendArchiveChangesStartedEvent(id)
		sendArchiveChangesCompletedEvent(id)
	}
	assert.Empty(t, recorder.kinds)
}

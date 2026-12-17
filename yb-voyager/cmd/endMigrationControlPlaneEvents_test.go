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

type endMigrationEventRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.BaseEvent
	kinds  []string
}

func (r *endMigrationEventRecorder) MigrationEndStarted(e *cp.MigrationEndStartedEvent) {
	r.kinds = append(r.kinds, "started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *endMigrationEventRecorder) MigrationEnded(e *cp.MigrationEndedEvent) {
	r.kinds = append(r.kinds, "ended")
	r.events = append(r.events, e.BaseEvent)
}

func useEndMigrationRecorder(t *testing.T) *endMigrationEventRecorder {
	saved := controlPlane
	t.Cleanup(func() { controlPlane = saved })
	recorder := &endMigrationEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	return recorder
}

// end migration's Run sends the started event after the prompt is confirmed
// and the ended event only after the cleanup returned. A declined prompt and
// every failure leave through utils.ErrExit before the ended call, so the
// success-only ordering is a property of Run's call sites, not testable here.
func TestEndMigrationControlPlaneEvents(t *testing.T) {
	recorder := useEndMigrationRecorder(t)

	id := uuid.New()
	sendMigrationEndStartedEvent(id)
	sendMigrationEndedEvent(id)

	assert.Equal(t, []string{"started", "ended"}, recorder.kinds)
	for _, event := range recorder.events {
		assert.Equal(t, "END MIGRATION", event.EventType)
		assert.Equal(t, id, event.MigrationUUID)
	}
}

func TestEndMigrationSkipsEventsWithoutAMigrationUUID(t *testing.T) {
	recorder := useEndMigrationRecorder(t)

	sendMigrationEndStartedEvent(uuid.Nil)
	sendMigrationEndedEvent(uuid.Nil)

	assert.Empty(t, recorder.kinds)
}

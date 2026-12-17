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
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
)

type cutoverEventRecorder struct {
	*noopcp.NoopControlPlane
	events []cp.BaseEvent
	kinds  []string
}

func (r *cutoverEventRecorder) CutoverInitiateStarted(e *cp.CutoverInitiateStartedEvent) {
	r.kinds = append(r.kinds, "started")
	r.events = append(r.events, e.BaseEvent)
}

func (r *cutoverEventRecorder) CutoverInitiated(e *cp.CutoverInitiatedEvent) {
	r.kinds = append(r.kinds, "initiated")
	r.events = append(r.events, e.BaseEvent)
}

func TestCutoverControlPlaneEvents(t *testing.T) {
	savedControlPlane := controlPlane
	t.Cleanup(func() { controlPlane = savedControlPlane })
	recorder := &cutoverEventRecorder{NoopControlPlane: noopcp.New()}
	controlPlane = recorder

	savedMigrationUUID := migrationUUID
	t.Cleanup(func() { migrationUUID = savedMigrationUUID })
	id := uuid.New()
	migrationUUID = id
	sendCutoverInitiateStartedEvent()
	sendCutoverInitiatedEvent()

	assert.Equal(t, []string{"started", "initiated"}, recorder.kinds)
	for _, event := range recorder.events {
		assert.Equal(t, "INITIATE CUTOVER", event.EventType)
		assert.Equal(t, id, event.MigrationUUID)
	}
}

func TestCutoverInitiateStartedIsNotSentOnceRequested(t *testing.T) {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	migrationUUID = uuid.New()

	for _, tc := range []struct {
		name      string
		requested bool
		want      []string
	}{
		{"first run", false, []string{"started"}},
		{"re-run after the request was recorded", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &cutoverEventRecorder{NoopControlPlane: noopcp.New()}
			controlPlane = recorder
			sendCutoverInitiateStartedEventUnlessRequested(&metadb.MigrationStatusRecord{CutoverToTargetRequested: tc.requested})
			assert.Equal(t, tc.want, recorder.kinds)
		})
	}
}

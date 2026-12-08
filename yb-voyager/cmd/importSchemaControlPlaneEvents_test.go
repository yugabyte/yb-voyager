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

	"github.com/stretchr/testify/assert"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/noopcp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

type schemaEventRecorder struct {
	*noopcp.NoopControlPlane
	events []string
}

func (r *schemaEventRecorder) ImportSchemaStarted(e *cp.ImportSchemaStartedEvent) {
	r.events = append(r.events, "ImportSchemaStarted "+e.EventType)
}

func (r *schemaEventRecorder) ImportSchemaCompleted(e *cp.ImportSchemaCompletedEvent) {
	r.events = append(r.events, "ImportSchemaCompleted "+e.EventType)
}

func (r *schemaEventRecorder) FinalizeSchemaStarted(e *cp.FinalizeSchemaStartedEvent) {
	r.events = append(r.events, "FinalizeSchemaStarted "+e.EventType)
}

func (r *schemaEventRecorder) FinalizeSchemaCompleted(e *cp.FinalizeSchemaCompletedEvent) {
	r.events = append(r.events, "FinalizeSchemaCompleted "+e.EventType)
}

func TestImportOrFinalizeSchemaControlPlaneEvents(t *testing.T) {
	savedControlPlane, savedPostSnapshotImport := controlPlane, flagPostSnapshotImport
	t.Cleanup(func() {
		controlPlane, flagPostSnapshotImport = savedControlPlane, savedPostSnapshotImport
	})

	for _, tc := range []struct {
		name               string
		postSnapshotImport utils.BoolStr
		want               []string
	}{
		{"import schema", false, []string{"ImportSchemaStarted IMPORT SCHEMA", "ImportSchemaCompleted IMPORT SCHEMA"}},
		{"finalize schema", true, []string{"FinalizeSchemaStarted FINALIZE SCHEMA", "FinalizeSchemaCompleted FINALIZE SCHEMA"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &schemaEventRecorder{NoopControlPlane: noopcp.New()}
			controlPlane = recorder
			flagPostSnapshotImport = tc.postSnapshotImport

			sendImportOrFinalizeSchemaStartedEvent()
			sendImportOrFinalizeSchemaCompletedEvent()

			assert.Equal(t, tc.want, recorder.events)
		})
	}
}

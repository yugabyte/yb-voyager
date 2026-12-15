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

import "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"

// The previous run processed cutover but its done entries may not have been
// written. Re-send them before exiting. Finalize waits for them, since ErrExit
// exits without sending queued events.
func resendCutoverExportDoneEntries() {
	sendChangesExportCompletedEvent()
	sendCutoverExportProcessedEvent()
	controlPlane.Finalize()
}

// The detected flag is also set when a snapshot-only Debezium export ends, so
// this is limited to a live export.
func sendCutoverExportProcessingStartedIfLiveSourceExport() {
	if exporterRole == SOURCE_DB_EXPORTER_ROLE && changeStreamingIsEnabled(exportType) {
		sendCutoverExportProcessingStartedEvent()
	}
}

// Sent each time a live source export starts streaming, a resume included, so a
// resume restores data.changes_export_started if the first run's write was lost.
func sendChangesExportStartedEvent() {
	event := cp.ChangesExportStartedEvent{}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT CHANGES")
	controlPlane.ChangesExportStarted(&event)
}

// Sent when a resumed export finds cutover to target already processed, which
// repairs a first write that was lost. Normally data.changes_exported is
// written by sendCutoverExportProcessingStartedEvent.
func sendChangesExportCompletedEvent() {
	event := cp.ChangesExportCompletedEvent{}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT CHANGES")
	controlPlane.ChangesExportCompleted(&event)
}

// Sent when the source exporter detects cutover to target, and again on a
// resume that finds it detected but not processed.
func sendCutoverExportProcessingStartedEvent() {
	event := cp.CutoverExportProcessingStartedEvent{}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT CUTOVER")
	controlPlane.CutoverExportProcessingStarted(&event)
}

// Sent after the source exporter marks cutover to target processed, and again
// when a resumed export finds it already processed.
func sendCutoverExportProcessedEvent() {
	event := cp.CutoverExportProcessedEvent{}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT CUTOVER")
	controlPlane.CutoverExportProcessed(&event)
}

func reportCDCResources(role, dbType, slot, publication string) {
	if role != SOURCE_DB_EXPORTER_ROLE || dbType != POSTGRESQL {
		return
	}
	event := cp.CDCResourcesEvent{ReplicationSlot: slot, Publication: publication}
	initBaseSourceEvent(&event.BaseEvent, "CDC RESOURCES")
	controlPlane.ReportCDCResources(&event)
}

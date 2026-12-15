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
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

// The previous run processed cutover but its done entries may not have been
// written. Re-send them before exiting. Finalize waits for them, since ErrExit
// exits without sending queued events.
func resendCutoverImportDoneEntries() {
	sendChangesImportCompletedEvent()
	sendCutoverImportProcessedEvent()
	controlPlane.Finalize()
}

func sendSnapshotImportStartedEvent() {
	event := createSnapshotImportStartedEvent()
	controlPlane.SnapshotImportStarted(&event)
}

func sendSnapshotImportCompletedEvent() {
	event := createSnapshotImportCompletedEvent()
	controlPlane.SnapshotImportCompleted(&event)
}

type snapshotImportEvents int

const (
	sendNoSnapshotImportEvents snapshotImportEvents = iota
	sendSnapshotImportStartedAndDone
	sendSnapshotImportDoneOnly
)

// A live import with no snapshot to import this run sends none (changes only),
// or, on a resume without --start-clean whose every task is already completed
// (importSnapshotData classifies the tasks the same way), only the done entry:
// that repairs a lost first write, and re-sending started would unset it.
// Offline imports, and a state that can't be read, send both.
func snapshotImportEventsToSend(importType string, startClean bool, tasks []*ImportFileTask,
	fileImportState func(filePath string, tableNameTup sqlname.NameTuple) (FileImportState, error)) snapshotImportEvents {
	if !changeStreamingIsEnabled(importType) {
		return sendSnapshotImportStartedAndDone
	}
	if importType == CHANGES_ONLY {
		return sendNoSnapshotImportEvents
	}
	if startClean || len(tasks) == 0 {
		return sendSnapshotImportStartedAndDone
	}
	for _, task := range tasks {
		state, err := fileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			log.Warnf("reporting the snapshot import start to the control plane: %v", err)
			return sendSnapshotImportStartedAndDone
		}
		if state != FILE_IMPORT_COMPLETED && state != FILE_IMPORT_COMPLETED_WITH_ERRORS {
			return sendSnapshotImportStartedAndDone
		}
	}
	return sendSnapshotImportDoneOnly
}

// Sent each time a live import to target starts streaming, a resume included, so
// a resume restores data.changes_import_started if the first run's write was lost.
func sendChangesImportStartedEvent() {
	event := cp.ChangesImportStartedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CHANGES")
	controlPlane.ChangesImportStarted(&event)
}

// Sent when a resumed import finds cutover to target already processed, which
// repairs a first write that was lost. Normally data.changes_imported is
// written by sendCutoverImportProcessingStartedEvent.
func sendChangesImportCompletedEvent() {
	event := cp.ChangesImportCompletedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CHANGES")
	controlPlane.ChangesImportCompleted(&event)
}

// Sent when the target importer detects cutover to target, and again on a
// resume that finds it detected but not processed.
func sendCutoverImportProcessingStartedEvent() {
	event := cp.CutoverImportProcessingStartedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CUTOVER")
	controlPlane.CutoverImportProcessingStarted(&event)
}

// Sent after the target importer marks cutover to target processed, and again
// when a resumed import finds it already processed.
func sendCutoverImportProcessedEvent() {
	event := cp.CutoverImportProcessedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CUTOVER")
	controlPlane.CutoverImportProcessed(&event)
}

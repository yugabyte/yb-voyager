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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	goerrors "github.com/go-errors/errors"

	"github.com/jackc/pgx/v5/pgxpool"
	log "github.com/sirupsen/logrus"
	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

// DB_CONN_STRING_ENV_VAR names the env var holding the control plane DB conn string.
// cmd sets it from the yugabytedb-control-plane.db-conn-string config param.
const DB_CONN_STRING_ENV_VAR = "YUGABYTEDB_CONTROL_PLANE_DB_CONN_STRING"

type YugabyteDB struct {
	sync.Mutex
	waitGroup               sync.WaitGroup
	eventChan               chan (MigrationEvent)
	rowCountUpdateEventChan chan ([]TableProgress)
	// connMutex guards connPool: both publisher goroutines and Finalize use it,
	// and a failed write replaces it.
	connMutex          sync.Mutex
	connPool           *pgxpool.Pool
	lastRowCountUpdate map[string]time.Time
	// CDC counts are coalesced rather than queued: pendingCDCCounts holds each
	// table's newest unwritten counts, and lastCDCCounts the counts last
	// written. Both are guarded by the embedded Mutex and keyed by cdcCountsKey.
	pendingCDCCounts map[string]TableCDCCounts
	lastCDCCounts    map[string]sentCDCCounts
	// Capacity 1: a wake-up while one is already queued adds nothing.
	cdcCountsWake chan struct{}
	// Serialises the publisher's writes with Finalize's flush.
	cdcCountsWriteMu sync.Mutex
	// nil means sendTableCDCCounts; tests replace it.
	writeCDCCounts func([]TableCDCCounts) error

	// Step claiming (stepClaiming.go). claimingEnv.mode is off by default.
	// stepExecution is guarded by stepExecutionMu; the step execution's own state by its mu.
	claimingEnv       stepClaimingEnv
	heartbeatInterval time.Duration
	stepExecutionMu   sync.Mutex
	stepExecution     *stepExecution
}

func New(exportDir string) *YugabyteDB {
	return &YugabyteDB{
		heartbeatInterval: defaultHeartbeatInterval,
	}
}

func (cp *YugabyteDB) Init() error {
	cp.eventChan = make(chan MigrationEvent, 100)
	cp.rowCountUpdateEventChan = make(chan []TableProgress, 200)

	var err error
	cp.claimingEnv, err = readStepClaimingEnv()
	if err != nil {
		return err
	}
	err = cp.connect()
	if err != nil {
		return err
	}
	err = cp.checkTables()
	if err == nil && cp.stepClaimingEnabled() {
		err = cp.checkStepClaimingTables()
	}
	if err != nil {
		cp.disconnect()
		return err
	}

	cp.lastRowCountUpdate = make(map[string]time.Time)
	cp.pendingCDCCounts = make(map[string]TableCDCCounts)
	cp.lastCDCCounts = make(map[string]sentCDCCounts)
	cp.cdcCountsWake = make(chan struct{}, 1)

	go cp.eventPublisher()
	go cp.rowCountUpdateEventPublisher()
	go cp.cdcCountsPublisher()

	return nil
}

// Wait for events to publish and Close the connection.
func (cp *YugabyteDB) Finalize() {
	// Waits for a write in flight, then writes what is still pending, once.
	cp.writePendingCDCCounts()
	cp.waitGroup.Wait()
	cp.connMutex.Lock()
	defer cp.connMutex.Unlock()
	cp.disconnect()
}

func (cp *YugabyteDB) eventPublisher() {
	defer cp.panicHandler()
	for {
		event := <-cp.eventChan
		err := cp.sendMigrationEvent(event)
		if err != nil {
			log.Errorf("Couldn't send migration event to the control plane. %s", err)
		}
		cp.waitGroup.Done()
	}
}

func (cp *YugabyteDB) rowCountUpdateEventPublisher() {
	defer cp.panicHandler()
	for {
		event := <-cp.rowCountUpdateEventChan
		err := cp.sendTableDataProgress(event)
		if err != nil {
			log.Errorf("Couldn't send table data progress to the control plane. %s", err)
		}
		cp.waitGroup.Done()
	}
}

func (cp *YugabyteDB) cdcCountsPublisher() {
	defer cp.panicHandler()
	for range cp.cdcCountsWake {
		cp.writePendingCDCCounts()
	}
}

// writePendingCDCCounts writes every pending table in one statement. Only a
// successful write moves the counts into lastCDCCounts. After a failed one,
// the counts go back to pending unless a newer update replaced them meanwhile,
// and are retried on the next wake-up or by Finalize.
func (cp *YugabyteDB) writePendingCDCCounts() {
	cp.cdcCountsWriteMu.Lock()
	defer cp.cdcCountsWriteMu.Unlock()

	cp.Mutex.Lock()
	pending := cp.pendingCDCCounts
	if len(pending) == 0 {
		cp.Mutex.Unlock()
		return
	}
	cp.pendingCDCCounts = make(map[string]TableCDCCounts)
	cp.Mutex.Unlock()

	keys := slices.Sorted(maps.Keys(pending))
	countsList := make([]TableCDCCounts, 0, len(keys))
	for _, key := range keys {
		countsList = append(countsList, pending[key])
	}
	write := cp.writeCDCCounts
	if write == nil {
		write = cp.sendTableCDCCounts
	}
	err := write(countsList)

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()
	if err != nil {
		log.Errorf("Couldn't send table CDC counts to the control plane. %s", err)
		for key, counts := range pending {
			if _, superseded := cp.pendingCDCCounts[key]; !superseded {
				cp.pendingCDCCounts[key] = counts
			}
		}
		return
	}
	now := time.Now()
	for key, counts := range pending {
		cp.lastCDCCounts[key] = sentCDCCounts{at: now, inserts: counts.Inserts, updates: counts.Updates, deletes: counts.Deletes}
	}
}

func (cp *YugabyteDB) createAndSendEvent(event *controlPlane.BaseEvent, status string, payload string) {

	cp.publishMigrationEvent(MigrationEvent{
		MigrationUUID: event.MigrationUUID,
		EventType:     event.EventType,
		Payload:       payload,
		Status:        status,
	})
}

func (cp *YugabyteDB) publishMigrationEvent(migrationEvent MigrationEvent) {
	// Add before the send: the publisher may call Done as soon as it receives.
	cp.waitGroup.Add(1)
	select {
	case cp.eventChan <- migrationEvent:
	default:
		cp.waitGroup.Done()
		log.Warnf("Could not publish migration event %v", migrationEvent)
		cp.recordDroppedDoneEvent(migrationEvent)
	}
}

// A dropped done event leaves its entry unwritten, the same as a failed write,
// so it must fail the step it belongs to rather than let it close succeeded.
func (cp *YugabyteDB) recordDroppedDoneEvent(migrationEvent MigrationEvent) {
	var doneEventType string
	switch {
	case migrationEvent.Status == STATUS_COMPLETED:
		doneEventType = migrationEvent.EventType
	case migrationEvent.CompletesPhase != "":
		doneEventType = migrationEvent.CompletesPhase
	default:
		return
	}
	if own := cp.stepExecutionOwningDoneEvent(doneEventType); own != nil {
		own.recordDoneErr(goerrors.Errorf("%s not sent: the control plane's event queue is full", migrationEvent.EventType))
	}
}

func (cp *YugabyteDB) createAndSendUpdateRowCountEvent(events []*controlPlane.BaseUpdateRowCountEvent) {

	var rowCountUpdateEvent []TableProgress

	for _, event := range events {
		rowCountUpdateEvent = append(rowCountUpdateEvent, TableProgress{
			MigrationUUID:     event.MigrationUUID,
			EventType:         event.EventType,
			SchemaName:        strings.Join(event.SchemaNames, "|"),
			TableName:         event.TableName,
			Status:            event.Status,
			TotalRowCount:     event.TotalRowCount,
			CompletedRowCount: event.CompletedRowCount,
		})
	}

	cp.waitGroup.Add(1)
	select {
	case cp.rowCountUpdateEventChan <- rowCountUpdateEvent:
	default:
		cp.waitGroup.Done()
		log.Warnf("Could not publish row count update event %v", rowCountUpdateEvent)
	}
}

func (cp *YugabyteDB) MigrationAssessmentStarted(ev *controlPlane.MigrationAssessmentStartedEvent) {
	cp.createAndSendEvent(&ev.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) MigrationAssessmentCompleted(ev *controlPlane.MigrationAssessmentCompletedEvent) {
	payloadStr, ok := ev.Report.(string)
	if !ok {
		log.Errorf("Assessment report not sent to the yugabytedb control plane: expected a JSON string, got %T", ev.Report)
		return
	}
	cp.createAndSendEvent(&ev.BaseEvent, STATUS_COMPLETED, payloadStr)
}

func (cp *YugabyteDB) ExportSchemaStarted(exportSchemaEvent *controlPlane.ExportSchemaStartedEvent) {
	cp.createAndSendEvent(&exportSchemaEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) ExportSchemaCompleted(exportSchemaEvent *controlPlane.ExportSchemaCompletedEvent) {
	cp.createAndSendEvent(&exportSchemaEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) SchemaAnalysisStarted(schemaAnalysisEvent *controlPlane.SchemaAnalysisStartedEvent) {
	cp.createAndSendEvent(&schemaAnalysisEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) SchemaAnalysisIterationCompleted(schemaAnalysisReport *controlPlane.SchemaAnalysisIterationCompletedEvent) {

	jsonBytes, err := json.Marshal(schemaAnalysisReport.AnalysisReport)
	if err != nil {
		log.Warnf("%v", err)
		return
	}
	payload := string(jsonBytes)

	cp.createAndSendEvent(&schemaAnalysisReport.BaseEvent, STATUS_COMPLETED, payload)
}

func (cp *YugabyteDB) SnapshotExportStarted(snapshotExportEvent *controlPlane.SnapshotExportStartedEvent) {
	cp.createAndSendEvent(&snapshotExportEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) SnapshotExportCompleted(snapshotExportEvent *controlPlane.SnapshotExportCompletedEvent) {
	cp.createAndSendEvent(&snapshotExportEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) ChangesExportStarted(changesExportEvent *controlPlane.ChangesExportStartedEvent) {
	cp.createAndSendEvent(&changesExportEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) ChangesExportCompleted(changesExportEvent *controlPlane.ChangesExportCompletedEvent) {
	cp.createAndSendEvent(&changesExportEvent.BaseEvent, STATUS_COMPLETED, "")
}

// The started entry and the changes done entry are one statement.
func (cp *YugabyteDB) CutoverExportProcessingStarted(event *controlPlane.CutoverExportProcessingStartedEvent) {
	cp.publishMigrationEvent(MigrationEvent{
		MigrationUUID:  event.MigrationUUID,
		EventType:      event.EventType,
		Status:         STATUS_IN_PROGRESS,
		CompletesPhase: CHANGES_EXPORT_EVENT_TYPE,
	})
}

func (cp *YugabyteDB) CutoverExportProcessed(event *controlPlane.CutoverExportProcessedEvent) {
	cp.createAndSendEvent(&event.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) UpdateExportedRowCount(
	snapshotExportTablesMetrics []*controlPlane.UpdateExportedRowCountEvent) {

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	var updateExportedRowCountEvents []*controlPlane.BaseUpdateRowCountEvent
	for _, updateExportedRowCountEvent := range snapshotExportTablesMetrics {

		lastRowCountUpdateTime, check := cp.lastRowCountUpdate[updateExportedRowCountEvent.TableName]

		if updateExportedRowCountEvent.Status == STATUS_COMPLETED {
			updateExportedRowCountEvents = append(updateExportedRowCountEvents, &updateExportedRowCountEvent.BaseUpdateRowCountEvent)
		} else if !check {
			cp.lastRowCountUpdate[updateExportedRowCountEvent.TableName] = time.Now()

			updateExportedRowCountEvents = append(updateExportedRowCountEvents, &updateExportedRowCountEvent.BaseUpdateRowCountEvent)
		} else if !lastRowCountUpdateTime.Add(time.Second * 5).After(time.Now()) {
			cp.lastRowCountUpdate[updateExportedRowCountEvent.TableName] = time.Now()

			updateExportedRowCountEvents = append(updateExportedRowCountEvents, &updateExportedRowCountEvent.BaseUpdateRowCountEvent)
		}

	}
	if len(updateExportedRowCountEvents) > 0 {
		cp.createAndSendUpdateRowCountEvent(updateExportedRowCountEvents)
	}
}

func (cp *YugabyteDB) ImportSchemaStarted(importSchemaEvent *controlPlane.ImportSchemaStartedEvent) {
	cp.createAndSendEvent(&importSchemaEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) ImportSchemaCompleted(importSchemaEvent *controlPlane.ImportSchemaCompletedEvent) {
	cp.createAndSendEvent(&importSchemaEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) FinalizeSchemaStarted(finalizeSchemaEvent *controlPlane.FinalizeSchemaStartedEvent) {
	cp.createAndSendEvent(&finalizeSchemaEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) FinalizeSchemaCompleted(finalizeSchemaEvent *controlPlane.FinalizeSchemaCompletedEvent) {
	cp.createAndSendEvent(&finalizeSchemaEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) ArchiveChangesStarted(archiveChangesEvent *controlPlane.ArchiveChangesStartedEvent) {
	cp.createAndSendEvent(&archiveChangesEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) ArchiveChangesCompleted(archiveChangesEvent *controlPlane.ArchiveChangesCompletedEvent) {
	cp.createAndSendEvent(&archiveChangesEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) CutoverInitiateStarted(cutoverInitiateEvent *controlPlane.CutoverInitiateStartedEvent) {
	cp.createAndSendEvent(&cutoverInitiateEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) CutoverInitiated(cutoverInitiatedEvent *controlPlane.CutoverInitiatedEvent) {
	cp.createAndSendEvent(&cutoverInitiatedEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) SnapshotImportStarted(snapshotImportEvent *controlPlane.SnapshotImportStartedEvent) {
	cp.createAndSendEvent(&snapshotImportEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) SnapshotImportCompleted(snapshotImportEvent *controlPlane.SnapshotImportCompletedEvent) {
	cp.createAndSendEvent(&snapshotImportEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) ChangesImportStarted(changesImportEvent *controlPlane.ChangesImportStartedEvent) {
	cp.createAndSendEvent(&changesImportEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) ChangesImportCompleted(changesImportEvent *controlPlane.ChangesImportCompletedEvent) {
	cp.createAndSendEvent(&changesImportEvent.BaseEvent, STATUS_COMPLETED, "")
}

// The started entry and the changes done entry are one statement.
func (cp *YugabyteDB) CutoverImportProcessingStarted(event *controlPlane.CutoverImportProcessingStartedEvent) {
	cp.publishMigrationEvent(MigrationEvent{
		MigrationUUID:  event.MigrationUUID,
		EventType:      event.EventType,
		Status:         STATUS_IN_PROGRESS,
		CompletesPhase: CHANGES_IMPORT_EVENT_TYPE,
	})
}

func (cp *YugabyteDB) CutoverImportProcessed(event *controlPlane.CutoverImportProcessedEvent) {
	cp.createAndSendEvent(&event.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) UpdateImportedRowCount(
	snapshotImportTableMetrics []*controlPlane.UpdateImportedRowCountEvent) {

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	var updateImportedRowCountEvents []*controlPlane.BaseUpdateRowCountEvent
	for _, updateImportedRowCountEvent := range snapshotImportTableMetrics {

		lastRowCountUpdateTime, check := cp.lastRowCountUpdate[updateImportedRowCountEvent.TableName]

		if updateImportedRowCountEvent.Status == STATUS_COMPLETED {
			updateImportedRowCountEvents = append(updateImportedRowCountEvents, &updateImportedRowCountEvent.BaseUpdateRowCountEvent)
		} else if !check {
			cp.lastRowCountUpdate[updateImportedRowCountEvent.TableName] = time.Now()
			updateImportedRowCountEvents = append(updateImportedRowCountEvents, &updateImportedRowCountEvent.BaseUpdateRowCountEvent)
		} else if !lastRowCountUpdateTime.Add(time.Second * 5).After(time.Now()) {
			cp.lastRowCountUpdate[updateImportedRowCountEvent.TableName] = time.Now()
			updateImportedRowCountEvents = append(updateImportedRowCountEvents, &updateImportedRowCountEvent.BaseUpdateRowCountEvent)
		}

	}
	if len(updateImportedRowCountEvents) > 0 {
		cp.createAndSendUpdateRowCountEvent(updateImportedRowCountEvents)
	}
}

func (cp *YugabyteDB) WantsCDCEventCounts() bool {
	return true
}

func (cp *YugabyteDB) ReportCDCResources(event *controlPlane.CDCResourcesEvent) {
	payload, err := cdcResourcesPayload(event)
	if err != nil {
		log.Errorf("CDC resources not sent to the yugabytedb control plane: %v", err)
		return
	}
	cp.createAndSendEvent(&event.BaseEvent, STATUS_COMPLETED, payload)
}

func (cp *YugabyteDB) UpdateCDCEventCounts(events []*controlPlane.UpdateCDCEventCountsEvent) {
	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	for _, counts := range cdcCountsDue(cp.lastCDCCounts, events, time.Now()) {
		cp.pendingCDCCounts[cdcCountsKey(counts)] = counts
	}
	// A table already pending is written anyway, so it takes the newest counts
	// whatever the throttle says.
	for _, event := range events {
		counts := cdcCountsFromEvent(event)
		key := cdcCountsKey(counts)
		if _, ok := cp.pendingCDCCounts[key]; ok {
			cp.pendingCDCCounts[key] = counts
		}
	}
	if len(cp.pendingCDCCounts) == 0 {
		return
	}
	select {
	case cp.cdcCountsWake <- struct{}{}:
	default:
	}
}

func (cp *YugabyteDB) MigrationEndStarted(migrationEndStartedEvent *controlPlane.MigrationEndStartedEvent) {
	cp.createAndSendEvent(&migrationEndStartedEvent.BaseEvent, STATUS_IN_PROGRESS, "")
}

func (cp *YugabyteDB) MigrationEnded(migrationEndedEvent *controlPlane.MigrationEndedEvent) {
	cp.createAndSendEvent(&migrationEndedEvent.BaseEvent, STATUS_COMPLETED, "")
}

func (cp *YugabyteDB) panicHandler() {
	if r := recover(); r != nil {
		// Handle the panic for eventPublishers
		log.Errorf("Panic occurred: %v. No further events will be published to yugabytedb control plane DB.\n"+
			"Stack trace of panic location:\n%s", r, string(debug.Stack()))
	}
}

// checkTables fails when a table this control plane writes is missing or lacks
// a privilege the writes use. Voyager does not create them, and a write that
// fails later is only logged, so this is the one point where the command can
// still stop.
func (cp *YugabyteDB) checkTables() error {
	for _, table := range []string{
		QUALIFIED_MIGRATION_STATE_TABLE_NAME,
		QUALIFIED_METADATA_TABLE_NAME,
		QUALIFIED_TABLE_DATA_PROGRESS_TABLE_NAME,
	} {
		// One call per privilege: a comma-separated list is true when any one
		// of them is held.
		var canWrite *bool
		err := cp.connPool.QueryRow(context.Background(),
			`SELECT has_table_privilege(t.oid, 'INSERT')
				AND has_table_privilege(t.oid, 'SELECT')
				AND has_table_privilege(t.oid, 'UPDATE')
			FROM (SELECT to_regclass($1)::oid AS oid) t`, table).Scan(&canWrite)
		if err != nil {
			return fmt.Errorf("check table %s on yugabytedb control plane db: %w", table, err)
		}
		if canWrite == nil {
			return goerrors.Errorf("table %s does not exist on the yugabytedb control plane db", table)
		}
		if !*canWrite {
			return goerrors.Errorf("INSERT, SELECT and UPDATE privileges are needed on table %s of the yugabytedb control plane db", table)
		}
	}
	return nil
}

func (cp *YugabyteDB) getConnPool() (*pgxpool.Pool, error) {
	var err error
	err = nil
	if cp.connPool == nil {
		log.Warnf("No Connections to yugabytedb control plane DB found. Creating a connection pool...")
		err = cp.connect()
	}

	return cp.connPool, err
}

func (cp *YugabyteDB) reconnect() error {
	var err error
	cp.disconnect()
	for attempt := 1; attempt < 5; attempt++ {
		err = cp.connect()
		if err == nil {
			return nil
		}
		log.Infof("Failed to reconnect to the yugabytedb control plane database: %s", err)
		time.Sleep(time.Second)
	}
	return fmt.Errorf("reconnect to yugabytedb control plane db: %w", err)
}

func (cp *YugabyteDB) connect() error {
	if cp.connPool != nil {
		return nil
	}
	connectionUri := os.Getenv(DB_CONN_STRING_ENV_VAR)

	connPool, err := pgxpool.New(context.Background(), connectionUri)
	if err != nil {
		return fmt.Errorf("error while connecting to yugabytedb control plane db. error: %w", err)
	}
	// pgxpool.New does not dial; ping so a bad conn string fails here rather than on first use.
	err = connPool.Ping(context.Background())
	if err != nil {
		connPool.Close()
		return fmt.Errorf("error while connecting to yugabytedb control plane db. error: %w", err)
	}

	cp.connPool = connPool
	return nil
}

func (cp *YugabyteDB) disconnect() {
	if cp.connPool == nil {
		return
	}

	cp.connPool.Close()
	cp.connPool = nil
}

// The control plane schema and its tables are created and owned by the control
// plane itself. Voyager only writes rows into them and never issues DDL.
const CONTROL_PLANE_SCHEMA = "voyager_core"
const MIGRATION_STATE_TABLE = "migration_state"
const METADATA_TABLE = "metadata"
const TABLE_DATA_PROGRESS_TABLE = "table_data_progress"

const QUALIFIED_MIGRATION_STATE_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + MIGRATION_STATE_TABLE
const QUALIFIED_METADATA_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + METADATA_TABLE
const QUALIFIED_TABLE_DATA_PROGRESS_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + TABLE_DATA_PROGRESS_TABLE

const STATUS_IN_PROGRESS = "IN PROGRESS"
const STATUS_COMPLETED = "COMPLETED"

// The schema analysis report carries no version of its own, so its document
// format is versioned here. Bump it when utils.SchemaReport changes shape.
const SCHEMA_ANALYSIS_PAYLOAD_VERSION = "1.0"

// Not a phase: it writes only a metadata document. Bump the version when
// CDCResourcesPayload changes shape.
const CDC_RESOURCES_EVENT_TYPE = "CDC RESOURCES"
const CDC_RESOURCES_METADATA_KIND = "cdc_resources"
const CDC_RESOURCES_PAYLOAD_VERSION = "1.0"

// migrationPhase is what one voyager command reports: the migration_state
// entries set when it starts and completes and, when it produces a document,
// that document's metadata kind and how to find its version.
type migrationPhase struct {
	startedEntry   string
	doneEntry      string
	metadataKind   string
	payloadVersion func(payload string) (string, error)
}

const (
	CHANGES_EXPORT_EVENT_TYPE = "EXPORT CHANGES"
	CHANGES_IMPORT_EVENT_TYPE = "IMPORT CHANGES"
)

// Keyed by the event type of controlPlane.BaseEvent.
var migrationPhases = map[string]migrationPhase{
	"ASSESS MIGRATION": {"assessment.started", "assessment.completed", "assessment", payloadVersionFromDocument},
	"EXPORT SCHEMA":    {"schema.export_started", "schema.exported", "", nil},
	"ANALYZE SCHEMA":   {"schema.analysis_started", "schema.analyzed", "schema_analysis", schemaAnalysisPayloadVersion},
	"EXPORT DATA":      {"data.snapshot_export_started", "data.snapshot_exported", "", nil},
	"IMPORT SCHEMA":    {"schema.import_started", "schema.imported", "", nil},
	"IMPORT DATA":      {"data.snapshot_import_started", "data.snapshot_imported", "", nil},
	"FINALIZE SCHEMA":  {"schema.finalize_started", "schema.finalized", "", nil},
	"ARCHIVE CHANGES":  {"archive_changes.started", "archive_changes.completed", "", nil},
	"EXPORT CHANGES":   {"data.changes_export_started", "data.changes_exported", "", nil},
	"IMPORT CHANGES":   {"data.changes_import_started", "data.changes_imported", "", nil},
	"END MIGRATION":    {"migration.end_started", "migration.ended", "", nil},
	"INITIATE CUTOVER": {"cutover.initiate_started", "cutover.initiated", "", nil},
	"EXPORT CUTOVER":   {"cutover.export_processing_started", "cutover.export_processed", "", nil},
	"IMPORT CUTOVER":   {"cutover.import_processing_started", "cutover.import_processed", "", nil},
}

func payloadVersionFromDocument(payload string) (string, error) {
	var document struct {
		PayloadVersion string
	}
	err := json.Unmarshal([]byte(payload), &document)
	if err != nil {
		return "", fmt.Errorf("parse payload: %w", err)
	}
	if document.PayloadVersion == "" {
		return "", goerrors.Errorf("payload has no PayloadVersion")
	}
	return document.PayloadVersion, nil
}

func schemaAnalysisPayloadVersion(string) (string, error) {
	return SCHEMA_ANALYSIS_PAYLOAD_VERSION, nil
}

func (cp *YugabyteDB) sendMigrationEvent(migrationEvent MigrationEvent) error {
	if migrationEvent.EventType == CDC_RESOURCES_EVENT_TYPE {
		return cp.sendCDCResources(migrationEvent)
	}
	phase, ok := migrationPhases[migrationEvent.EventType]
	if !ok {
		return goerrors.Errorf("unknown migration event type %q", migrationEvent.EventType)
	}
	migrationID := migrationEvent.MigrationUUID.String()

	log.Infof("Sending migration event to the yugabytedb control plane: %s %s for migration %s",
		migrationEvent.EventType, migrationEvent.Status, migrationID)

	// With claiming off the statements are exactly the unstamped ones, so the
	// step_execution_id column is not touched.
	stepExecutionID := cp.activeStepExecutionID()
	if stepExecutionID == nil && cp.stepClaimingEnabled() {
		return goerrors.Errorf("%s not recorded: step claiming is on but no step execution is held", migrationEvent.EventType)
	}
	var stampColumn string
	stampValue := func(n int) string {
		if stepExecutionID == nil {
			return ""
		}
		return fmt.Sprintf(", $%d::bigint", n)
	}
	if stepExecutionID != nil {
		stampColumn = ", " + STEP_EXECUTION_ID_COLUMN
	}
	withStamp := func(args ...any) []any {
		if stepExecutionID != nil {
			args = append(args, *stepExecutionID)
		}
		return args
	}

	switch migrationEvent.Status {
	case STATUS_IN_PROGRESS:
		var completed *migrationPhase
		if migrationEvent.CompletesPhase != "" {
			p, ok := migrationPhases[migrationEvent.CompletesPhase]
			if !ok {
				return goerrors.Errorf("%s completes unknown migration event type %q", migrationEvent.EventType, migrationEvent.CompletesPhase)
			}
			completed = &p
		}
		cmd, args := phaseStartedStatement(migrationID, phase, completed, stepExecutionID)
		err := cp.exec(cmd, args...)
		if err != nil && completed != nil {
			if own := cp.stepExecutionOwningDoneEvent(migrationEvent.CompletesPhase); own != nil {
				own.recordDoneErr(err)
			}
		}
		return err

	case STATUS_COMPLETED:
		err := cp.sendPhaseDone(migrationEvent, phase, migrationID, stampColumn, stampValue, withStamp)
		if err != nil {
			if own := cp.stepExecutionOwningDoneEvent(migrationEvent.EventType); own != nil {
				own.recordDoneErr(err)
			}
		}
		return err

	default:
		return goerrors.Errorf("unknown migration event status %q", migrationEvent.Status)
	}
}

func (cp *YugabyteDB) sendCDCResources(migrationEvent MigrationEvent) error {
	stepExecutionID := cp.activeStepExecutionID()
	if stepExecutionID == nil && cp.stepClaimingEnabled() {
		return goerrors.Errorf("%s not recorded: step claiming is on but no step execution is held", migrationEvent.EventType)
	}
	cmd, args := metadataDocumentStatement(migrationEvent.MigrationUUID.String(),
		CDC_RESOURCES_METADATA_KIND, migrationEvent.Payload, CDC_RESOURCES_PAYLOAD_VERSION, stepExecutionID)
	return cp.exec(cmd, args...)
}

// metadataDocumentStatement appends one metadata row, stamped with the step
// execution when there is one.
func metadataDocumentStatement(migrationID, kind, payload, payloadVersion string, stepExecutionID *int64) (string, []any) {
	args := []any{migrationID, kind, payload, payloadVersion}
	var stampColumn, stampValue string
	if stepExecutionID != nil {
		args = append(args, *stepExecutionID)
		stampColumn = ", " + STEP_EXECUTION_ID_COLUMN
		stampValue = fmt.Sprintf(", $%d::bigint", len(args))
	}
	cmd := fmt.Sprintf(`
		INSERT INTO %s (migration_id, kind, payload, payload_version%s)
		VALUES ($1::uuid, $2::text, $3::jsonb, $4::text%s)
	`, QUALIFIED_METADATA_TABLE_NAME, stampColumn, stampValue)
	return cmd, args
}

// phaseStartedStatement sets phase's started entry and unsets its done entry if
// it is currently set (a re-run). With completed, it also sets that phase's done
// entry, so both are recorded or neither is.
func phaseStartedStatement(migrationID string, phase migrationPhase, completed *migrationPhase, stepExecutionID *int64) (string, []any) {
	args := []any{migrationID, phase.startedEntry, phase.doneEntry}
	completedCTE := ""
	if completed != nil {
		args = append(args, completed.doneEntry)
		completedCTE = `completed AS (
				INSERT INTO %[1]s (migration_id, name, value%[2]s)
				VALUES ($1::uuid, $4::text, true%[3]s)
			),
			`
	}
	var stampColumn, stampValue string
	if stepExecutionID != nil {
		args = append(args, *stepExecutionID)
		stampColumn = ", " + STEP_EXECUTION_ID_COLUMN
		stampValue = fmt.Sprintf(", $%d::bigint", len(args))
	}
	cmd := fmt.Sprintf(`
			WITH `+completedCTE+`started AS (
				INSERT INTO %[1]s (migration_id, name, value%[2]s)
				VALUES ($1::uuid, $2::text, true%[3]s)
			)
			INSERT INTO %[1]s (migration_id, name, value%[2]s)
			SELECT $1::uuid, $3::text, false%[3]s
			-- a re-run: unset the done entry if it is currently set. Newest is by
			-- set_at, since cached sequence blocks mean ids don't follow write order.
			WHERE (SELECT ms.value FROM %[1]s ms
			       WHERE ms.migration_id = $1::uuid
			         AND ms.name = $3::text AND ms.scope = ''
			       ORDER BY ms.set_at DESC, ms.id DESC LIMIT 1)
		`, QUALIFIED_MIGRATION_STATE_TABLE_NAME, stampColumn, stampValue)
	return cmd, args
}

func (cp *YugabyteDB) sendPhaseDone(migrationEvent MigrationEvent, phase migrationPhase, migrationID, stampColumn string,
	stampValue func(n int) string, withStamp func(args ...any) []any) error {
	if phase.metadataKind == "" {
		cmd := fmt.Sprintf(`
			INSERT INTO %s (migration_id, name, value%s)
			VALUES ($1::uuid, $2::text, true%s)
		`, QUALIFIED_MIGRATION_STATE_TABLE_NAME, stampColumn, stampValue(3))
		return cp.exec(cmd, withStamp(migrationID, phase.doneEntry)...)
	}
	// The done entry and the document are one statement, so a phase is
	// never recorded as done without the document it produced.
	if migrationEvent.Payload == "" {
		return goerrors.Errorf("%s completed without its %s document", migrationEvent.EventType, phase.metadataKind)
	}
	payloadVersion, err := phase.payloadVersion(migrationEvent.Payload)
	if err != nil {
		return fmt.Errorf("payload version of the %s document: %w", phase.metadataKind, err)
	}
	cmd := fmt.Sprintf(`
		WITH done AS (
			INSERT INTO %[1]s (migration_id, name, value%[3]s)
			VALUES ($1::uuid, $2::text, true%[4]s)
		)
		INSERT INTO %[2]s (migration_id, kind, payload, payload_version%[3]s)
		VALUES ($1::uuid, $3::text, $4::jsonb, $5::text%[4]s)
	`, QUALIFIED_MIGRATION_STATE_TABLE_NAME, QUALIFIED_METADATA_TABLE_NAME, stampColumn, stampValue(6))
	return cp.exec(cmd, withStamp(migrationID, phase.doneEntry, phase.metadataKind, migrationEvent.Payload, payloadVersion)...)
}

// Keyed by the event type of controlPlane.BaseUpdateRowCountEvent.
var tableProgressStreams = map[string]struct{ dbRole, direction string }{
	"EXPORT DATA": {"source", "export"},
	"IMPORT DATA": {"target", "import"},
}

// Keyed by the status of controlPlane.BaseUpdateRowCountEvent.
var tableProgressStatuses = map[string]string{
	"NOT STARTED":      "not_started",
	STATUS_IN_PROGRESS: "in_progress",
	"DONE":             "done",
	STATUS_COMPLETED:   "completed",
}

// progressStamp returns the SQL fragments that stamp an upsert of
// table_data_progress with the step execution, and the argument they bind.
// With none, the fragments are empty and the statement is the unstamped one.
func progressStamp(stepExecutionID *int64, placeholder int) (column, value, update string, args []any) {
	if stepExecutionID == nil {
		return "", "", "", nil
	}
	return ", " + STEP_EXECUTION_ID_COLUMN, fmt.Sprintf(", $%d::bigint", placeholder),
		",\n\t\t\t" + STEP_EXECUTION_ID_COLUMN + " = EXCLUDED." + STEP_EXECUTION_ID_COLUMN, []any{*stepExecutionID}
}

// stepExecutionForProgress is the step execution to stamp a table_data_progress
// write with: nil when claiming is off, an error when it is on and none is held.
func (cp *YugabyteDB) stepExecutionForProgress(what string) (*int64, error) {
	stepExecutionID := cp.activeStepExecutionID()
	if stepExecutionID == nil && cp.stepClaimingEnabled() {
		return nil, goerrors.Errorf("%s not recorded: step claiming is on but no step execution is held", what)
	}
	return stepExecutionID, nil
}

// tableDataProgressStatement upserts the snapshot columns. The stamp records
// the step execution that last wrote the row's numbers.
func tableDataProgressStatement(tableProgressList []TableProgress, stepExecutionID *int64) (string, []any, error) {
	stampColumn, stampValue, stampUpdate, stampArgs := progressStamp(stepExecutionID, 9)
	// One array per column, so table and schema names are bound, not spliced
	// into the statement.
	cmd := fmt.Sprintf(`
		INSERT INTO %s (
			migration_id, db_role, direction, schema_name, table_name,
			status, snapshot_rows_estimated, snapshot_rows, updated_at%s
		)
		SELECT m.migration_id::uuid, m.db_role, m.direction, m.schema_name, m.table_name,
			m.status, m.total_rows, m.completed_rows, now()%s
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::bigint[], $8::bigint[])
			AS m (migration_id, db_role, direction, schema_name, table_name, status, total_rows, completed_rows)
		ON CONFLICT (migration_id, db_role, direction, schema_name, table_name)
		DO UPDATE SET
			status = EXCLUDED.status,
			snapshot_rows_estimated = EXCLUDED.snapshot_rows_estimated,
			snapshot_rows = EXCLUDED.snapshot_rows,
			updated_at = EXCLUDED.updated_at%s
	`, QUALIFIED_TABLE_DATA_PROGRESS_TABLE_NAME, stampColumn, stampValue, stampUpdate)

	n := len(tableProgressList)
	migrationIDs := make([]string, 0, n)
	dbRoles := make([]string, 0, n)
	directions := make([]string, 0, n)
	schemaNames := make([]string, 0, n)
	tableNames := make([]string, 0, n)
	statuses := make([]string, 0, n)
	totalRows := make([]int64, 0, n)
	completedRows := make([]int64, 0, n)
	for _, progress := range tableProgressList {
		stream, ok := tableProgressStreams[progress.EventType]
		if !ok {
			return "", nil, goerrors.Errorf("unknown row count event type %q for table %s", progress.EventType, progress.TableName)
		}
		status, ok := tableProgressStatuses[progress.Status]
		if !ok {
			return "", nil, goerrors.Errorf("unknown row count status %q for table %s", progress.Status, progress.TableName)
		}
		migrationIDs = append(migrationIDs, progress.MigrationUUID.String())
		dbRoles = append(dbRoles, stream.dbRole)
		directions = append(directions, stream.direction)
		schemaNames = append(schemaNames, progress.SchemaName)
		tableNames = append(tableNames, progress.TableName)
		statuses = append(statuses, status)
		totalRows = append(totalRows, progress.TotalRowCount)
		completedRows = append(completedRows, progress.CompletedRowCount)
	}

	args := append([]any{migrationIDs, dbRoles, directions, schemaNames, tableNames, statuses, totalRows, completedRows}, stampArgs...)
	return cmd, args, nil
}

func (cp *YugabyteDB) sendTableDataProgress(tableProgressList []TableProgress) error {
	stepExecutionID, err := cp.stepExecutionForProgress("table data progress")
	if err != nil {
		return err
	}
	cmd, args, err := tableDataProgressStatement(tableProgressList, stepExecutionID)
	if err != nil {
		return err
	}
	return cp.exec(cmd, args...)
}

// exec runs cmd on the control plane database. A failed connect or statement
// is retried on a fresh connection, and the last error is returned if every
// attempt fails.
func (cp *YugabyteDB) exec(cmd string, args ...any) error {
	cp.connMutex.Lock()
	defer cp.connMutex.Unlock()

	maxAttempts := 5
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var connPool *pgxpool.Pool
		connPool, err = cp.getConnPool()
		if err == nil {
			_, err = connPool.Exec(context.Background(), cmd, args...)
			if err == nil {
				return nil
			}
		}
		log.Warnf("Error while running [%s] attempt %d: %s", cmd, attempt, err)
		time.Sleep(time.Second)
		// A failed reconnect leaves no pool, so the next attempt connects again.
		reconnectErr := cp.reconnect()
		if reconnectErr != nil {
			log.Warnf("Failed to reconnect to the yugabytedb control plane database: %s", reconnectErr)
		}
	}
	return fmt.Errorf("couldn't execute command %s on yugabytedb control plane db. error: %w", cmd, err)
}

// A table's CDC counts are written at most this often while streaming.
const CDC_COUNTS_MIN_INTERVAL = 5 * time.Second

// Keyed by the event type of controlPlane.UpdateCDCEventCountsEvent.
var cdcCountsStreams = map[string]struct{ dbRole, direction string }{
	"EXPORT CHANGES": {"source", "export"},
	"IMPORT CHANGES": {"target", "import"},
}

type sentCDCCounts struct {
	at                        time.Time
	inserts, updates, deletes int64
}

func cdcCountsKey(counts TableCDCCounts) string {
	return counts.EventType + "\x00" + counts.SchemaName + "\x00" + counts.TableName
}

func cdcCountsFromEvent(event *controlPlane.UpdateCDCEventCountsEvent) TableCDCCounts {
	return TableCDCCounts{
		MigrationUUID: event.MigrationUUID,
		EventType:     event.EventType,
		SchemaName:    strings.Join(event.SchemaNames, "|"),
		TableName:     event.TableName,
		Inserts:       event.Inserts,
		Updates:       event.Updates,
		Deletes:       event.Deletes,
	}
}

// cdcCountsDue picks the counts to write now: a final update, a table never
// written, or a changed count last written at least CDC_COUNTS_MIN_INTERVAL
// ago. A table listed twice is written once, with its last counts, since one
// statement cannot update a row twice.
func cdcCountsDue(last map[string]sentCDCCounts, events []*controlPlane.UpdateCDCEventCountsEvent, now time.Time) []TableCDCCounts {
	var due []TableCDCCounts
	index := map[string]int{}
	for _, event := range events {
		counts := cdcCountsFromEvent(event)
		key := cdcCountsKey(counts)
		if sent, ok := last[key]; ok && !event.Final {
			unchanged := sent.inserts == counts.Inserts && sent.updates == counts.Updates && sent.deletes == counts.Deletes
			if unchanged || now.Sub(sent.at) < CDC_COUNTS_MIN_INTERVAL {
				continue
			}
		}
		if i, ok := index[key]; ok {
			due[i] = counts
			continue
		}
		index[key] = len(due)
		due = append(due, counts)
	}
	return due
}

// cdcCountsStatement upserts only the cdc_* columns, updated_at and the stamp,
// so the status and snapshot columns the snapshot path writes are left alone.
func cdcCountsStatement(countsList []TableCDCCounts, stepExecutionID *int64) (string, []any, error) {
	stampColumn, stampValue, stampUpdate, stampArgs := progressStamp(stepExecutionID, 9)
	cmd := fmt.Sprintf(`
		INSERT INTO %s (
			migration_id, db_role, direction, schema_name, table_name,
			cdc_inserts, cdc_updates, cdc_deletes, updated_at%s
		)
		SELECT m.migration_id::uuid, m.db_role, m.direction, m.schema_name, m.table_name,
			m.inserts, m.updates, m.deletes, now()%s
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::bigint[], $7::bigint[], $8::bigint[])
			AS m (migration_id, db_role, direction, schema_name, table_name, inserts, updates, deletes)
		ON CONFLICT (migration_id, db_role, direction, schema_name, table_name)
		DO UPDATE SET
			cdc_inserts = EXCLUDED.cdc_inserts,
			cdc_updates = EXCLUDED.cdc_updates,
			cdc_deletes = EXCLUDED.cdc_deletes,
			updated_at = EXCLUDED.updated_at%s
	`, QUALIFIED_TABLE_DATA_PROGRESS_TABLE_NAME, stampColumn, stampValue, stampUpdate)

	n := len(countsList)
	migrationIDs := make([]string, 0, n)
	dbRoles := make([]string, 0, n)
	directions := make([]string, 0, n)
	schemaNames := make([]string, 0, n)
	tableNames := make([]string, 0, n)
	inserts := make([]int64, 0, n)
	updates := make([]int64, 0, n)
	deletes := make([]int64, 0, n)
	for _, counts := range countsList {
		stream, ok := cdcCountsStreams[counts.EventType]
		if !ok {
			return "", nil, goerrors.Errorf("unknown CDC counts event type %q for table %s", counts.EventType, counts.TableName)
		}
		migrationIDs = append(migrationIDs, counts.MigrationUUID.String())
		dbRoles = append(dbRoles, stream.dbRole)
		directions = append(directions, stream.direction)
		schemaNames = append(schemaNames, counts.SchemaName)
		tableNames = append(tableNames, counts.TableName)
		inserts = append(inserts, counts.Inserts)
		updates = append(updates, counts.Updates)
		deletes = append(deletes, counts.Deletes)
	}
	args := append([]any{migrationIDs, dbRoles, directions, schemaNames, tableNames, inserts, updates, deletes}, stampArgs...)
	return cmd, args, nil
}

func (cp *YugabyteDB) sendTableCDCCounts(countsList []TableCDCCounts) error {
	stepExecutionID, err := cp.stepExecutionForProgress("table CDC counts")
	if err != nil {
		return err
	}
	cmd, args, err := cdcCountsStatement(countsList, stepExecutionID)
	if err != nil {
		return err
	}
	return cp.exec(cmd, args...)
}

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
package yugabyted

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	goerrors "github.com/go-errors/errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	log "github.com/sirupsen/logrus"
	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

type YugabyteD struct {
	sync.Mutex
	migrationDirectory       string
	voyagerInfo              *controlPlane.VoyagerInstance
	waitGroup                sync.WaitGroup
	eventChan                chan (MigrationEvent)
	rowCountUpdateEventChan  chan ([]controlPlane.TableMetrics)
	connPool                 *pgxpool.Pool
	lastRowCountUpdate       map[string]time.Time
	latestInvocationSequence int
}

func New(exportDir string) *YugabyteD {
	vi := controlPlane.PrepareVoyagerInstance(exportDir)
	return &YugabyteD{
		voyagerInfo:        vi,
		migrationDirectory: exportDir,
	}
}

// Initialize the yugabyted DB for visualisation metadata
func (cp *YugabyteD) Init() error {
	cp.eventChan = make(chan MigrationEvent, 100)
	cp.rowCountUpdateEventChan = make(chan []controlPlane.TableMetrics, 200)

	err := cp.connect()
	if err != nil {
		return err
	}

	err = cp.setupDatabase()
	if err != nil {
		return err
	}

	cp.lastRowCountUpdate = make(map[string]time.Time)
	cp.latestInvocationSequence = 0

	go cp.eventPublisher()
	go cp.rowCountUpdateEventPublisher()

	return nil
}

func (cp *YugabyteD) ClaimStep(_ func() (uuid.UUID, error), _ string, _ func(err error)) error {
	return nil
}

func (cp *YugabyteD) CloseStep(_ error) error {
	return nil
}

func (cp *YugabyteD) ChildProcessEnv(environ []string, _ bool) []string {
	return controlPlane.WithoutStepClaimingEnv(environ)
}

// Wait for events to publish and Close the connection.
func (cp *YugabyteD) Finalize() {
	cp.waitGroup.Wait()
	cp.disconnect()
}

func (cp *YugabyteD) eventPublisher() {
	defer cp.panicHandler()
	for {
		event := <-cp.eventChan
		err := cp.sendMigrationEvent(event)
		if err != nil {
			log.Warnf("Couldn't send metadata for visualization. %s", err)
		}
		cp.waitGroup.Done()
	}
}

func (cp *YugabyteD) rowCountUpdateEventPublisher() {
	defer cp.panicHandler()
	for {
		event := <-cp.rowCountUpdateEventChan
		err := cp.sendVisualizerTableMetrics(event)
		if err != nil {
			log.Warnf("Couldn't send metadata for visualization. %s", err)
		}
		cp.waitGroup.Done()
	}
}

// createAndSendEvent inserts event data into Yugabyted's local database
// YUGABYTED: payload parameter is a JSON string (pre-marshaled)
// The JSON string is stored directly in the database as TEXT
func (cp *YugabyteD) createAndSendEvent(event *controlPlane.BaseEvent, status string, payload string) {

	timestamp := time.Now().Format("2006-01-02 15:04:05")

	invocationSequence, err := cp.getInvocationSequence(event.MigrationUUID,
		controlPlane.MIGRATION_PHASE_MAP[event.EventType])

	if err != nil {
		log.Warnf("Cannot send metadata for visualization. %s", err)
		return
	}

	voyagerInfoStr, err := json.Marshal(*cp.voyagerInfo)
	if err != nil {
		log.Warnf("failed to marshal voyager_info struct: %s", err)
	}

	jsonData := make(map[string]string)
	if controlPlane.IsExportPhase(event.EventType) {
		jsonData["SourceDBIP"] = strings.Join(event.DBIP, "|")
	} else if controlPlane.IsImportPhase(event.EventType) {
		jsonData["TargetDBIP"] = strings.Join(event.DBIP, "|")
	}

	dbIps, err := json.Marshal(jsonData)
	if err != nil {
		log.Warnf("failed to marshal db_ip string slice into json format: %s", err)
	}

	migrationEvent := MigrationEvent{
		MigrationUUID:       event.MigrationUUID,
		MigrationPhase:      controlPlane.MIGRATION_PHASE_MAP[event.EventType],
		InvocationSequence:  invocationSequence,
		DatabaseName:        event.DatabaseName,
		SchemaName:          strings.Join(event.SchemaNames, "|"),
		DBIP:                string(dbIps),
		Port:                event.Port,
		DBVersion:           event.DBVersion,
		Payload:             payload,
		VoyagerInfo:         string(voyagerInfoStr),
		DBType:              event.DBType,
		Status:              status,
		InvocationTimestamp: timestamp,
	}

	select {
	case cp.eventChan <- migrationEvent:
		cp.waitGroup.Add(1)
	default:
		log.Warnf("Could not publish migration event %v", migrationEvent)
	}
}

func (cp *YugabyteD) createAndSendUpdateRowCountEvent(events []*controlPlane.BaseUpdateRowCountEvent) {

	timestamp := time.Now().Format("2006-01-02 15:04:05")

	var rowCountUpdateEvent []controlPlane.TableMetrics

	for _, event := range events {
		snapshotMigrateTableMetrics := controlPlane.TableMetrics{
			MigrationUUID:       event.MigrationUUID,
			TableName:           event.TableName,
			SchemaName:          strings.Join(event.SchemaNames, "|"),
			MigrationPhase:      controlPlane.MIGRATION_PHASE_MAP[event.EventType],
			Status:              controlPlane.UPDATE_ROW_COUNT_STATUS_STR_TO_INT[event.Status],
			CountLiveRows:       event.CompletedRowCount,
			CountTotalRows:      event.TotalRowCount,
			InvocationTimestamp: timestamp,
		}

		rowCountUpdateEvent = append(rowCountUpdateEvent,
			snapshotMigrateTableMetrics)
	}

	select {
	case cp.rowCountUpdateEventChan <- rowCountUpdateEvent:
		cp.waitGroup.Add(1)
	default:
		log.Warnf("Could not publish row count update event %v", rowCountUpdateEvent)
	}
}

func (cp *YugabyteD) MigrationAssessmentStarted(ev *controlPlane.MigrationAssessmentStartedEvent) {
	cp.createAndSendEvent(&ev.BaseEvent, "IN PROGRESS", "")
}

func (cp *YugabyteD) MigrationAssessmentCompleted(ev *controlPlane.MigrationAssessmentCompletedEvent) {
	// YUGABYTED: ev.Report is a JSON string (already marshaled by yugabyted_event_builder.go)
	// The string is directly inserted into the database without any unmarshaling
	payloadStr, ok := ev.Report.(string)
	if !ok {
		log.Warnf("Expected Report to be a string for Yugabyted, got %T", ev.Report)
		payloadStr = ""
	}
	cp.createAndSendEvent(&ev.BaseEvent, "COMPLETED", payloadStr)
}

func (cp *YugabyteD) ExportSchemaStarted(exportSchemaEvent *controlPlane.ExportSchemaStartedEvent) {
	cp.createAndSendEvent(&exportSchemaEvent.BaseEvent, "IN PROGRESS", "")
}

func (cp *YugabyteD) ExportSchemaCompleted(exportSchemaEvent *controlPlane.ExportSchemaCompletedEvent) {
	cp.createAndSendEvent(&exportSchemaEvent.BaseEvent, "COMPLETED", "")
}

func (cp *YugabyteD) SchemaAnalysisStarted(schemaAnalysisEvent *controlPlane.SchemaAnalysisStartedEvent) {
	cp.createAndSendEvent(&schemaAnalysisEvent.BaseEvent, "IN PROGRESS", "")
}

// YUGABYTED DATA FLOW - Schema Analysis Iteration Completed Event:
// 1. Event contains AnalysisReport struct (utils.SchemaReport)
// 2. MARSHAL struct to JSON string here: json.Marshal(AnalysisReport) -> string
// 3. Store JSON string directly in database as TEXT
// Result: Single marshal (struct -> JSON string), no unmarshal
func (cp *YugabyteD) SchemaAnalysisIterationCompleted(schemaAnalysisReport *controlPlane.SchemaAnalysisIterationCompletedEvent) {

	jsonBytes, err := json.Marshal(schemaAnalysisReport.AnalysisReport)
	if err != nil {
		log.Warnf("%v", err)
		return
	}
	payload := string(jsonBytes)

	cp.createAndSendEvent(&schemaAnalysisReport.BaseEvent, "COMPLETED", payload)
}

func (cp *YugabyteD) SnapshotExportStarted(snapshotExportEvent *controlPlane.SnapshotExportStartedEvent) {
	cp.createAndSendEvent(&snapshotExportEvent.BaseEvent, "IN PROGRESS", "")
}

func (cp *YugabyteD) SnapshotExportCompleted(snapshotExportEvent *controlPlane.SnapshotExportCompletedEvent) {
	cp.createAndSendEvent(&snapshotExportEvent.BaseEvent, "COMPLETED", "")
}

func (cp *YugabyteD) UpdateExportedRowCount(
	snapshotExportTablesMetrics []*controlPlane.UpdateExportedRowCountEvent) {

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	var updateExportedRowCountEvents []*controlPlane.BaseUpdateRowCountEvent
	for _, updateExportedRowCountEvent := range snapshotExportTablesMetrics {

		lastRowCountUpdateTime, check := cp.lastRowCountUpdate[updateExportedRowCountEvent.TableName]

		if updateExportedRowCountEvent.Status == "COMPLETED" {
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

func (cp *YugabyteD) ImportSchemaStarted(importSchemaEvent *controlPlane.ImportSchemaStartedEvent) {
	cp.createAndSendEvent(&importSchemaEvent.BaseEvent, "IN PROGRESS", "")
}

func (cp *YugabyteD) ImportSchemaCompleted(importSchemaEvent *controlPlane.ImportSchemaCompletedEvent) {
	cp.createAndSendEvent(&importSchemaEvent.BaseEvent, "COMPLETED", "")
}

func (cp *YugabyteD) FinalizeSchemaStarted(finalizeSchemaEvent *controlPlane.FinalizeSchemaStartedEvent) {
	cp.ImportSchemaStarted(finalizeSchemaEvent.AsImportSchemaStartedEvent())
}

func (cp *YugabyteD) FinalizeSchemaCompleted(finalizeSchemaEvent *controlPlane.FinalizeSchemaCompletedEvent) {
	cp.ImportSchemaCompleted(finalizeSchemaEvent.AsImportSchemaCompletedEvent())
}

// yugabyted never received live export events.
func (cp *YugabyteD) ChangesExportStarted(changesExportEvent *controlPlane.ChangesExportStartedEvent) {
}

func (cp *YugabyteD) ChangesExportCompleted(changesExportEvent *controlPlane.ChangesExportCompletedEvent) {
}

func (cp *YugabyteD) CutoverExportProcessingStarted(event *controlPlane.CutoverExportProcessingStartedEvent) {
}

func (cp *YugabyteD) CutoverExportProcessed(event *controlPlane.CutoverExportProcessedEvent) {
}

// yugabyted has no archive changes phase; it never received these events.
func (cp *YugabyteD) ArchiveChangesStarted(archiveChangesEvent *controlPlane.ArchiveChangesStartedEvent) {
}

func (cp *YugabyteD) ArchiveChangesCompleted(archiveChangesEvent *controlPlane.ArchiveChangesCompletedEvent) {
}

// yugabyted has no cutover initiation phase; it never received these events.
func (cp *YugabyteD) CutoverInitiateStarted(cutoverInitiateEvent *controlPlane.CutoverInitiateStartedEvent) {
}

func (cp *YugabyteD) CutoverInitiated(cutoverInitiatedEvent *controlPlane.CutoverInitiatedEvent) {
}

func (cp *YugabyteD) SnapshotImportStarted(snapshotImportEvent *controlPlane.SnapshotImportStartedEvent) {
	cp.createAndSendEvent(&snapshotImportEvent.BaseEvent, "IN PROGRESS", "")
}

func (cp *YugabyteD) SnapshotImportCompleted(snapshotImportEvent *controlPlane.SnapshotImportCompletedEvent) {
	cp.createAndSendEvent(&snapshotImportEvent.BaseEvent, "COMPLETED", "")
}

// yugabyted never received a streaming-start event for a live import. A live
// import gets SnapshotImportStarted/Completed around the snapshot load, and a
// resume after it gets SnapshotImportCompleted alone.
func (cp *YugabyteD) ChangesImportStarted(changesImportEvent *controlPlane.ChangesImportStartedEvent) {
}

// yugabyted never received per-table CDC counts by any route; it still gets the
// snapshot row counts.
func (cp *YugabyteD) UpdateCDCEventCounts(events []*controlPlane.UpdateCDCEventCountsEvent) {
}

func (cp *YugabyteD) WantsCDCEventCounts() bool {
	return false
}

// yugabyted never received the source's replication slot and publication names.
func (cp *YugabyteD) ReportCDCResources(event *controlPlane.CDCResourcesEvent) {
}

func (cp *YugabyteD) ChangesImportCompleted(changesImportEvent *controlPlane.ChangesImportCompletedEvent) {
}

func (cp *YugabyteD) CutoverImportProcessingStarted(event *controlPlane.CutoverImportProcessingStartedEvent) {
}

func (cp *YugabyteD) CutoverImportProcessed(event *controlPlane.CutoverImportProcessedEvent) {
}

func (cp *YugabyteD) UpdateImportedRowCount(
	snapshotImportTableMetrics []*controlPlane.UpdateImportedRowCountEvent) {

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	var updateImportedRowCountEvents []*controlPlane.BaseUpdateRowCountEvent
	for _, updateImportedRowCountEvent := range snapshotImportTableMetrics {

		lastRowCountUpdateTime, check := cp.lastRowCountUpdate[updateImportedRowCountEvent.TableName]

		if updateImportedRowCountEvent.Status == "COMPLETED" {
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

func (cp *YugabyteD) MigrationEndStarted(migrationEndStartedEvent *controlPlane.MigrationEndStartedEvent) {
}

func (cp *YugabyteD) MigrationEnded(migrationEndedEvent *controlPlane.MigrationEndedEvent) {
}

func (cp *YugabyteD) panicHandler() {
	if r := recover(); r != nil {
		// Handle the panic for eventPublishers
		log.Errorf("Panic occurred: %v. No further events will be published to YugabyteD DB.\n"+
			"Stack trace of panic location:\n%s", r, string(debug.Stack()))
	}
}

func (cp *YugabyteD) getConnPool() (*pgxpool.Pool, error) {
	var err error
	err = nil
	if cp.connPool == nil {
		log.Warnf("No Connections to YugabyteD DB found. Creating a connection pool...")
		err = cp.connect()
	}

	return cp.connPool, err
}

func (cp *YugabyteD) reconnect() error {
	var err error
	cp.disconnect()
	for attempt := 1; attempt < 5; attempt++ {
		err = cp.connect()
		if err == nil {
			return nil
		}
		log.Infof("Failed to reconnect to the yugabyted database: %s", err)
		time.Sleep(time.Second)
	}
	return fmt.Errorf("reconnect to yugabyted db: %w", err)
}

func (cp *YugabyteD) connect() error {
	if cp.connPool != nil {
		return nil
	}
	connectionUri := os.Getenv("YUGABYTED_DB_CONN_STRING")

	connPool, err := pgxpool.New(context.Background(), connectionUri)
	if err != nil {
		return fmt.Errorf("error while connecting to yugabyted db. error: %w", err)
	}
	// pgxpool.New does not dial; ping so a bad YUGABYTED_DB_CONN_STRING fails here rather than on first use.
	err = connPool.Ping(context.Background())
	if err != nil {
		connPool.Close()
		return fmt.Errorf("error while connecting to yugabyted db. error: %w", err)
	}

	cp.connPool = connPool
	return nil
}

func (cp *YugabyteD) disconnect() {
	if cp.connPool == nil {
		return
	}

	cp.connPool.Close()
	cp.connPool = nil
}

const VISUALIZER_METADATA_SCHEMA = "ybvoyager_visualizer"
const VISUALIZER_METADATA_TABLE = "ybvoyager_visualizer_metadata"
const VISUALIZER_METRICS_TABLE = "ybvoyager_visualizer_table_metrics"

// Set-up YBD database for visualisation metadata
func (cp *YugabyteD) setupDatabase() error {
	err := cp.createVoyagerSchema()
	if err != nil {
		return err
	}

	err = cp.createYugabytedMetadataTable()
	if err != nil {
		return err
	}

	err = cp.createYugabytedTableMetricsTable()
	if err != nil {
		return err
	}

	return nil
}

// Create the visualisation schema
func (cp *YugabyteD) createVoyagerSchema() error {
	cmd := fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s;`, VISUALIZER_METADATA_SCHEMA)

	return cp.executeCmdOnTarget(cmd)
}

const QUALIFIED_YUGABYTED_METADATA_TABLE_NAME = VISUALIZER_METADATA_SCHEMA + "." + VISUALIZER_METADATA_TABLE

// Create visualisation metadata table
func (cp *YugabyteD) createYugabytedMetadataTable() error {
	// NOTE: DON'T CHANGE TABLE SCHEMA, use ALTER ddls
	cmd := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			migration_uuid UUID,
			migration_phase INT,
			invocation_sequence INT,
			migration_dir VARCHAR(250),
			database_name VARCHAR(250),
			schema_name VARCHAR(250),
			payload TEXT,
			complexity VARCHAR(30),
			db_type VARCHAR(30),
			status VARCHAR(30),
			invocation_timestamp TIMESTAMPTZ,
			PRIMARY KEY (migration_uuid, migration_phase, invocation_sequence)
			);`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME)

	err := cp.executeCmdOnTarget(cmd)
	if err != nil {
		return err
	}

	// using ALTER to add new columns and change column types since TABLE might already exists due to old voyager version migrations
	alterTableCmds := []string{
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS host_ip VARCHAR;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS port INT;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS db_version VARCHAR(250);`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS voyager_info VARCHAR;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN migration_dir TYPE TEXT;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN database_name TYPE TEXT;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN schema_name TYPE TEXT;`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME),
	}

	for _, cmd := range alterTableCmds {
		err := cp.executeCmdOnTarget(cmd)
		if err != nil {
			return err
		}
	}
	return nil
}

const YUGABYTED_TABLE_METRICS_TABLE_NAME = VISUALIZER_METADATA_SCHEMA + "." + VISUALIZER_METRICS_TABLE

// Create table metrics table
func (cp *YugabyteD) createYugabytedTableMetricsTable() error {
	cmd := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			migration_uuid UUID,
			table_name VARCHAR(250),
			schema_name VARCHAR(250),
			migration_phase INT,
			status INT,
			count_live_rows INT,
			count_total_rows INT,
			invocation_timestamp TIMESTAMPTZ,
			PRIMARY KEY (migration_uuid, table_name, migration_phase, schema_name)
			);`, YUGABYTED_TABLE_METRICS_TABLE_NAME)

	err := cp.executeCmdOnTarget(cmd)
	if err != nil {
		return err
	}

	// using ALTER to add new columns since TABLE might already exists due to old voyager version migrations
	alterTableCmds := []string{
		fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN count_live_rows TYPE BIGINT;`, YUGABYTED_TABLE_METRICS_TABLE_NAME),
		fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN count_total_rows TYPE BIGINT;`, YUGABYTED_TABLE_METRICS_TABLE_NAME),
	}

	for _, cmd := range alterTableCmds {
		err := cp.executeCmdOnTarget(cmd)
		if err != nil {
			return err
		}
	}
	return nil
}

// Get the latest invocation sequence for a given migration_uuid and migration phase
func (cp *YugabyteD) getInvocationSequence(mUUID uuid.UUID, phase int) (int, error) {

	// Increment and return invocation sequence number if already initialised.
	if cp.latestInvocationSequence > 0 {
		cp.latestInvocationSequence += 1
		return cp.latestInvocationSequence, nil
	}

	cmd := fmt.Sprintf(`SELECT MAX(invocation_sequence) AS latest_sequence 
		FROM %s 
		WHERE migration_uuid = '%s' AND migration_phase = %d`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME,
		mUUID, phase)

	log.Infof("Executing on yugabyted DB: [%s]", cmd)

	var latestSequence sql.NullInt32
	connPool, err := cp.getConnPool()
	if err != nil {
		return 0, err
	}

	err = connPool.QueryRow(context.Background(), cmd).Scan(&latestSequence)
	if err != nil {
		if err == pgx.ErrNoRows {
			cp.latestInvocationSequence = 1
			return cp.latestInvocationSequence, nil
		} else {
			return 0, fmt.Errorf("couldn't get the latest sequence number: %w", err)
		}
	}

	if latestSequence.Valid {
		cp.latestInvocationSequence = int(latestSequence.Int32) + 1
		return cp.latestInvocationSequence, nil
	} else {
		cp.latestInvocationSequence = 1
		return cp.latestInvocationSequence, nil
	}
}

// Send visualisation metadata
func (cp *YugabyteD) sendMigrationEvent(
	migrationEvent MigrationEvent) error {
	cmd := fmt.Sprintf(`
		INSERT INTO %s (
			migration_uuid,
			migration_phase,
			invocation_sequence,
			migration_dir,
			database_name,
			schema_name,
			host_ip,
			port,
			db_version,
			payload,
			voyager_info,
			db_type,
			status,
			invocation_timestamp
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`, QUALIFIED_YUGABYTED_METADATA_TABLE_NAME)

	var maxAttempts = 5
	migrationEvent.MigrationDirectory = cp.migrationDirectory

	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = cp.executeInsertQuery(cmd, migrationEvent)
		if err == nil {
			break
		} else {
			if attempt == maxAttempts {
				return goerrors.Errorf("error while sending migration event data to yugabyted for %d max attempts"+
					" query: %s. migration event data: %v. error: %w", maxAttempts, cmd, migrationEvent, err)
			}
		}

		timestamp := time.Now().Format("2006-01-02 15:04:05")
		migrationEvent.InvocationTimestamp = timestamp
	}

	return nil
}

// Send Table metrics
func (cp *YugabyteD) sendVisualizerTableMetrics(
	visualizerTableMetricsList []controlPlane.TableMetrics) error {

	cmd := fmt.Sprintf("INSERT INTO %s ("+
		"migration_uuid, "+
		"table_name, "+
		"schema_name,"+
		"migration_phase, "+
		"status, "+
		"count_live_rows, "+
		"count_total_rows, "+
		"invocation_timestamp"+
		") VALUES ", YUGABYTED_TABLE_METRICS_TABLE_NAME)

	var valuesList []string
	for _, metrics := range visualizerTableMetricsList {
		value := fmt.Sprintf("('%s', '%s', '%s', %d, %d, %d, %d, '%s')",
			metrics.MigrationUUID,
			metrics.TableName,
			metrics.SchemaName,
			metrics.MigrationPhase,
			metrics.Status,
			metrics.CountLiveRows,
			metrics.CountTotalRows,
			metrics.InvocationTimestamp)

		valuesList = append(valuesList, value)
	}

	cmd += strings.Join(valuesList, ",")

	cmd += fmt.Sprintf(" ON CONFLICT (migration_uuid, table_name, schema_name, migration_phase) " +
		"DO UPDATE " +
		"SET " +
		"status = EXCLUDED.status," +
		"count_live_rows = EXCLUDED.count_live_rows," +
		"count_total_rows = EXCLUDED.count_total_rows," +
		"invocation_timestamp = EXCLUDED.invocation_timestamp;")

	return cp.executeCmdOnTarget(cmd)
}

func (cp *YugabyteD) executeInsertQuery(cmd string,
	migrationEvent MigrationEvent) error {

	cp.Mutex.Lock()
	defer cp.Mutex.Unlock()

	var err error

	log.Infof("Executing on yugabyted DB: [%s] for [%+v]", cmd, migrationEvent)
	connPool, err := cp.getConnPool()
	if err != nil {
		return err
	}

	_, err = connPool.Exec(context.Background(), cmd,
		migrationEvent.MigrationUUID,
		migrationEvent.MigrationPhase,
		migrationEvent.InvocationSequence,
		migrationEvent.MigrationDirectory,
		migrationEvent.DatabaseName,
		migrationEvent.SchemaName,
		migrationEvent.DBIP,
		migrationEvent.Port,
		migrationEvent.DBVersion,
		migrationEvent.Payload,
		migrationEvent.VoyagerInfo,
		migrationEvent.DBType,
		migrationEvent.Status,
		migrationEvent.InvocationTimestamp)

	if err == nil {
		return nil
	}
	log.Warnf("Error while running [%s]: %s", cmd, err)
	time.Sleep(time.Second)
	err2 := cp.reconnect()
	if err2 != nil {
		log.Warnf("Failed to reconnect to the yugabyted database: %s", err2)
	}

	if err != nil {
		return fmt.Errorf("couldn't execute command %s on yugabyted db. error: %w", cmd, err)
	}

	return nil
}

// Function to execute any cmd on yugabyted DB.
func (cp *YugabyteD) executeCmdOnTarget(cmd string) error {
	maxAttempts := 5
	var err error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		log.Infof("Executing on YugabyteD DB: [%s]", cmd)
		connPool, err := cp.getConnPool()
		if err != nil {
			return err
		}

		_, err = connPool.Exec(context.Background(), cmd)
		if err == nil {
			return nil
		}
		log.Warnf("Error while running [%s] attempt %d: %s", cmd, attempt, err)
		time.Sleep(time.Second)
		err2 := cp.reconnect()
		if err2 != nil {
			log.Warnf("Failed to reconnect to the yugabyted database: %s", err2)
			break
		}
	}
	if err != nil {
		return fmt.Errorf("couldn't execute command %s on yugabyted db. error: %w", cmd, err)
	}
	return nil
}

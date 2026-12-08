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
package cp

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

// Status mappings for data export/import
var EXPORT_OR_IMPORT_DATA_STATUS_INT_TO_STR = map[int]string{
	0: "NOT STARTED",
	1: "IN PROGRESS",
	2: "DONE",
	3: "COMPLETED",
}

// Inverse mapping: status strings to integers
var UPDATE_ROW_COUNT_STATUS_STR_TO_INT = map[string]int{
	"NOT STARTED": 0,
	"IN PROGRESS": 1,
	"DONE":        2,
	"COMPLETED":   3,
}

// Event types that control planes match on to pick a phase and a step.
const (
	EVENT_TYPE_IMPORT_SCHEMA   = "IMPORT SCHEMA"
	EVENT_TYPE_FINALIZE_SCHEMA = "FINALIZE SCHEMA"
)

// Migration phase mappings
var MIGRATION_PHASE_MAP = map[string]int{
	"ASSESS MIGRATION":       1,
	"EXPORT SCHEMA":          2,
	"ANALYZE SCHEMA":         3,
	"EXPORT DATA":            4,
	EVENT_TYPE_IMPORT_SCHEMA: 5,
	"IMPORT DATA":            6,
}

// IsExportPhase checks if the event type is an export phase (phases 1-4)
func IsExportPhase(eventType string) bool {
	return MIGRATION_PHASE_MAP[eventType] <= 4
}

// IsImportPhase checks if the event type is an import phase (phases 5-6)
func IsImportPhase(eventType string) bool {
	return MIGRATION_PHASE_MAP[eventType] > 4
}

type ControlPlane interface {
	Init() error
	Finalize()

	MigrationAssessmentStarted(*MigrationAssessmentStartedEvent)
	MigrationAssessmentCompleted(*MigrationAssessmentCompletedEvent)

	ExportSchemaStarted(*ExportSchemaStartedEvent)
	ExportSchemaCompleted(*ExportSchemaCompletedEvent) // Only success is reported.

	SchemaAnalysisStarted(*SchemaAnalysisStartedEvent)
	SchemaAnalysisIterationCompleted(*SchemaAnalysisIterationCompletedEvent)

	SnapshotExportStarted(*SnapshotExportStartedEvent)
	UpdateExportedRowCount([]*UpdateExportedRowCountEvent)
	SnapshotExportCompleted(*SnapshotExportCompletedEvent)

	// Live export only; only the yugabytedb control plane records these. A
	// pg_dump snapshot sends the SnapshotExport events instead of
	// LiveSnapshotExportStarted, as offline.
	LiveSnapshotExportStarted(*LiveSnapshotExportStartedEvent)
	ChangesExportStarted(*ChangesExportStartedEvent)

	ImportSchemaStarted(*ImportSchemaStartedEvent)
	ImportSchemaCompleted(*ImportSchemaCompletedEvent)

	// Sent instead of the ImportSchema events by import schema --post-snapshot-import.
	FinalizeSchemaStarted(*FinalizeSchemaStartedEvent)
	FinalizeSchemaCompleted(*FinalizeSchemaCompletedEvent)

	// Only the yugabytedb control plane records these; the others ignore them.
	ArchiveChangesStarted(*ArchiveChangesStartedEvent)
	ArchiveChangesCompleted(*ArchiveChangesCompletedEvent)

	SnapshotImportStarted(*SnapshotImportStartedEvent)
	UpdateImportedRowCount([]*UpdateImportedRowCountEvent)
	SnapshotImportCompleted(*SnapshotImportCompletedEvent)

	// Live import to target only; only the yugabytedb control plane records it.
	ChangesImportStarted(*ChangesImportStartedEvent)

	// Live source export and live import to target only; only the yugabytedb
	// control plane records them. cmd counts nothing for them unless
	// WantsCDCEventCounts is true.
	UpdateCDCEventCounts([]*UpdateCDCEventCountsEvent)
	WantsCDCEventCounts() bool

	// Live source export only, once its replication slot and publication
	// exist; only the yugabytedb control plane records it.
	ReportCDCResources(*CDCResourcesEvent)

	// Only the yugabytedb control plane records these two; the others ignore
	// them. Nothing sent MigrationEnded before end migration did.
	MigrationEndStarted(*MigrationEndStartedEvent)
	MigrationEnded(*MigrationEndedEvent)

	// ClaimStep, CloseStep and ChildProcessEnv are the step claiming hooks; see
	// design-specs/cp-step-claiming.md. Control planes without step claiming
	// implement them as no-ops. ClaimStep resolves the migration id only when
	// step claiming is on, so a run without it is unaffected.
	ClaimStep(migrationUUID func() (uuid.UUID, error), step string, onLost func(err error)) error
	CloseStep(runErr error) error
	ChildProcessEnv(environ []string, joinParent bool) []string
}

func GetSchemaList(schema string) []string {
	return strings.Split(schema, "|")
}

func SplitTableNameForPG(tableName string) (string, string) {
	splitTableName := strings.Split(tableName, ".")
	return splitTableName[0], splitTableName[1]
}

type BaseEvent struct {
	EventType     string
	MigrationUUID uuid.UUID
	DBType        string
	DatabaseName  string
	SchemaNames   []string
	DBIP          []string
	Port          int
	DBVersion     string
}

type BaseUpdateRowCountEvent struct {
	BaseEvent
	TableName         string
	Status            string
	TotalRowCount     int64
	CompletedRowCount int64
}

type VoyagerInstance struct {
	IP                 string
	OperatingSystem    string
	DiskSpaceAvailable uint64 // Available disk space in bytes
	ExportDirectory    string
}

// TableMetrics represents table-level metrics for both export and import phases
// This is used by both YBM and Yugabyted control plane implementations
type TableMetrics struct {
	MigrationUUID       uuid.UUID `json:"migration_uuid"`
	TableName           string    `json:"table_name"`
	SchemaName          string    `json:"schema_name"`
	MigrationPhase      int       `json:"migration_phase"`
	Status              int       `json:"status"` // 0: NOT-STARTED, 1: IN-PROGRESS, 2: DONE, 3: COMPLETED
	CountLiveRows       int64     `json:"count_live_rows"`
	CountTotalRows      int64     `json:"count_total_rows"`
	InvocationTimestamp string    `json:"invocation_timestamp"`
}

// PrepareVoyagerInstance gathers information about the Voyager instance
func PrepareVoyagerInstance(exportDir string) *VoyagerInstance {
	ip, err := utils.GetLocalIP()
	log.Infof("voyager machine ip: %s\n", ip)
	if err != nil {
		log.Warnf("failed to obtain local IP address: %v", err)
	}

	//TODO: for import data cmd, the START and COMPLETE readings of available disk space can be very different
	diskSpace, err := getAvailableDiskSpace(exportDir)
	log.Infof("voyager disk space available: %d\n", diskSpace)
	if err != nil {
		log.Warnf("failed to determine available disk space: %v", err)
	}

	return &VoyagerInstance{
		IP:                 ip,
		OperatingSystem:    runtime.GOOS,
		DiskSpaceAvailable: diskSpace,
		ExportDirectory:    exportDir,
	}
}

// getAvailableDiskSpace returns available disk space for a given directory path
func getAvailableDiskSpace(dirPath string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dirPath, &stat); err != nil {
		return 0, fmt.Errorf("error getting disk space for directory %q: %w", dirPath, err)
	}
	// Available blocks * size per block to get available space in bytes
	return stat.Bavail * uint64(stat.Bsize), nil
}

type ExportSchemaStartedEvent struct {
	BaseEvent
}

type ExportSchemaCompletedEvent struct {
	BaseEvent
}

type MigrationAssessmentStartedEvent struct {
	BaseEvent
}

type MigrationAssessmentCompletedEvent struct {
	BaseEvent
	// Report field allows control plane decoupling:
	// - Yugabyted: receives a JSON string (pre-marshaled in yugabyted_event_builder.go)
	// - YBM: receives AssessMigrationPayloadYBM struct (marshaled once when sending to API)
	// This enables each control plane to optimize its data flow independently
	Report interface{}
}

type SchemaAnalysisStartedEvent struct {
	BaseEvent
}

type SchemaAnalysisIterationCompletedEvent struct {
	BaseEvent
	// AnalysisReport is a common struct (utils.SchemaReport) used by both control planes
	// - Yugabyted: marshals it to JSON string before storing in database
	// - YBM: passes struct directly, marshaled once when sending to API
	// Both achieve single marshal, different patterns based on storage mechanism
	AnalysisReport utils.SchemaReport
}

type SnapshotExportStartedEvent struct {
	BaseEvent
}

type UpdateExportedRowCountEvent struct {
	BaseUpdateRowCountEvent
}

type SnapshotExportCompletedEvent struct {
	BaseEvent
}

type LiveSnapshotExportStartedEvent struct {
	BaseEvent
}

// Sent when a live export starts streaming changes.
type ChangesExportStartedEvent struct {
	BaseEvent
	// Debezium exported the snapshot and has just finished it, so the snapshot
	// is recorded as exported in the same write.
	SnapshotExported bool
}

type ImportSchemaStartedEvent struct {
	BaseEvent
}

type ImportSchemaCompletedEvent struct {
	BaseEvent
}

type FinalizeSchemaStartedEvent struct {
	BaseEvent
}

type FinalizeSchemaCompletedEvent struct {
	BaseEvent
}

// AsImportSchemaStartedEvent is what control planes without a finalize phase
// of their own (yugabyted, ybaeon) record for finalize.
func (e *FinalizeSchemaStartedEvent) AsImportSchemaStartedEvent() *ImportSchemaStartedEvent {
	event := ImportSchemaStartedEvent{BaseEvent: e.BaseEvent}
	event.EventType = EVENT_TYPE_IMPORT_SCHEMA
	return &event
}

func (e *FinalizeSchemaCompletedEvent) AsImportSchemaCompletedEvent() *ImportSchemaCompletedEvent {
	event := ImportSchemaCompletedEvent{BaseEvent: e.BaseEvent}
	event.EventType = EVENT_TYPE_IMPORT_SCHEMA
	return &event
}

type ArchiveChangesStartedEvent struct {
	BaseEvent
}

type ArchiveChangesCompletedEvent struct {
	BaseEvent
}

type SnapshotImportStartedEvent struct {
	BaseEvent
	// A live import that imports no snapshot this run: changes-only, or resumed
	// after its snapshot finished. Only the yugabytedb control plane reads it.
	NoSnapshotToImport bool
}

type UpdateImportedRowCountEvent struct {
	BaseUpdateRowCountEvent
}

type SnapshotImportCompletedEvent struct {
	BaseEvent
}

// Sent when a live import starts streaming changes.
type ChangesImportStartedEvent struct {
	BaseEvent
	// The import loaded a snapshot before streaming, so the snapshot is
	// recorded as imported in the same write.
	SnapshotImported bool
}

// One table's CDC event counts, cumulative over the migration. EventType is
// "EXPORT CHANGES" (exported by the source exporter) or "IMPORT CHANGES"
// (applied by the target importer). SchemaNames holds the table's schema.
type UpdateCDCEventCountsEvent struct {
	BaseEvent
	TableName string
	Inserts   int64
	Updates   int64
	Deletes   int64
	// Streaming stopped: record it whatever the throttle says.
	Final bool
}

// The CDC resources a live source export created on the source database.
// BaseEvent.DBType is the source type.
type CDCResourcesEvent struct {
	BaseEvent
	ReplicationSlot string
	Publication     string
}

type MigrationEndStartedEvent struct {
	BaseEvent
}

type MigrationEndedEvent struct {
	BaseEvent
}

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

// Package cptest plays the platform side of the yugabytedb control plane in
// tests: the voyager_core DDL Voyager never creates, planned operations, and
// the timeline of a migration. Only tests import it.
package cptest

import (
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/google/uuid"
)

// ControlPlaneSchemaDDL is the schema the control plane owns.
var ControlPlaneSchemaDDL = []string{
	`CREATE SCHEMA voyager_core`,
	`CREATE TABLE voyager_core.migration_state (
		id           bigserial PRIMARY KEY,
		migration_id uuid NOT NULL,
		name         text NOT NULL,
		scope        text NOT NULL DEFAULT '',
		value        boolean NOT NULL DEFAULT true,
		detail       jsonb,
		set_at       timestamptz NOT NULL DEFAULT now()
	)`,
	`CREATE INDEX migration_state_current_idx
		ON voyager_core.migration_state (migration_id, name, scope, set_at DESC, id DESC)`,
	`CREATE TABLE voyager_core.metadata (
		id              bigserial PRIMARY KEY,
		migration_id    uuid NOT NULL,
		kind            text NOT NULL,
		payload         jsonb NOT NULL,
		payload_version text NOT NULL,
		generated_at    timestamptz NOT NULL DEFAULT now()
	)`,
	`CREATE INDEX metadata_current_idx
		ON voyager_core.metadata (migration_id, kind, generated_at DESC, id DESC)`,
	`CREATE TABLE voyager_core.table_data_progress (
		migration_id            uuid NOT NULL,
		db_role                 text NOT NULL,
		direction               text NOT NULL,
		schema_name             text NOT NULL,
		table_name              text NOT NULL,
		status                  text NOT NULL DEFAULT 'not_started',
		snapshot_rows_estimated bigint,
		snapshot_rows           bigint NOT NULL DEFAULT 0,
		snapshot_rows_errored   bigint NOT NULL DEFAULT 0,
		cdc_inserts             bigint NOT NULL DEFAULT 0,
		cdc_updates             bigint NOT NULL DEFAULT 0,
		cdc_deletes             bigint NOT NULL DEFAULT 0,
		details                 jsonb,
		updated_at              timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (migration_id, db_role, direction, schema_name, table_name)
	)`,
}

// StepClaimSchemaDDL is what the platform adds for step claiming, on top of
// ControlPlaneSchemaDDL.
var StepClaimSchemaDDL = []string{
	`CREATE TABLE voyager_core.operation (
		id              uuid PRIMARY KEY,
		migration_id    uuid,
		sequence_id     bigint,
		issued_by       text,
		name            text,
		config          jsonb,
		idempotency_key text,
		created_at      timestamptz DEFAULT now()
	)`,
	`CREATE TABLE voyager_core.operation_step (
		id           bigserial PRIMARY KEY,
		operation_id uuid,
		step         text,
		ordinal      int,
		UNIQUE (operation_id, step)
	)`,
	`CREATE TABLE voyager_core.step_execution (
		id                bigserial PRIMARY KEY,
		migration_id      uuid NOT NULL,
		operation_step_id bigint NOT NULL,
		step              text NOT NULL,
		executor_ref      jsonb,
		started_at        timestamptz DEFAULT now(),
		last_heartbeat_at timestamptz DEFAULT now(),
		status            text DEFAULT 'running' CHECK (status IN ('running','succeeded','failed','stopped')),
		reason            text,
		error_message     text,
		finished_at       timestamptz
	)`,
	`CREATE UNIQUE INDEX one_running_per_step ON voyager_core.step_execution (migration_id, step) WHERE status = 'running'`,
	`ALTER TABLE voyager_core.migration_state ADD COLUMN step_execution_id bigint`,
	`ALTER TABLE voyager_core.metadata ADD COLUMN step_execution_id bigint`,
	`ALTER TABLE voyager_core.table_data_progress ADD COLUMN step_execution_id bigint`,
}

// CreateSchema runs ControlPlaneSchemaDDL and then StepClaimSchemaDDL.
func CreateSchema(db *sql.DB) error {
	for _, ddl := range append(append([]string{}, ControlPlaneSchemaDDL...), StepClaimSchemaDDL...) {
		if _, err := db.Exec(ddl); err != nil {
			return fmt.Errorf("%s: %w", ddl, err)
		}
	}
	return nil
}

// PlanOperation registers an operation of the migration with the given planned
// steps, in order, and returns its id.
func PlanOperation(db *sql.DB, migrationID uuid.UUID, steps ...string) (uuid.UUID, error) {
	id := uuid.New()
	_, err := db.Exec(`INSERT INTO voyager_core.operation (id, migration_id) VALUES ($1, $2)`, id, migrationID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert operation: %w", err)
	}
	for i, step := range steps {
		_, err := db.Exec(`INSERT INTO voyager_core.operation_step (operation_id, step, ordinal) VALUES ($1, $2, $3)`, id, step, i)
		if err != nil {
			return uuid.Nil, fmt.Errorf("insert operation step %s: %w", step, err)
		}
	}
	return id, nil
}

// TimelineSQL is timeline.sql, which scripts/cp-timeline.sh runs through psql.
//
//go:embed timeline.sql
var TimelineSQL string

// Timeline renders TimelineSQL for a migration, one table per query. A query
// that fails renders its error in place of its table.
func Timeline(db *sql.DB, migrationID uuid.UUID) (string, error) {
	var out strings.Builder
	for _, block := range strings.Split(TimelineSQL, `\echo `)[1:] {
		title, query, _ := strings.Cut(block, "\n")
		query = strings.TrimSuffix(strings.TrimSpace(query), ";")
		out.WriteString("\n== " + title + " ==\n")
		if err := renderQuery(&out, db, query, migrationID); err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func renderQuery(out *strings.Builder, db *sql.DB, query string, migrationID uuid.UUID) error {
	rows, err := db.Query(query, migrationID)
	if err != nil {
		out.WriteString(err.Error() + "\n")
		return nil
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(columns, "\t"))
	values := make([]sql.NullString, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return err
		}
		cells := make([]string, len(values))
		for i, v := range values {
			cells[i] = v.String
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return w.Flush()
}

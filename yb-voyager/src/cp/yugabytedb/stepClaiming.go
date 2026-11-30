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
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	goerrors "github.com/go-errors/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	log "github.com/sirupsen/logrus"
	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
)

// See design-specs/cp-step-claiming.md.

// OPERATION_ID_ENV_VAR turns step claiming on. EXECUTOR_REF_ENV_VAR is an
// optional JSON object stored as-is on the step execution.
const OPERATION_ID_ENV_VAR = controlPlane.OPERATION_ID_ENV_VAR
const EXECUTOR_REF_ENV_VAR = "EXECUTOR_REF"
const STEP_EXECUTION_ID_ENV_VAR = controlPlane.STEP_EXECUTION_ID_ENV_VAR

type stepClaimingMode int

const (
	stepClaimingOff stepClaimingMode = iota
	stepClaimingClaim
	stepClaimingJoin
)

type stepClaimingEnv struct {
	mode        stepClaimingMode
	operationID uuid.UUID
	joinID      int64
	executorRef *string
}

const OPERATION_TABLE = "operation"
const OPERATION_STEP_TABLE = "operation_step"
const STEP_EXECUTION_TABLE = "step_execution"

const QUALIFIED_OPERATION_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + OPERATION_TABLE
const QUALIFIED_OPERATION_STEP_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + OPERATION_STEP_TABLE
const QUALIFIED_STEP_EXECUTION_TABLE_NAME = CONTROL_PLANE_SCHEMA + "." + STEP_EXECUTION_TABLE

const STEP_EXECUTION_ID_COLUMN = "step_execution_id"

const (
	defaultHeartbeatInterval  = 10 * time.Second
	stepExecutionCloseTimeout = 10 * time.Second
	// The close records the step's outcome, so a brief blip is retried, within a
	// budget that stays short of a pod's default 30 s termination grace period.
	stepExecutionCloseAttempts       = 3
	stepExecutionCloseAttemptTimeout = 3 * time.Second
	stepExecutionCloseRetryDelay     = time.Second
	uniqueViolationSQLState          = "23505"
	oneRunningPerStepConstraint      = "one_running_per_step"
)

type stepExecution struct {
	id   int64
	step string
	pool *pgxpool.Pool
	stop chan struct{}

	// mu guards closed and doneErr.
	mu               sync.Mutex
	closed           bool
	heartbeatStopped bool
	doneErr          error

	// joined is a step execution held by the parent process: this process
	// stamps with its id but never heartbeats or closes it. pool is nil.
	joined bool
}

// releaseLocked ends the heartbeat and releases the step execution's pool. Callers hold a.mu.
func (a *stepExecution) releaseLocked() {
	a.closed = true
	a.stopHeartbeatLocked()
	a.pool.Close()
}

func (a *stepExecution) stopHeartbeatLocked() {
	if !a.heartbeatStopped {
		a.heartbeatStopped = true
		close(a.stop)
	}
}

// readStepClaimingEnv reads the step claiming env vars: off when neither
// VOYAGER_OPERATION_ID nor VOYAGER_STEP_EXECUTION_ID is set, claim for the
// first, join for the second. Both set is an error.
func readStepClaimingEnv() (stepClaimingEnv, error) {
	rawOperationID := os.Getenv(OPERATION_ID_ENV_VAR)
	rawJoinID := os.Getenv(STEP_EXECUTION_ID_ENV_VAR)
	if rawOperationID != "" && rawJoinID != "" {
		return stepClaimingEnv{}, goerrors.Errorf("%s and %s must not both be set", OPERATION_ID_ENV_VAR, STEP_EXECUTION_ID_ENV_VAR)
	}
	if rawJoinID != "" {
		joinID, err := strconv.ParseInt(rawJoinID, 10, 64)
		if err != nil || joinID <= 0 {
			return stepClaimingEnv{}, goerrors.Errorf("%s=%q is not a positive integer", STEP_EXECUTION_ID_ENV_VAR, rawJoinID)
		}
		return stepClaimingEnv{mode: stepClaimingJoin, joinID: joinID}, nil
	}
	if rawOperationID == "" {
		return stepClaimingEnv{}, nil
	}
	operationID, err := uuid.Parse(rawOperationID)
	if err != nil {
		return stepClaimingEnv{}, goerrors.Errorf("%s=%q is not a uuid: %w", OPERATION_ID_ENV_VAR, rawOperationID, err)
	}
	env := stepClaimingEnv{mode: stepClaimingClaim, operationID: operationID}
	rawExecutorRef := os.Getenv(EXECUTOR_REF_ENV_VAR)
	if rawExecutorRef == "" {
		return env, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawExecutorRef), &parsed); err != nil || parsed == nil {
		return stepClaimingEnv{}, goerrors.Errorf("%s must be a JSON object, got %q", EXECUTOR_REF_ENV_VAR, rawExecutorRef)
	}
	env.executorRef = &rawExecutorRef
	return env, nil
}

func childProcessEnv(environ []string, stepExecutionID *int64) []string {
	env := controlPlane.WithoutStepClaimingEnv(environ)
	if stepExecutionID != nil {
		env = append(env, fmt.Sprintf("%s=%d", STEP_EXECUTION_ID_ENV_VAR, *stepExecutionID))
	}
	return env
}

func (cp *YugabyteDB) stepClaimingEnabled() bool {
	return cp.claimingEnv.mode != stepClaimingOff
}

// ChildProcessEnv returns environ for a child Voyager process: both step
// claiming vars removed, and when joinParent is set and a step execution is
// held, VOYAGER_STEP_EXECUTION_ID set to it so the child joins.
func (cp *YugabyteDB) ChildProcessEnv(environ []string, joinParent bool) []string {
	var stepExecutionID *int64
	if joinParent {
		stepExecutionID = cp.activeStepExecutionID()
	}
	return childProcessEnv(environ, stepExecutionID)
}

// checkStepClaimingTables fails when a table or column step claiming uses is missing
// or lacks a privilege it needs.
func (cp *YugabyteDB) checkStepClaimingTables() error {
	for _, check := range []struct {
		table      string
		privileges []string
	}{
		{QUALIFIED_OPERATION_TABLE_NAME, []string{"SELECT"}},
		{QUALIFIED_OPERATION_STEP_TABLE_NAME, []string{"SELECT"}},
		{QUALIFIED_STEP_EXECUTION_TABLE_NAME, []string{"INSERT", "SELECT", "UPDATE"}},
	} {
		var oid *uint32
		err := cp.connPool.QueryRow(context.Background(), `SELECT to_regclass($1)::oid`, check.table).Scan(&oid)
		if err != nil {
			return fmt.Errorf("check table %s on yugabytedb control plane db: %w", check.table, err)
		}
		if oid == nil {
			return goerrors.Errorf("table %s does not exist on the yugabytedb control plane db", check.table)
		}
		for _, privilege := range check.privileges {
			var allowed bool
			err := cp.connPool.QueryRow(context.Background(),
				`SELECT has_table_privilege($1::text::regclass, $2)`, check.table, privilege).Scan(&allowed)
			if err != nil {
				return fmt.Errorf("check %s privilege on table %s of yugabytedb control plane db: %w", privilege, check.table, err)
			}
			if !allowed {
				return goerrors.Errorf("%s privilege is needed on table %s of the yugabytedb control plane db", privilege, check.table)
			}
		}
	}
	for _, table := range []string{QUALIFIED_MIGRATION_STATE_TABLE_NAME, QUALIFIED_METADATA_TABLE_NAME} {
		var present bool
		err := cp.connPool.QueryRow(context.Background(), `
			SELECT EXISTS (
				SELECT 1 FROM pg_attribute
				WHERE attrelid = to_regclass($1) AND attname = $2 AND NOT attisdropped)`,
			table, STEP_EXECUTION_ID_COLUMN).Scan(&present)
		if err != nil {
			return fmt.Errorf("check column %s of table %s on yugabytedb control plane db: %w", STEP_EXECUTION_ID_COLUMN, table, err)
		}
		if !present {
			return goerrors.Errorf("column %s of table %s does not exist on the yugabytedb control plane db", STEP_EXECUTION_ID_COLUMN, table)
		}
	}
	return nil
}

// newStepExecutionPool opens the step execution's own pool for the claim, heartbeat and close.
// It is separate from cp.connPool, which Finalize closes before the step execution is
// closed and whose writers hold connMutex while retrying; a heartbeat must not
// wait behind them. A pool, not one connection, because the heartbeat goroutine
// and the close can run at the same time.
func (cp *YugabyteDB) newStepExecutionPool() (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(context.Background(), os.Getenv(DB_CONN_STRING_ENV_VAR))
	if err != nil {
		return nil, fmt.Errorf("connect to yugabytedb control plane db for the step execution: %w", err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to yugabytedb control plane db for the step execution: %w", err)
	}
	return pool, nil
}

// ClaimStep claims step for the migration and starts the step execution's heartbeat.
// In join mode it instead joins the parent's step execution, with no heartbeat.
// onLost is called from the heartbeat goroutine when the step execution can no longer
// be held; the command must stop. A second call while a step execution is held is a no-op.
func (cp *YugabyteDB) ClaimStep(migrationUUID func() (uuid.UUID, error), step string, onLost func(err error)) error {
	if !cp.stepClaimingEnabled() {
		return nil
	}
	migrationID, err := migrationUUID()
	if err != nil {
		return fmt.Errorf("resolve migration id: %w", err)
	}
	return cp.claimStep(migrationID, step, onLost)
}

func (cp *YugabyteDB) claimStep(migrationID uuid.UUID, step string, onLost func(err error)) error {
	if cp.claimingEnv.mode == stepClaimingClaim && migrationID == uuid.Nil {
		return goerrors.Errorf("migration id unknown: %s is not set and the migration has no status record", metadb.MigrationUUIDEnvVarName)
	}
	cp.stepExecutionMu.Lock()
	defer cp.stepExecutionMu.Unlock()
	if cp.stepExecution != nil {
		return nil
	}
	pool, err := cp.newStepExecutionPool()
	if err != nil {
		return err
	}
	if cp.claimingEnv.mode == stepClaimingJoin {
		defer pool.Close()
		execution, err := cp.joinStepExecution(pool, migrationID)
		if err != nil {
			return err
		}
		cp.stepExecution = execution
		log.Infof("Joined step execution %d (step %s) held by the parent process", execution.id, execution.step)
		return nil
	}
	id, err := cp.claimStepInTx(pool, migrationID, step)
	if err != nil {
		pool.Close()
		return err
	}
	execution := &stepExecution{id: id, step: step, pool: pool, stop: make(chan struct{})}
	cp.stepExecution = execution
	log.Infof("Claimed step %s of operation %s as step execution %d", step, cp.claimingEnv.operationID, id)
	go cp.heartbeatStepExecution(execution, onLost)
	return nil
}

// joinStepExecution checks that the step execution of VOYAGER_STEP_EXECUTION_ID is
// running and belongs to the migration, and returns it for stamping only.
func (cp *YugabyteDB) joinStepExecution(pool *pgxpool.Pool, migrationID uuid.UUID) (*stepExecution, error) {
	id := cp.claimingEnv.joinID
	ctx, cancel := context.WithTimeout(context.Background(), stepExecutionCloseTimeout)
	defer cancel()
	var step, status string
	var executionMigrationID uuid.UUID
	err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT step, status, migration_id FROM %s WHERE id = $1`,
		QUALIFIED_STEP_EXECUTION_TABLE_NAME), id).Scan(&step, &status, &executionMigrationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, goerrors.Errorf("step execution %d from %s does not exist", id, STEP_EXECUTION_ID_ENV_VAR)
	}
	if err != nil {
		return nil, fmt.Errorf("join step execution %d: %w", id, err)
	}
	if status != "running" {
		return nil, goerrors.Errorf("step execution %d is %s, not running", id, status)
	}
	if executionMigrationID != migrationID {
		return nil, goerrors.Errorf("step execution %d belongs to migration %s, not migration %s", id, executionMigrationID, migrationID)
	}
	return &stepExecution{id: id, step: step, joined: true}, nil
}

func (cp *YugabyteDB) claimStepInTx(pool *pgxpool.Pool, migrationID uuid.UUID, step string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), stepExecutionCloseTimeout)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("claim step %s: begin transaction: %w", step, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// 1. Find this command's step in the operation's plan, and check the
	// operation belongs to the migration this export dir is for.
	var operationStepID int64
	var operationMigrationID uuid.UUID
	err = tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT os.id, o.migration_id
		FROM %s os JOIN %s o ON o.id = os.operation_id
		WHERE os.operation_id = $1 AND os.step = $2`,
		QUALIFIED_OPERATION_STEP_TABLE_NAME, QUALIFIED_OPERATION_TABLE_NAME),
		cp.claimingEnv.operationID, step).Scan(&operationStepID, &operationMigrationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, goerrors.Errorf("step %s is not planned for operation %s", step, cp.claimingEnv.operationID)
	}
	if err != nil {
		return 0, fmt.Errorf("claim step %s: find planned step: %w", step, err)
	}
	if operationMigrationID != migrationID {
		return 0, goerrors.Errorf("operation %s belongs to migration %s, not migration %s",
			cp.claimingEnv.operationID, operationMigrationID, migrationID)
	}

	// 2. The insert is the claim. one_running_per_step allows one running step
	// execution per (migration, step), so any running one, live or stale, makes
	// this fail. Voyager never closes another process's step execution.
	var id int64
	err = tx.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO %s (migration_id, operation_step_id, step, executor_ref)
		VALUES ($1, $2, $3, $4::jsonb)
		RETURNING id`, QUALIFIED_STEP_EXECUTION_TABLE_NAME),
		migrationID, operationStepID, step, cp.claimingEnv.executorRef).Scan(&id)
	// YugabyteDB leaves ConstraintName empty and names the index only in Message.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationSQLState &&
		(pgErr.ConstraintName == oneRunningPerStepConstraint || strings.Contains(pgErr.Message, oneRunningPerStepConstraint)) {
		return 0, goerrors.Errorf("step %s of migration %s is already running", step, migrationID)
	}
	if err != nil {
		return 0, fmt.Errorf("claim step %s: insert step execution: %w", step, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("claim step %s: commit: %w", step, err)
	}
	return id, nil
}

func (cp *YugabyteDB) heartbeatStepExecution(a *stepExecution, onLost func(err error)) {
	ticker := time.NewTicker(cp.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), cp.heartbeatInterval)
		tag, err := a.pool.Exec(ctx, fmt.Sprintf(
			`UPDATE %s SET last_heartbeat_at = now() WHERE id = $1 AND status = 'running'`,
			QUALIFIED_STEP_EXECUTION_TABLE_NAME), a.id)
		cancel()
		select {
		case <-a.stop:
			return
		default:
		}
		if err != nil {
			log.Warnf("Heartbeat for step execution %d failed, retrying: %v", a.id, err)
			continue
		}
		// No row updated: the controller closed the step execution (a cancel).
		if tag.RowsAffected() == 0 {
			onLost(goerrors.Errorf("step %s (step execution %d) was closed by the control plane; stopping", a.step, a.id))
			return
		}
	}
}

// CloseStep closes the held step execution: succeeded when runErr is nil and the
// step's own done event was recorded, failed otherwise. It does nothing when no step execution is held or it
// is already closed, so both the normal and the exit path can call it.
func (cp *YugabyteDB) CloseStep(runErr error) error {
	cp.stepExecutionMu.Lock()
	a := cp.stepExecution
	cp.stepExecutionMu.Unlock()
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.joined {
		return nil
	}
	defer a.releaseLocked()

	// The command succeeded but recording its done event failed: the platform
	// must not read the missing done entry as success.
	if runErr == nil && a.doneErr != nil {
		runErr = fmt.Errorf("recording the step's completion in the control plane failed: %w", a.doneErr)
	}
	// Before the close: a heartbeat that then matches 0 rows is seeing our own
	// close, not a cancel, and must not report the step as lost.
	a.stopHeartbeatLocked()
	tag, err := retryClose(func(ctx context.Context) (pgconn.CommandTag, error) {
		if runErr == nil {
			return a.pool.Exec(ctx, closeStepExecutionSQL("'succeeded'", "NULL"), a.id)
		}
		return a.pool.Exec(ctx, closeStepExecutionSQL("'failed'", "$2"), a.id, runErr.Error())
	}, stepExecutionCloseRetryDelay)
	if err != nil {
		return fmt.Errorf("close step execution %d: %w", a.id, err)
	}
	if tag.RowsAffected() == 0 {
		return goerrors.Errorf("close step execution %d: it is no longer running", a.id)
	}
	return nil
}

// retryClose runs the guarded close until it succeeds or the attempts run out.
// 0 rows is a success here: the guard keeps whoever closed it first final.
func retryClose(closeOnce func(ctx context.Context) (pgconn.CommandTag, error), delay time.Duration) (pgconn.CommandTag, error) {
	var tag pgconn.CommandTag
	var err error
	for attempt := 1; attempt <= stepExecutionCloseAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), stepExecutionCloseAttemptTimeout)
		tag, err = closeOnce(ctx)
		cancel()
		if err == nil {
			return tag, nil
		}
		log.Warnf("Closing the step execution failed (attempt %d of %d): %v", attempt, stepExecutionCloseAttempts, err)
		if attempt < stepExecutionCloseAttempts {
			time.Sleep(delay)
		}
	}
	return tag, err
}

func closeStepExecutionSQL(status, errorMessage string) string {
	return fmt.Sprintf(`UPDATE %s SET status = %s, error_message = %s, finished_at = now()
		WHERE id = $1 AND status = 'running'`, QUALIFIED_STEP_EXECUTION_TABLE_NAME, status, errorMessage)
}

// activeStepExecutionID is the id to stamp on rows written now, nil when no
// step execution is open.
func (cp *YugabyteDB) activeStepExecutionID() *int64 {
	cp.stepExecutionMu.Lock()
	a := cp.stepExecution
	cp.stepExecutionMu.Unlock()
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	id := a.id
	return &id
}

// stepExecutionOwningDoneEvent returns the held step execution when eventType is
// the done event of its own step. A joined step execution is never returned: its
// parent closes it.
func (cp *YugabyteDB) stepExecutionOwningDoneEvent(eventType string) *stepExecution {
	cp.stepExecutionMu.Lock()
	a := cp.stepExecution
	cp.stepExecutionMu.Unlock()
	if a == nil || a.joined || stepForEventType[eventType] != a.step {
		return nil
	}
	return a
}

func (a *stepExecution) recordDoneErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.doneErr = err
}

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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/noopcp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

type closeRecordingControlPlane struct {
	*noopcp.NoopControlPlane
	finalized bool
	closes    []error
}

func (r *closeRecordingControlPlane) Finalize() { r.finalized = true }

func (r *closeRecordingControlPlane) CloseStep(runErr error) error {
	r.closes = append(r.closes, runErr)
	return nil
}

func withRecordingControlPlane(t *testing.T) *closeRecordingControlPlane {
	origControlPlane, origShutdown, origErrExitErr := controlPlane, ProcessShutdownRequested.Load(), utils.ErrExitErr
	t.Cleanup(func() {
		controlPlane = origControlPlane
		ProcessShutdownRequested.Store(origShutdown)
		utils.ErrExitErr = origErrExitErr
	})
	recorder := &closeRecordingControlPlane{NoopControlPlane: noopcp.New()}
	controlPlane = recorder
	ProcessShutdownRequested.Store(false)
	utils.ErrExitErr = nil
	return recorder
}

func TestFinalizeAndCloseStep(t *testing.T) {
	t.Run("a normal return closes succeeded after finalizing", func(t *testing.T) {
		recorder := withRecordingControlPlane(t)
		finalizeAndCloseStep()
		assert.True(t, recorder.finalized)
		assert.Equal(t, []error{nil}, recorder.closes)
	})
	t.Run("a return after a signal closes failed", func(t *testing.T) {
		recorder := withRecordingControlPlane(t)
		ProcessShutdownRequested.Store(true)
		finalizeAndCloseStep()
		require.Len(t, recorder.closes, 1)
		assert.EqualError(t, recorder.closes[0], "interrupted by a signal")
	})
}

func TestCloseStepOnExit(t *testing.T) {
	t.Run("closes failed with the ErrExit error", func(t *testing.T) {
		recorder := withRecordingControlPlane(t)
		utils.ErrExitErr = errors.New("export failed")
		closeStepOnExit()
		assert.Equal(t, []error{utils.ErrExitErr}, recorder.closes)
	})
	t.Run("closes failed as interrupted without an ErrExit error", func(t *testing.T) {
		recorder := withRecordingControlPlane(t)
		closeStepOnExit()
		require.Len(t, recorder.closes, 1)
		assert.EqualError(t, recorder.closes[0], "command was interrupted before it completed")
	})
}

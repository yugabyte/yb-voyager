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

	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/srcdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
)

func TestIterativeCutoverSupported(t *testing.T) {
	tests := []struct {
		name            string
		fallbackEnabled bool
		sourceDBType    string
		targetDBType    string
		expected        bool
	}{
		{"postgresql to yugabytedb with fall-back", true, POSTGRESQL, YUGABYTEDB, true},
		{"postgresql to yugabytedb without fall-back", false, POSTGRESQL, YUGABYTEDB, false},
		{"oracle to yugabytedb with fall-back", true, ORACLE, YUGABYTEDB, false},
		{"postgresql to yugabytedb-amp with fall-back", true, POSTGRESQL, YUGABYTEDB_AMP, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msr := &metadb.MigrationStatusRecord{
				FallbackEnabled: tt.fallbackEnabled,
				SourceDBConf:    &srcdb.Source{DBType: tt.sourceDBType},
				TargetDBConf:    &tgtdb.TargetConf{TargetDBType: tt.targetDBType},
			}
			assert.Equal(t, tt.expected, iterativeCutoverSupported(msr))
		})
	}
}

func TestCheckTargetDBTypeKnownForCutover(t *testing.T) {
	tests := []struct {
		name               string
		prepareForFallBack bool
		fallForwardEnabled bool
		targetDBConf       *tgtdb.TargetConf
		expectedErr        string
	}{
		{"fall-back before import data started", true, false, nil,
			"start 'import data' before initiating cutover to target with fall-back or fall-forward: the target database type is not known yet"},
		{"fall-forward before import data started", false, true, nil,
			"start 'import data' before initiating cutover to target with fall-back or fall-forward: the target database type is not known yet"},
		{"no fall-back or fall-forward before import data started", false, false, nil, ""},
		{"fall-back with a known amp target", true, false, &tgtdb.TargetConf{TargetDBType: YUGABYTEDB_AMP}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msr := &metadb.MigrationStatusRecord{FallForwardEnabled: tt.fallForwardEnabled, TargetDBConf: tt.targetDBConf}
			err := checkTargetDBTypeKnownForCutover(msr, tt.prepareForFallBack)
			if tt.expectedErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.expectedErr)
		})
	}
}

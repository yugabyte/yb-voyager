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
	"github.com/stretchr/testify/require"
)

func TestShouldSkipDDLReplicaIdentity(t *testing.T) {
	originalTargetDBType := tconf.TargetDBType
	t.Cleanup(func() { tconf.TargetDBType = originalTargetDBType })

	tests := []struct {
		name         string
		targetDBType string
		stmt         string
		expectedSkip bool
	}{
		{"yugabytedb skips replica identity full", YUGABYTEDB, `ALTER TABLE ONLY public.orders REPLICA IDENTITY FULL;`, true},
		{"postgresql skips replica identity full", POSTGRESQL, `ALTER TABLE ONLY public.orders REPLICA IDENTITY FULL;`, true},
		{"amp keeps replica identity full", YUGABYTEDB_AMP, `ALTER TABLE ONLY public.orders REPLICA IDENTITY FULL;`, false},
		{"amp keeps replica identity full on case-sensitive names", YUGABYTEDB_AMP, `ALTER TABLE ONLY "Sales"."Order Items" REPLICA IDENTITY FULL;`, false},
		{"amp keeps replica identity using index", YUGABYTEDB_AMP, `ALTER TABLE ONLY public.orders REPLICA IDENTITY USING INDEX orders_uk;`, false},
		{"amp still skips session variables", YUGABYTEDB_AMP, `SET client_min_messages = warning;`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tconf.TargetDBType = tt.targetDBType
			skip, err := shouldSkipDDL(tt.stmt, TABLE)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedSkip, skip)
		})
	}
}

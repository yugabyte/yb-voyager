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
package srcdb

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

func TestCheckPGVersionInSupportedRange(t *testing.T) {
	tests := []struct {
		name                string
		pgVersion           string
		maxSupportedVersion string
		expectedErr         string
	}{
		{"amp pg19 accepted", "19.0 (Debian 19.0-2.pgdg13+1)", MAX_SUPPORTED_AMP_PG_VERSION, ""},
		{"amp pg20 rejected", "20.1", MAX_SUPPORTED_AMP_PG_VERSION, "current source db version: 20.1. Supported versions: 9 to 19"},
		{"postgresql pg18 accepted", "18.2", MAX_SUPPORTED_PG_VERSION, ""},
		{"postgresql pg19 rejected", "19.0", MAX_SUPPORTED_PG_VERSION, "current source db version: 19.0. Supported versions: 9 to 18"},
		{"empty version", "", MAX_SUPPORTED_AMP_PG_VERSION, "failed to get source database version"},
		{"unparsable version", "devel", MAX_SUPPORTED_AMP_PG_VERSION, "failed to extract major version from source database version: devel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPGVersionInSupportedRange(tt.pgVersion, utils.CHANGES_ONLY, tt.maxSupportedVersion)
			if tt.expectedErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.expectedErr)
		})
	}
}

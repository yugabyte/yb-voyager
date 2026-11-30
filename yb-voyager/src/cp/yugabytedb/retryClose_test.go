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
package yugabytedb

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
)

func TestRetryClose(t *testing.T) {
	blip := errors.New("connection reset")
	for _, tc := range []struct {
		name          string
		results       []error
		expectedCalls int
		expectedErr   error
	}{
		{name: "first try succeeds", results: []error{nil}, expectedCalls: 1},
		{name: "a blip then success", results: []error{blip, nil}, expectedCalls: 2},
		{name: "every try fails", results: []error{blip, blip, blip}, expectedCalls: 3, expectedErr: blip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			_, err := retryClose(func(ctx context.Context) (pgconn.CommandTag, error) {
				err := tc.results[calls]
				calls++
				return pgconn.NewCommandTag("UPDATE 1"), err
			}, 0)
			assert.Equal(t, tc.expectedCalls, calls)
			assert.Equal(t, tc.expectedErr, err)
		})
	}
}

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
package sqlname

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestQuoteRawCatalogIdentifier(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "lowercase", raw: "id", want: `"id"`},
		{name: "mixed case", raw: "MixedCase", want: `"MixedCase"`},
		{name: "space", raw: "row id", want: `"row id"`},
		{name: "reserved keyword", raw: "select", want: `"select"`},
		{name: "embedded quote", raw: `row"id`, want: `"row""id"`},
		{name: "surrounding quotes", raw: `"id"`, want: `"""id"""`},
		{name: "dot", raw: "row.id", want: `"row.id"`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.want, QuoteRawCatalogIdentifier(testCase.raw))
		})
	}
}

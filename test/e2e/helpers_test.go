// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e_test

import "strings"

// emptyField reports whether a reconfig log line shows the field empty. IRO's
// text log uses remove=null and add=[], while older structured output used
// JSON keys; accept both shapes.
func emptyField(line, field string) bool {
	for _, marker := range []string{
		field + "=null", field + "=[]",
		`"` + field + `":null`, `"` + field + `":[]`,
	} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

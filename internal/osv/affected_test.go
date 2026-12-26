// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package osv

import (
	"encoding/json"
	"testing"
)

func TestIsUnreviewed(t *testing.T) {
	for _, test := range []struct {
		name string
		json string
		want bool
	}{
		{"no database_specific", `{}`, false},
		{"null database_specific", `{"database_specific": null}`, false},
		{"no review status", `{"database_specific": {"url": "https://pkg.go.dev/vuln/GO-2000-0001"}}`, false},
		{"reviewed", `{"database_specific": {"review_status": "REVIEWED"}}`, false},
		{"unreviewed", `{"database_specific": {"review_status": "UNREVIEWED"}}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var e Entry
			if err := json.Unmarshal([]byte(test.json), &e); err != nil {
				t.Fatal(err)
			}
			if got := e.IsUnreviewed(); got != test.want {
				t.Errorf("got %t, want %t", got, test.want)
			}
		})
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/panelarr/meta/internal/store/storetest"
)

// The upgrade forgets the stored "0 % the same" answers that may really be
// answers without a rating.
func TestMigrationForgetsUnratedVerdicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	for applied := true; applied; {
		if _, err := s.MigrateDown(ctx); err != nil {
			t.Fatal(err)
		}
		st, err := s.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		applied = false
		for _, m := range st {
			applied = applied || m.Version == 8 && m.Applied
		}
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO duplicate_verdicts (pair_hash, judge, verdict) VALUES
		('\x01', 'j', '{"same": 0, "choice": ""}'),
		('\x02', 'j', '{"same": 0, "choice": "same_work"}'),
		('\x03', 'j', '{"same": 0, "choice": "different"}'),
		('\x04', 'j', '{"same": 0.4, "choice": ""}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Pool.Query(ctx, `SELECT get_byte(pair_hash, 0) FROM duplicate_verdicts ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kept []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, n)
	}
	if !slices.Equal(kept, []int{3, 4}) {
		t.Fatalf("kept %v", kept)
	}
}

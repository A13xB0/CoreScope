package main

import (
	"strings"
	"testing"
)

// The Data tab's observation read must search observations by
// transmission_id first; see dataObservationsSQL.
func TestDataObservationsSQLSearchesObservationsFirst(t *testing.T) {
	db := setupTestDB(t)
	if !db.isV3 {
		t.Skip("needs the v3 schema (observer_idx)")
	}
	rows, err := db.conn.Query("EXPLAIN QUERY PLAN "+dataObservationsSQL(true, db.hasResolvedPath), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) == 0 || !strings.HasPrefix(plan[0], "SEARCH o ") || !strings.Contains(plan[0], "transmission_id") {
		t.Fatalf("outer loop should search observations by transmission_id, plan: %q", plan)
	}
}

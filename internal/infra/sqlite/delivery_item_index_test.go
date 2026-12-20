package sqlite

import (
	"context"
	"os"
	"strings"
	"testing"
)

// notifier_deliveries_item is a partial index (WHERE media_item_id != 0). The
// planner uses it only when a query repeats that term: it cannot prove that a
// bound parameter or a join column is non-zero. Dropping the term silently
// turns these lookups into scans of every delivery — the cinema sweep's
// correlated subquery did that once per candidate file and read 21 GB per
// call on a production library. These tests pin the plans.

func queryPlan(t *testing.T, db *DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.R.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

// namedQuery returns the statement sqlc generates for name, read from its
// source file so the test checks the text the code actually runs.
func namedQuery(t *testing.T, file, name string) string {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	marker := "-- name: " + name + " "
	start := strings.Index(string(raw), marker)
	if start < 0 {
		t.Fatalf("%s not found in %s", name, file)
	}
	rest := string(raw)[start:]
	end := strings.Index(rest, ";")
	if end < 0 {
		t.Fatalf("%s has no terminating semicolon", name)
	}
	var body []string
	for _, line := range strings.Split(rest[:end], "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			body = append(body, line)
		}
	}
	return strings.Join(body, "\n")
}

func TestCinemaSweepUsesDeliveryItemIndex(t *testing.T) {
	db := openTestDB(t)
	plan := queryPlan(t, db, itemsWithUnrequestedFilesQuery, 0, 0, 25)
	if !strings.Contains(plan, "USING INDEX notifier_deliveries_item") {
		t.Fatalf("sweep subquery must search notifier_deliveries by item; plan:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN dl") {
		t.Fatalf("sweep subquery scans every delivery; plan:\n%s", plan)
	}
}

func TestListItemDeliveriesUsesDeliveryItemIndex(t *testing.T) {
	db := openTestDB(t)
	query := namedQuery(t, "queries/automation.sql", "ListItemDeliveries")
	plan := queryPlan(t, db, query, 7, 20)
	if !strings.Contains(plan, "USING INDEX notifier_deliveries_item") {
		t.Fatalf("status panel must search notifier_deliveries by item; plan:\n%s", plan)
	}
}

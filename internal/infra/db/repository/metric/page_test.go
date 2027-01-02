package metric

import (
	"os"
	"strings"
	"testing"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
)

// A read of the history starts at its time and ends at its limit: it must not
// hold SQLite's only connection for the whole table.
func TestHistoryQueryPlan(t *testing.T) {
	_, d := newRepo(t)
	if d.Driver != backend.SQLite {
		t.Skip("SQLite query plans")
	}
	raw, err := os.ReadFile("../../sqlc/gen/sqlite/metrics.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	_, query, _ := strings.Cut(string(raw), "const listServerMetricHistory = `")
	query, _, _ = strings.Cut(query, "`")
	var plan []string
	rows, err := d.SQL.QueryContext(dbtest.Ctx(t), "EXPLAIN QUERY PLAN "+query, make([]any, 7)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, "\n")
	if !strings.Contains(all, "idx_metric_samples_tier_bucket (tier=? AND bucket_start>? AND bucket_start<?)") || strings.Contains(all, "TEMP B-TREE FOR ORDER BY") {
		t.Errorf("plan:\n%s", all)
	}
}

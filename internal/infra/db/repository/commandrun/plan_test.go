package commandrun

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
)

// The history's page queries read their own index and stop at the limit:
// no full scan of command_runs, and no sort except for the few live runs.
// SQLite plans without bind values, which is how they run.
func TestListQueryPlans(t *testing.T) {
	if dbtest.Driver(t) != backend.SQLite {
		t.Skip("SQLite query plans")
	}
	_, d := open(t)
	raw, err := os.ReadFile("../../sqlc/query/sqlite/command_runs.sql")
	if err != nil {
		t.Fatal(err)
	}
	arg := regexp.MustCompile(`sqlc\.arg\(\w+\)`)
	query := func(name string) string {
		s := string(raw)
		i := strings.Index(s, "-- name: "+name+" ")
		if i < 0 {
			t.Fatalf("no query %s", name)
		}
		var lines []string
		for _, l := range strings.Split(s[i:i+strings.Index(s[i:], ";")], "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "--") {
				lines = append(lines, l)
			}
		}
		return arg.ReplaceAllString(strings.Join(lines, "\n"), "?")
	}
	for _, c := range []struct {
		name     string
		sortOK   bool
		wantPlan string
	}{
		{"ListAppCommandRuns", false, "idx_command_runs_app_started"},
		{"ListEndedCommandRuns", false, "idx_command_runs_ended"},
		{"ListLiveCommandRuns", true, "idx_command_runs_live"},
		// It reads the server's runs, at most 1000 an app, and sorts them.
		{"ListServerEndedCommandRuns", true, "(server_id=?)"},
	} {
		q := query(c.name)
		args := make([]any, strings.Count(q, "?"))
		rows, err := d.SQL.QueryContext(dbtest.Ctx(t), "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		all := strings.Join(plan, "\n")
		t.Logf("%s:\n%s", c.name, all)
		for _, p := range plan {
			if strings.HasPrefix(p, "SCAN r") && !strings.Contains(p, "INDEX") {
				t.Fatalf("%s scans command_runs:\n%s", c.name, all)
			}
			if strings.Contains(p, "TEMP B-TREE FOR ORDER BY") && !c.sortOK {
				t.Fatalf("%s sorts:\n%s", c.name, all)
			}
		}
		if !strings.Contains(all, c.wantPlan) {
			t.Fatalf("%s does not use %s:\n%s", c.name, c.wantPlan, all)
		}
	}
}

//go:build integration

package readers_test

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/full-chaos/dev-health-go/readers"
)

// An ownership row whose project_id resolves one project and whose
// project_key resolves another asserts at most one of the two ownerships,
// and nothing in the row says which. The join must emit neither (fail
// closed), the same rule acr's project-team graph producer applies. Clean
// rows, including a clean row for the same team and project, still reach.
func TestIntegrationProjectOwnershipJoinConflictingIdentityYieldsNoRow(t *testing.T) {
	client, seed := tmClient(t)
	ctx := context.Background()
	const org = "oc-org"
	var stmts []string
	for _, p := range []string{"a", "b", "c", "d"} {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO projects (id, org_id, provider, project_key, name, is_active, state, url, updated_at) VALUES ('oc-%s', '%s', 'gitlab', 'grp/oc-%s', 'p', 1, 'started', '', '2026-01-01 00:00:00')", p, org, p))
	}
	for _, o := range []struct{ team, ref, key, source string }{
		{"team-conflict", "oc-a", "'grp/oc-b'", "native"},            // project_id -> A, project_key -> B
		{"team-mixed", "oc-a", "'grp/oc-b'", "native"},               // the same conflicting row ...
		{"team-mixed", "oc-a", "NULL", "manual"},                     // ... and a clean row naming A
		{"team-same", "oc-c", "'grp/oc-c'", "native"},                // both columns -> C
		{"team-fallback", "no-such-project", "'grp/oc-d'", "native"}, // project_id -> nothing, project_key -> D
	} {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO team_project_ownership (org_id, provider, team_id, project_id, project_key, source, valid_from, valid_to, updated_at) VALUES ('%s', 'gitlab', '%s', '%s', %s, '%s', '2026-01-01 00:00:00', NULL, '2026-01-01 00:00:00')", org, o.team, o.ref, o.key, o.source))
	}
	for _, stmt := range stmts {
		if err := seed.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	current := readers.OwnershipValidityPredicate(readers.TimeBound{})
	all := []string{"gitlab:oc-a", "gitlab:oc-b", "gitlab:oc-c", "gitlab:oc-d"}
	allWant := [][2]string{{"gitlab:oc-a", "team-mixed"}, {"gitlab:oc-c", "team-same"}, {"gitlab:oc-d", "team-fallback"}}
	cases := []struct {
		name string
		join string
		ids  []string
		want [][2]string
	}{
		{"catalog", readers.ProjectOwnershipCatalogJoinSQL(current), nil, allWant},
		{"requested, every project", readers.ProjectOwnershipJoinSQL(current), all, allWant},
		// A request naming only one side of the conflict must not reach it
		// either: the other side is outside the requested subjects.
		{"requested, conflict's id side only", readers.ProjectOwnershipJoinSQL(current), []string{"gitlab:oc-a"}, [][2]string{{"gitlab:oc-a", "team-mixed"}}},
		{"requested, conflict's key side only", readers.ProjectOwnershipJoinSQL(current), []string{"gitlab:oc-b"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			statement := "SELECT concat(p.provider, ':', p.id), p.team_id FROM " + c.join + " ORDER BY 1, 2"
			ids := c.ids
			if ids == nil {
				ids = []string{}
			}
			var got [][2]string
			err := readers.QueryOrgScoped(ctx, client, statement, org, ids, func(row readers.RowScanner) error {
				var r [2]string
				if err := row.Scan(&r[0], &r[1]); err != nil {
					return err
				}
				got = append(got, r)
				return nil
			})
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows = %v, want %v", got, c.want)
			}
		})
	}
}

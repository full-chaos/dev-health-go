//go:build integration

package readers_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"testing"
	"time"

	clickhousedriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/full-chaos/dev-health-go/clickhouse"
	"github.com/full-chaos/dev-health-go/readers"
	"github.com/full-chaos/dev-health-go/schema"
)

// ReadTeamThemeMix resolves an evidence ref to a team through
// work_item_team_attributions keyed on work_item_id alone: an evidence ref
// carries no repository, so an id attributed under two repositories cannot
// be told apart. These cells pin what it does then, so the behaviour is a
// named, executed limit rather than an assumption:
//
//   - the same team under both repositories: the work unit is counted once
//     (both rows name the same team, so there is nothing to choose);
//   - two different teams: the id gives no vote (fail closed). Nothing in the
//     ref says which item it names, so neither team is asserted.
//
// ttmClient builds a fresh database with the team theme mix tables, runs the
// seed statements and returns a query client on it.
func ttmClient(t *testing.T, prefix string, seedStatements []string) *clickhouse.Client {
	t.Helper()
	required := os.Getenv("ACR_CLICKHOUSE_INTEGRATION_REQUIRED") == "1"
	dsn := os.Getenv("ACR_CLICKHOUSE_INTEGRATION_DSN")
	if dsn == "" || os.Getenv("ACR_CLICKHOUSE_INTEGRATION_ISOLATED") != "1" {
		if required {
			t.Fatal("ACR_CLICKHOUSE_INTEGRATION_DSN and ACR_CLICKHOUSE_INTEGRATION_ISOLATED=1 are required when reader integration is mandatory")
		}
		t.Skip("integration DSN not configured")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	database := fmt.Sprintf("%s_%d", prefix, rand.Uint64())
	options, err := clickhousedriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := clickhousedriver.Open(options)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := admin.Exec(ctx, "CREATE DATABASE "+database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+database)
		_ = admin.Close()
	})
	options.Auth.Database = database
	seed, err := clickhousedriver.Open(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	for _, stmt := range append(schema.DDL("work_unit_investments", "repos", "work_item_team_attributions"), seedStatements...) {
		if err := seed.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	parsed.Path = "/" + database
	client, err := clickhouse.NewClickHouseQueryClientWithOptions(clickhouse.Options{DSN: parsed.String(), QueryTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func ttmAttribution(org, repo, item, team string) string {
	return fmt.Sprintf("INSERT INTO work_item_team_attributions (org_id, repo_id, work_item_id, team_id, team_name, source, is_primary, confidence, computed_at) VALUES ('%s', '%s', '%s', '%s', '%s', 'linked_issue', 1, 'high', '2026-03-01 00:00:00')", org, repo, item, team, team)
}

func ttmUnit(org, id, item string, effort float64, theme string) string {
	return fmt.Sprintf(`INSERT INTO work_unit_investments (work_unit_id, from_ts, to_ts, effort_value, theme_distribution_json, subcategory_distribution_json, structural_evidence_json, computed_at, org_id) VALUES ('%s', '2026-02-01 00:00:00', '2026-04-01 00:00:00', %g, map('%s', 1), map(), '{"issues":["%s"],"prs":[]}', '2026-03-01 00:00:00', '%s')`, id, effort, theme, item, org)
}

func TestIntegrationReadTeamThemeMixItemIDUnderTwoRepositories(t *testing.T) {
	const org = "ttm-dup-org"
	const repoA, repoB = "33333333-3333-4333-8333-000000000001", "33333333-3333-4333-8333-000000000002"
	client := ttmClient(t, "ttm_dup", []string{
		// Same team under both repositories.
		ttmAttribution(org, repoA, "linear:SAME-1", "team-same"), ttmAttribution(org, repoB, "linear:SAME-1", "team-same"),
		ttmUnit(org, "u-same", "linear:SAME-1", 10, "risk"),
		// Two different teams under the two repositories.
		ttmAttribution(org, repoA, "linear:SPLIT-1", "team-a"), ttmAttribution(org, repoB, "linear:SPLIT-1", "team-b"),
		ttmUnit(org, "u-split", "linear:SPLIT-1", 10, "risk"),
	})
	rows, err := readers.ReadTeamThemeMix(context.Background(), client, org, []string{"team-same", "team-a", "team-b"}, readers.TimeBound{})
	if err != nil {
		t.Fatalf("ReadTeamThemeMix() error = %v", err)
	}
	risk := map[string]float64{}
	for _, row := range rows {
		if row.Kind == "theme" && row.Key == "risk" {
			risk[row.TeamID] += row.WorkUnits
		}
	}
	if risk["team-same"] != 1 {
		t.Errorf("same team under two repositories = %v, want the unit counted once (1)", risk["team-same"])
	}
	if risk["team-b"] != 0 || risk["team-a"] != 0 {
		t.Errorf("two teams = a:%v b:%v, want no vote for an id two teams hold under two repositories (a:0, b:0)", risk["team-a"], risk["team-b"])
	}
}

func ttmUnitRefs(org, id string, items []string, theme string) string {
	refs := ""
	for i, item := range items {
		if i > 0 {
			refs += ","
		}
		refs += `"` + item + `"`
	}
	return fmt.Sprintf(`INSERT INTO work_unit_investments (work_unit_id, from_ts, to_ts, effort_value, theme_distribution_json, subcategory_distribution_json, structural_evidence_json, computed_at, org_id) VALUES ('%s', '2026-02-01 00:00:00', '2026-04-01 00:00:00', 1, map('%s', 1), map(), '{"issues":[%s],"prs":[]}', '2026-03-01 00:00:00', '%s')`, id, theme, refs, org)
}

// An id two teams hold under two repositories gives no vote at all: a unit
// whose only evidence is that id goes to no team, and a unit with other
// evidence is decided by that evidence alone. Before, the ambiguous id voted
// for each team and the larger team id took the tie.
func TestIntegrationReadTeamThemeMixAmbiguousItemIDGivesNoVote(t *testing.T) {
	const org = "ttm-ambiguous-org"
	const repoA, repoB = "33333333-3333-4333-8333-000000000011", "33333333-3333-4333-8333-000000000012"
	client := ttmClient(t, "ttm_ambiguous", []string{
		ttmAttribution(org, repoA, "linear:SPLIT-1", "team-a"), ttmAttribution(org, repoB, "linear:SPLIT-1", "team-b"),
		ttmUnitRefs(org, "u-split-only", []string{"linear:SPLIT-1"}, "risk"),
		// team-a and team-d each hold SPLIT-2; CLEAN-1 is team-c's alone.
		// Counting the ambiguous id ties a, c and d at one vote each and
		// the larger team id (d) wins; without it, c is the one team.
		ttmAttribution(org, repoA, "linear:SPLIT-2", "team-a"), ttmAttribution(org, repoB, "linear:SPLIT-2", "team-d"),
		ttmAttribution(org, repoA, "linear:CLEAN-1", "team-c"),
		ttmUnitRefs(org, "u-mixed", []string{"linear:SPLIT-2", "linear:CLEAN-1"}, "feature_delivery"),
		// Control: an id under one repository still votes.
		ttmAttribution(org, repoA, "linear:CLEAN-2", "team-a"),
		ttmUnitRefs(org, "u-clean", []string{"linear:CLEAN-2"}, "operational"),
		// Control: two primary teams on ONE repository's item are not an
		// ambiguous id; the vote's tie-break still decides (larger team id).
		ttmAttribution(org, repoA, "linear:TWO-1", "team-a"), ttmAttribution(org, repoA, "linear:TWO-1", "team-b"),
		ttmUnitRefs(org, "u-two-primary", []string{"linear:TWO-1"}, "quality"),
	})
	rows, err := readers.ReadTeamThemeMix(context.Background(), client, org, []string{"team-a", "team-b", "team-c", "team-d"}, readers.TimeBound{})
	if err != nil {
		t.Fatalf("ReadTeamThemeMix() error = %v", err)
	}
	got := map[string]float64{}
	for _, row := range rows {
		if row.Kind == "theme" {
			got[row.TeamID+"/"+row.Key] += row.WorkUnits
		}
	}
	want := map[string]float64{"team-c/feature_delivery": 1, "team-a/operational": 1, "team-b/quality": 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("theme rows = %v, want %v (the ambiguous id gives no vote; CLEAN-1 decides u-mixed; CLEAN-2 still votes; one repository's two primary teams keep the tie-break)", got, want)
	}
}

// The team mix is a work-unit count: the stored effort_value (lines changed
// by default) is never read. Two teams hold one feature delivery unit and one
// risk unit each; one team's risk unit carries a stored effort of a billion.
// Both teams must read the same counts, so the planted unit cannot move a
// share, and a unit with zero stored effort still counts once.
func TestIntegrationReadTeamThemeMixIgnoresStoredEffortValue(t *testing.T) {
	const org = "ttm-effort-org"
	const repo = "33333333-3333-4333-8333-000000000003"
	client := ttmClient(t, "ttm_effort", []string{
		ttmAttribution(org, repo, "linear:S-1", "team-small"), ttmAttribution(org, repo, "linear:S-2", "team-small"), ttmAttribution(org, repo, "linear:S-3", "team-small"),
		ttmAttribution(org, repo, "linear:B-1", "team-big"), ttmAttribution(org, repo, "linear:B-2", "team-big"), ttmAttribution(org, repo, "linear:B-3", "team-big"),
		ttmUnit(org, "u-s-feature", "linear:S-1", 1, "feature_delivery"),
		ttmUnit(org, "u-s-risk", "linear:S-2", 1, "risk"),
		ttmUnit(org, "u-s-unsized", "linear:S-3", 0, "operational"),
		ttmUnit(org, "u-b-feature", "linear:B-1", 1, "feature_delivery"),
		// The planted large-LOC unit: still one work unit.
		ttmUnit(org, "u-b-risk", "linear:B-2", 1e9, "risk"),
		ttmUnit(org, "u-b-unsized", "linear:B-3", -5, "operational"),
	})
	rows, err := readers.ReadTeamThemeMix(context.Background(), client, org, []string{"team-small", "team-big"}, readers.TimeBound{})
	if err != nil {
		t.Fatalf("ReadTeamThemeMix() error = %v", err)
	}
	got := map[string]map[string]float64{"team-small": {}, "team-big": {}}
	for _, row := range rows {
		if row.Kind == "theme" {
			got[row.TeamID][row.Key] += row.WorkUnits
		}
	}
	for team, themes := range got {
		for theme, want := range map[string]float64{"feature_delivery": 1, "risk": 1, "operational": 1} {
			if themes[theme] != want {
				t.Errorf("%s %s = %v, want %v whatever each unit's stored effort", team, theme, themes[theme], want)
			}
		}
	}
}

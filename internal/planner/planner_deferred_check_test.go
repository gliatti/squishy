package planner

import (
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/dalibo/squishy/internal/inspect"
	"gitlab.com/dalibo/squishy/internal/translate"
)

// A deferred CHECK gets its own create_ddl step after create_fk and the
// function it calls, and not after the other routines: a routine that
// fails to be created does not hold it back.
func TestPlan_DeferredCheckWaitsForItsFunction(t *testing.T) {
	src := &inspect.SourceSchema{Database: "shop", Tables: []inspect.ObjectSnapshot{
		{Name: "OrderLine", Schema: "dbo", Database: "shop", Rows: 2},
	}}
	pg := &translate.Result{Plan: translate.SchemaPlan{
		Tables: []translate.PGTable{{Schema: "dbo", Name: "orderline", SourceSchema: "dbo", SourceName: "OrderLine"}},
		Routines: []translate.PGRoutine{
			{Kind: "function", Schema: "dbo", Name: "ispositive", DDL: "CREATE FUNCTION dbo.ispositive() …"},
			{Kind: "procedure", Schema: "dbo", Name: "archive", DDL: "CREATE PROCEDURE dbo.archive() …"},
		},
		DeferredChecks: []translate.PGDeferredCheck{{
			Schema: "dbo", Table: "orderline", Name: "ck_orderline_qty", Functions: []string{"dbo.ispositive"},
			DDL: "ALTER TABLE \"dbo\".\"orderline\" ADD CONSTRAINT \"ck_orderline_qty\" CHECK (…);\n",
		}},
	}}
	p := Build(src, pg, BuildOptions{PreserveSourceSchemas: true})
	steps := tsqlStepsByKind(p)
	ck := steps["create_ddl"]["check:dbo.orderline.ck_orderline_qty"]
	require.NotNil(t, ck)
	require.Equal(t, pg.Plan.DeferredChecks[0].DDL, ck.Payload["script"])
	fn := steps["create_routine"]["function:dbo.ispositive"]
	proc := steps["create_routine"]["procedure:dbo.archive"]
	fk := steps["create_fk"][""]
	require.ElementsMatch(t, []any{fk.ID, fn.ID}, toAny(ck.DependsOn))
	require.NotContains(t, ck.DependsOn, proc.ID)
	require.Greater(t, ck.Level, fn.Level)
	require.Contains(t, steps["validate"][""].DependsOn, ck.ID)
}

func toAny[T any](xs []T) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

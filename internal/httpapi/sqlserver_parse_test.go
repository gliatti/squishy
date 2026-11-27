package httpapi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/dalibo/squishy/internal/dialects"
	"gitlab.com/dalibo/squishy/internal/inspect"
	"gitlab.com/dalibo/squishy/internal/sqlparse/ast"
	"gitlab.com/dalibo/squishy/internal/translate"
)

// Modules renamed by sp_rename keep their former name in
// sys.sql_modules: dbo.ItemReport was created as dbo.ItemList, and
// dbo.PurgeItems as dbo.ItemPurge. Parsed as is, the view would replace
// the real dbo.ItemList and the procedure would exist under a name no
// caller uses. Each module takes the catalog name of its snapshot.
func TestParseSQLServerSnapshots_CatalogNameWins(t *testing.T) {
	dia, err := dialects.Get("sqlserver")
	require.NoError(t, err)
	src := &inspect.SourceSchema{
		Database: "shop",
		Tables: []inspect.ObjectSnapshot{{Schema: "dbo", Name: "Item", Database: "shop",
			DDL: "CREATE TABLE [dbo].[Item] ([Id] int NOT NULL, [Label] nvarchar(40) NULL, CONSTRAINT [PK_Item] PRIMARY KEY ([Id]));\n"}},
		Views: []inspect.ObjectSnapshot{
			{Schema: "dbo", Name: "ItemList", Database: "shop", DDL: "CREATE VIEW dbo.ItemList AS SELECT Id, Label FROM dbo.Item\n"},
			{Schema: "dbo", Name: "ItemReport", Database: "shop", DDL: "CREATE VIEW [dbo].[ItemList] AS SELECT Id FROM dbo.Item WHERE Id > 10\n"},
		},
		Procedures: []inspect.ObjectSnapshot{
			{Schema: "dbo", Name: "PurgeItems", Database: "shop", DDL: "CREATE PROCEDURE dbo.ItemPurge AS\nDELETE FROM dbo.Item WHERE Label IS NULL\n"},
			{Schema: "dbo", Name: "CountItems", Database: "shop", DDL: "create procedure COUNTITEMS @n int OUTPUT AS\nSELECT @n = COUNT(*) FROM dbo.Item\n"},
		},
	}
	stmts, warns, err := parseSQLServerSnapshots(dia, src)
	require.NoError(t, err)

	var views, procs []string
	for _, s := range stmts {
		switch x := s.(type) {
		case *ast.CreateView:
			views = append(views, x.View.Schema+"."+x.View.Name)
		case *ast.CreateProcedure:
			procs = append(procs, x.Schema+"."+x.Name)
		}
	}
	require.Equal(t, []string{"dbo.ItemList", "dbo.ItemReport"}, views)
	require.Equal(t, []string{"dbo.PurgeItems", "dbo.CountItems"}, procs)

	// One info warning per renamed module; a name that differs only by
	// case, or an unqualified one, is not a rename.
	require.Len(t, warns, 2)
	require.Equal(t, warnCatalogName, warns[0].Kind)
	require.Equal(t, "view.dbo.ItemReport", warns[0].Object)
	require.Contains(t, warns[0].Message, "dbo.ItemList")
	require.Equal(t, string(translate.SeverityInfo), warns[0].Severity)
	require.Equal(t, "procedure.dbo.PurgeItems", warns[1].Object)
	require.Contains(t, warns[1].Message, "dbo.ItemPurge")

	// Translated, the two views stay two views and the procedure keeps
	// its catalog name.
	res := translate.Translate(stmts, translate.Options{
		TargetSchema: "public", SourceKind: dialects.KindSQLServer, PreserveSourceSchemas: true,
	})
	var pgViews, pgRoutines []string
	for _, v := range res.Plan.Views {
		pgViews = append(pgViews, v.Schema+"."+v.Name)
	}
	for _, r := range res.Plan.Routines {
		pgRoutines = append(pgRoutines, r.Schema+"."+r.Name)
	}
	require.ElementsMatch(t, []string{"dbo.itemlist", "dbo.itemreport"}, pgViews)
	require.ElementsMatch(t, []string{"dbo.purgeitems", "dbo.countitems"}, pgRoutines)
}

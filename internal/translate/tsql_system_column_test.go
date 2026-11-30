package translate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/dalibo/squishy/internal/dataxfer"
)

const tsqlSystemColumnScript = `
CREATE TABLE dbo.Shelf (Ctid int NOT NULL PRIMARY KEY, Name nvarchar(40) NULL);
GO
CREATE TABLE dbo.Box (
  Id int NOT NULL PRIMARY KEY,
  Xmin float NOT NULL,
  XMAX float NOT NULL,
  Ctid int NOT NULL,
  CONSTRAINT CK_Box_Range CHECK (Xmin <= XMAX),
  CONSTRAINT FK_Box_Shelf FOREIGN KEY (Ctid) REFERENCES dbo.Shelf (Ctid));
GO
CREATE INDEX IX_Box_Xmin ON dbo.Box (Xmin) INCLUDE (Xmax);
GO
CREATE VIEW dbo.BoxWidth AS
SELECT e.Id, e.Xmax - e.Xmin AS Width, Xmin, o.Name
FROM dbo.Box e JOIN dbo.Shelf o ON o.Ctid = e.Ctid
GO
CREATE PROCEDURE dbo.MoveBox @id int, @dx float AS
BEGIN
  UPDATE dbo.Box SET Xmin = Xmin + @dx, Xmax = Xmax + @dx WHERE Id = @id;
  SELECT Xmin, Xmax FROM dbo.Box WHERE Id = @id;
END
GO
`

// A column named like a PostgreSQL system column (tableoid, xmin, cmin,
// xmax, cmax, ctid) cannot be created on PG, and a bare xmin in a query
// would read the system column. It gets a trailing _ in the table, its
// constraints and indexes, and every reference of the views and
// routines; the copy targets the same name.
func TestTSQLSystemColumn_RenamedEverywhere(t *testing.T) {
	res := tsqlRoutinesTranslate(t, tsqlSystemColumnScript)

	ext := tsqlTableOf(res, "dbo", "box")
	require.NotNil(t, ext)
	var names []string
	for _, c := range ext.Columns {
		names = append(names, c.Name)
	}
	require.Equal(t, []string{"id", "xmin_", "xmax_", "ctid_"}, names)
	require.Equal(t, []string{"ctid_"}, tsqlTableOf(res, "dbo", "shelf").PK)
	require.Equal(t, []string{`"xmin_" <= "xmax_"`}, ext.Checks)
	require.Nil(t, ext.CopyColumns, "the copy keeps the catalog default: source names, folded like the DDL")

	var idx *PGIndex
	for i := range res.Plan.Indexes {
		if res.Plan.Indexes[i].Table == "box" {
			idx = &res.Plan.Indexes[i]
		}
	}
	require.NotNil(t, idx)
	require.Equal(t, []string{"xmin_"}, idx.Columns)
	require.Equal(t, []string{"xmax_"}, idx.Include)
	require.Len(t, res.Plan.ForeignKeys, 1)
	require.Equal(t, []string{"ctid_"}, res.Plan.ForeignKeys[0].Columns)
	require.Equal(t, []string{"ctid_"}, res.Plan.ForeignKeys[0].RefColumns)

	// The view reads the renamed column, never the system one.
	require.Len(t, res.Plan.Views, 1)
	view := res.Plan.Views[0].DDL
	require.Contains(t, view, `"e"."xmax_" - "e"."xmin_" AS "width"`)
	require.Contains(t, view, `"o"."ctid_" = "e"."ctid_"`)
	proc := tsqlRoutineDDL(t, res, "procedure", "dbo", "movebox")
	require.Contains(t, proc, `"xmin_" = "xmin_" +`)
	for _, ddl := range []string{res.DDLScript, res.DDLPostCopy, view, proc} {
		for _, sys := range []string{"xmin", "xmax", "ctid"} {
			require.NotContains(t, ddl, `"`+sys+`"`, ddl)
			require.NotContains(t, ddl, " "+sys+" ", ddl)
			require.NotContains(t, ddl, "."+sys+" ", ddl)
		}
	}

	// One blocking prerequisite lists the renamed columns.
	require.Len(t, tsqlWarnings(res, tsqlWarnSystemColumn), 4)
	p := tsqlPrereq(res, tsqlSystemColumnTitle)
	require.NotNil(t, p)
	require.Equal(t, SeverityBlocking, p.Severity)
	require.Contains(t, p.Description, "dbo.Box.Xmin → xmin_")
	require.Contains(t, p.Description, "dbo.Shelf.Ctid → ctid_")
}

// The copier folds the source column names to the same PG names.
func TestTSQLSystemColumn_FoldMatchesCopier(t *testing.T) {
	for _, s := range []string{"tableoid", "XMIN", "Cmin", "xMax", "CMAX", "Ctid", "Xmin_", "XminValue", "ctid2"} {
		require.Equal(t, dataxfer.FoldSQLServerIdent(s), normalizeTSQLIdent(s), s)
	}
	require.Equal(t, "xmin_", normalizeTSQLIdent("Xmin"))
	require.Equal(t, "tableoid_", normalizeTSQLIdent("TableOID"))
	require.Equal(t, "xminvalue", normalizeTSQLIdent("XminValue"))
	require.Equal(t, "ctid_", tsqlParamName("@Ctid"))
	require.False(t, strings.HasSuffix(normalizeTSQLIdent("Xmin_"), "__"), "an existing trailing _ is kept as is")
}

package translate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A CHECK calling a user function cannot sit in CREATE TABLE: the
// function is created later, by its create_routine step. It is deferred
// to an ALTER TABLE naming the function it waits for; a CHECK without a
// user function stays inline.
func TestTSQLDeferredCheck_CallingUserFunction(t *testing.T) {
	res := tsqlRoutinesTranslate(t, `
CREATE TABLE dbo.OrderLine (
  Id int NOT NULL PRIMARY KEY,
  Qty int NOT NULL,
  Price decimal(9,2) NOT NULL,
  CONSTRAINT CK_OrderLine_Qty CHECK (dbo.IsPositive(Qty) = 1),
  CONSTRAINT CK_OrderLine_Price CHECK (Price >= 0));
GO
CREATE FUNCTION dbo.IsPositive (@v int) RETURNS bit AS
BEGIN
  RETURN CASE WHEN @v > 0 THEN 1 ELSE 0 END;
END
GO
`)
	tbl := tsqlTableOf(res, "dbo", "orderline")
	require.NotNil(t, tbl)
	require.Equal(t, []string{"ck_orderline_price"}, tbl.CheckNames, "the plain CHECK stays in CREATE TABLE")
	require.NotContains(t, res.DDLScript, "ck_orderline_qty")
	require.Contains(t, res.DDLScript, `CONSTRAINT "ck_orderline_price" CHECK`)

	require.Len(t, res.Plan.DeferredChecks, 1)
	dc := res.Plan.DeferredChecks[0]
	require.Equal(t, "dbo", dc.Schema)
	require.Equal(t, "orderline", dc.Table)
	require.Equal(t, "ck_orderline_qty", dc.Name)
	require.Equal(t, []string{"dbo.ispositive"}, dc.Functions)
	require.False(t, dc.NotValid)
	require.True(t, strings.HasPrefix(dc.DDL, `ALTER TABLE "dbo"."orderline" ADD CONSTRAINT "ck_orderline_qty" CHECK (`), dc.DDL)
	require.Contains(t, dc.DDL, `"dbo"."ispositive"("qty")`)
	require.NotNil(t, tsqlRoutine(res, "function", "ispositive"))

	// Without user functions, nothing is deferred.
	res = tsqlRoutinesTranslate(t, `
CREATE TABLE dbo.OrderLine (Id int NOT NULL PRIMARY KEY, Qty int NOT NULL, CONSTRAINT CK_Qty CHECK (Qty > 0 AND ABS(Qty) < 1000));
GO
`)
	require.Empty(t, res.Plan.DeferredChecks)
	require.Equal(t, []string{"ck_qty"}, tsqlTableOf(res, "dbo", "orderline").CheckNames)
}

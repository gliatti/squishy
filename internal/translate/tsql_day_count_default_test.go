package translate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// SQL Server reads an integer converted to datetime / smalldatetime as
// a day count from 1900-01-01, so `DEFAULT ((0))` on a datetime column
// is 1900-01-01; PG refuses an integer DEFAULT on a timestamp column
// (the whole CREATE TABLE fails). The integer constant becomes the same
// day; other types and non-constant defaults are left alone.
func TestTSQLDayCountDefault_IntegerOnDatetime(t *testing.T) {
	res := tsqlRoutinesTranslate(t, `
CREATE TYPE dbo.MarkType FROM datetime NULL;
GO
CREATE TABLE dbo.Booking (
  Id int NOT NULL PRIMARY KEY,
  Opened datetime NOT NULL CONSTRAINT DF_Booking_Opened DEFAULT ((0)),
  DueBy smalldatetime NULL CONSTRAINT DF_Booking_DueBy DEFAULT (((2000)-(1))-(1)),
  Marked dbo.MarkType NULL DEFAULT (-(1)),
  Created datetime NOT NULL DEFAULT (getdate()),
  Precise datetime2(3) NULL DEFAULT (sysdatetime()),
  Attempts int NOT NULL DEFAULT ((0)),
  Closed datetime NULL);
GO
ALTER TABLE dbo.Booking ADD CONSTRAINT DF_Booking_Closed DEFAULT ((7)) FOR Closed;
GO
CREATE PROCEDURE dbo.ListBookings @since datetime = 0 AS
SELECT Id FROM dbo.Booking WHERE Opened >= @since
GO
`)
	tbl := tsqlTableOf(res, "dbo", "booking")
	require.NotNil(t, tbl)
	def := map[string]string{}
	for _, c := range tbl.Columns {
		def[c.Name] = c.Default
	}
	require.Equal(t, "CAST(CAST('1900-01-01' AS date) + (0) AS timestamp)", def["opened"])
	require.Equal(t, "CAST(CAST('1900-01-01' AS date) + ((2000 - 1) - 1) AS timestamp)", def["dueby"])
	require.Equal(t, "CAST(CAST('1900-01-01' AS date) + (-1) AS timestamp)", def["marked"], "an alias of datetime too")
	require.Equal(t, "CAST(CAST('1900-01-01' AS date) + (7) AS timestamp)", def["closed"], "ALTER TABLE … DEFAULT … FOR")
	require.NotContains(t, def["created"], "1900-01-01")
	require.NotContains(t, def["precise"], "1900-01-01")
	require.Equal(t, "0", def["attempts"])
	require.Contains(t, tsqlRoutineDDL(t, res, "procedure", "dbo", "listbookings"), "DEFAULT CAST(CAST('1900-01-01' AS date) + (0) AS timestamp)")
}

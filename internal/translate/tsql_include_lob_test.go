package translate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// SQL Server stores a (max) INCLUDE column off-row; PostgreSQL stores
// INCLUDE columns in the index entry (at most 2704 bytes), so one long
// value makes CREATE INDEX fail, and with it the whole post-copy script.
// Such columns leave the INCLUDE list with an info warning; the keys,
// the other INCLUDE columns and the filter stay.
func TestTSQLIncludeLOB_DroppedFromInclude(t *testing.T) {
	res := tsqlRoutinesTranslate(t, `
CREATE TYPE dbo.LongText FROM nvarchar(max) NULL;
GO
CREATE TABLE dbo.Document (
  Id int NOT NULL PRIMARY KEY,
  Category int NOT NULL,
  Status int NOT NULL,
  Body nvarchar(max) NULL,
  Note dbo.LongText NULL,
  Payload varbinary(max) NULL,
  Meta xml NULL,
  Title nvarchar(200) NULL,
  Created datetime2(3) NOT NULL);
GO
CREATE INDEX IX_Document_Category_Status ON dbo.Document (Category, Status)
  INCLUDE (Body, Created, Note, Payload, Meta, Title) WHERE Status > 0;
GO
`)
	var idx *PGIndex
	for i := range res.Plan.Indexes {
		if res.Plan.Indexes[i].Name == "ix_document_category_status" {
			idx = &res.Plan.Indexes[i]
		}
	}
	require.NotNil(t, idx)
	require.Equal(t, []string{"category", "status"}, idx.Columns)
	require.Equal(t, []string{"created", "title"}, idx.Include)
	require.NotEmpty(t, idx.Where)
	require.Contains(t, res.DDLPostCopy, `INCLUDE ("created","title")`)

	ws := tsqlWarnings(res, tsqlWarnIncludeLOB)
	require.Len(t, ws, 4)
	require.Equal(t, string(SeverityInfo), ws[0].Severity)
	require.Contains(t, ws[0].Message, "INCLUDE column body")

	// Without a (max) column the INCLUDE list is kept whole.
	res = tsqlRoutinesTranslate(t, `
CREATE TABLE dbo.Document (Id int NOT NULL PRIMARY KEY, Category int NOT NULL, Title nvarchar(200) NULL);
GO
CREATE INDEX IX_Document_Category ON dbo.Document (Category) INCLUDE (Title, Id);
GO
`)
	require.Empty(t, tsqlWarnings(res, tsqlWarnIncludeLOB))
	require.Contains(t, res.DDLPostCopy, `INCLUDE ("title","id")`)
}

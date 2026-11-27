package translate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The inspector writes an untrusted SQL Server foreign key as ALTER TABLE
// … WITH NOCHECK ADD: the rows already there may violate it, so PG adds
// it NOT VALID and never VALIDATEs it (which would fail the post-copy
// script); a trusted one is added NOT VALID then validated, as before.
func TestTSQLUntrustedFK_StaysNotValid(t *testing.T) {
	res := tsqlRoutinesTranslate(t, `
CREATE TABLE dbo.Product (Id int NOT NULL PRIMARY KEY);
GO
CREATE TABLE dbo.Orders (Id int NOT NULL PRIMARY KEY);
GO
CREATE TABLE dbo.OrderLine (
  Id int NOT NULL PRIMARY KEY,
  OrderId int NOT NULL,
  ProductId int NULL,
  CONSTRAINT FK_OrderLine_Order FOREIGN KEY (OrderId) REFERENCES dbo.Orders (Id));
ALTER TABLE dbo.OrderLine WITH NOCHECK ADD CONSTRAINT FK_OrderLine_Product FOREIGN KEY (ProductId) REFERENCES dbo.Product (Id);
GO
`)
	fks := map[string]PGForeignKey{}
	for _, fk := range res.Plan.ForeignKeys {
		fks[fk.Name] = fk
	}
	require.True(t, fks["fk_orderline_product"].NotValid)
	require.False(t, fks["fk_orderline_order"].NotValid)
	post := res.DDLPostCopy
	require.Contains(t, post, `ADD CONSTRAINT "fk_orderline_product" FOREIGN KEY`)
	require.NotContains(t, post, `VALIDATE CONSTRAINT "fk_orderline_product"`)
	require.Contains(t, post, `VALIDATE CONSTRAINT "fk_orderline_order"`)
	for _, line := range strings.Split(post, "\n") {
		if strings.Contains(line, `ADD CONSTRAINT "fk_orderline_product"`) {
			require.True(t, strings.HasSuffix(line, "NOT VALID;"), line)
		}
	}
}

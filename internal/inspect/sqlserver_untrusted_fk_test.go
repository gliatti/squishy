package inspect

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An untrusted foreign key (sys.foreign_keys.is_not_trusted: added or
// re-enabled WITH NOCHECK) leaves CREATE TABLE and is written as SQL
// Server recreates it, ALTER TABLE … WITH NOCHECK ADD, so the parser
// marks it NoValidate; a trusted one stays inline.
func TestSSTableDDLUntrustedFK(t *testing.T) {
	tbl := &ssTable{
		Schema: "dbo", Name: "OrderLine",
		Columns: []ssColumn{
			{ID: 1, Name: "Id", Type: ssType{Name: "int"}},
			{ID: 2, Name: "OrderId", Type: ssType{Name: "int"}},
			{ID: 3, Name: "ProductId", Type: ssType{Name: "int"}, Nullable: true},
		},
		Keys: []ssKey{{Name: "PK_OrderLine", Primary: true, Cols: []ssKeyCol{{Name: "Id"}}}},
		FKs: []ssFK{
			{Name: "FK_OrderLine_Order", Cols: []string{"OrderId"}, RefSchema: "dbo", RefTable: "Orders", RefCols: []string{"Id"}, OnDelete: 1},
			{Name: "FK_OrderLine_Product", Cols: []string{"ProductId"}, RefSchema: "dbo", RefTable: "Product", RefCols: []string{"Id"}, NotTrusted: true},
		},
	}
	want := "CREATE TABLE [dbo].[OrderLine] (\n" +
		"    [Id] int NOT NULL,\n" +
		"    [OrderId] int NOT NULL,\n" +
		"    [ProductId] int NULL,\n" +
		"    CONSTRAINT [PK_OrderLine] PRIMARY KEY NONCLUSTERED ([Id] ASC),\n" +
		"    CONSTRAINT [FK_OrderLine_Order] FOREIGN KEY ([OrderId]) REFERENCES [dbo].[Orders] ([Id]) ON DELETE CASCADE\n" +
		");\n" +
		"ALTER TABLE [dbo].[OrderLine] WITH NOCHECK ADD CONSTRAINT [FK_OrderLine_Product] FOREIGN KEY ([ProductId]) REFERENCES [dbo].[Product] ([Id]);\n"
	require.Equal(t, want, ssTableDDL(tbl))
}

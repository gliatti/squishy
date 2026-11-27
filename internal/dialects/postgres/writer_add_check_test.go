package postgres

import "testing"

// A CHECK added after CREATE TABLE: named or left to PG, NOT VALID when
// the source did not check the existing rows.
func TestWriteAlterTableAddCheck(t *testing.T) {
	got := Write([]Stmt{
		&AlterTableAddCheck{Schema: "shop", Table: "line", Name: "ck_line_qty", Expr: `("shop"."is_positive"("qty") = true)`},
		&AlterTableAddCheck{Schema: "shop", Table: "line", Expr: `("qty" < 1000)`, NotValid: true},
	})
	want := `ALTER TABLE "shop"."line" ADD CONSTRAINT "ck_line_qty" CHECK (("shop"."is_positive"("qty") = true));
ALTER TABLE "shop"."line" ADD CHECK (("qty" < 1000)) NOT VALID;
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

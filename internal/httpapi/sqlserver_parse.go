package httpapi

import (
	"errors"
	"strings"

	"gitlab.com/dalibo/squishy/internal/dialects"
	"gitlab.com/dalibo/squishy/internal/inspect"
	"gitlab.com/dalibo/squishy/internal/sqlparse/ast"
	"gitlab.com/dalibo/squishy/internal/translate"
)

// warnCatalogName is the warning kind of a SQL Server module whose
// definition text names it differently from the catalog.
const warnCatalogName = "name.catalog_rename"

// parseSQLServerSnapshots parses the snapshots of a SQL Server database:
// the tables in one pass (their synthesized DDL carries the catalog
// names), then every module (view, trigger, procedure, function) on its
// own, so that its statement can take the name of its snapshot.
// sys.sql_modules keeps the CREATE text as it was written: a module
// renamed by sp_rename still carries its former name there, and parsing
// it as is would create it under that name — over another object of
// that name, or under a name nothing calls. The catalog name wins, with
// an info warning. T-SQL modules need no `;` and run to the next GO, so
// snapshots are separated by GO.
func parseSQLServerSnapshots(dia dialects.Dialect, schema *inspect.SourceSchema) ([]ast.Stmt, []translate.Warning, error) {
	sep := []byte("\nGO\n\n")
	var tables []byte
	for _, s := range schema.Tables {
		tables = append(tables, s.DDL...)
		tables = append(tables, sep...)
	}
	stmts, err := dia.Parse(string(tables))
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	var warns []translate.Warning
	for _, group := range []struct {
		kind  string
		snaps []inspect.ObjectSnapshot
	}{
		{"view", schema.Views}, {"trigger", schema.Triggers}, {"procedure", schema.Procedures},
		{"function", schema.Functions}, {"event", schema.Events},
	} {
		for _, s := range group.snaps {
			mod, err := dia.Parse(s.DDL + string(sep))
			if err != nil {
				errs = append(errs, err)
			}
			for _, st := range mod {
				if was, renamed := tsqlTakeCatalogName(st, s.Schema, s.Name); renamed {
					warns = append(warns, translate.Warning{
						Object:   group.kind + "." + s.Schema + "." + s.Name,
						Kind:     warnCatalogName,
						Severity: string(translate.SeverityInfo),
						Message: "the definition of " + group.kind + " " + s.Schema + "." + s.Name + " creates " + was +
							" (renamed by sp_rename, which leaves the definition text unchanged): migrated under its catalog name " + s.Schema + "." + s.Name +
							"; a reference to the former name inside its body is not renamed",
					})
				}
				break
			}
			stmts = append(stmts, mod...)
		}
	}
	return stmts, warns, errors.Join(errs...)
}

// tsqlTakeCatalogName gives the module statement st the catalog schema
// and name of its snapshot. It reports the name the text gave when it
// differs (identifiers compare case-insensitively, as in a default SQL
// Server collation); st is left alone when it creates no module.
func tsqlTakeCatalogName(st ast.Stmt, schema, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	var textSchema, textName string
	switch x := st.(type) {
	case *ast.CreateView:
		textSchema, textName = x.View.Schema, x.View.Name
		x.View.Schema, x.View.Name = schema, name
	case *ast.CreateProcedure:
		textSchema, textName = x.Schema, x.Name
		x.Schema, x.Name = schema, name
	case *ast.CreateFunction:
		textSchema, textName = x.Schema, x.Name
		x.Schema, x.Name = schema, name
	case *ast.CreateTrigger:
		// A trigger lives in the schema of its table: only its name.
		textName = x.Name
		x.Name = name
	default:
		return "", false
	}
	if strings.EqualFold(textName, name) && (textSchema == "" || strings.EqualFold(textSchema, schema)) {
		return "", false
	}
	if textSchema == "" {
		return textName, true
	}
	return textSchema + "." + textName, true
}

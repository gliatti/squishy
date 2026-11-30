// Package planner decomposes a migration into an ordered DAG of steps and
// initial step_batches entries ready for enqueueing.
package planner

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	oracle "gitlab.com/dalibo/squishy/internal/dialects/oracle"
	"gitlab.com/dalibo/squishy/internal/inspect"
	"gitlab.com/dalibo/squishy/internal/translate"
)

// Step is an in-memory representation of a squishy.steps row before persistence.
type Step struct {
	ID        uuid.UUID
	Seq       int
	Kind      string // inspect|create_ddl|copy_table|create_index|create_fk|create_routine|validate
	Target    string
	Priority  int16
	Payload   map[string]any
	DependsOn []uuid.UUID
	RowsTotal int64
	Level     int
}

// Plan is the full in-memory plan: steps with resolved dependencies.
type Plan struct {
	Steps []Step
}

// BuildOptions controls plan-shape variants that depend on
// instance-creation choices the user made (target DB / schema names,
// whether squishy must create the target DB itself, etc).
type BuildOptions struct {
	TargetSchema   string // PG schema (e.g. "public", "hr")
	TargetDBName   string // PG database (e.g. "hr"). Used by create_target_db step payload.
	CreateTargetDB bool   // emit a leading create_target_db step
	// SkipData omits copy_table + create_index steps. Useful when iterating
	// on the routine/trigger translator after a successful first run: PG
	// already has the rows + indexes, only the routines DDL changed. With
	// SkipData=true, create_fk depends directly on create_ddl (so FK and
	// routine creation still run in order on the existing schema).
	SkipData bool
	// PreserveSourceSchemas mirrors translate.Options.PreserveSourceSchemas
	// (SQL Server): each object lives in the PG schema the translator
	// mapped its source schema to, so the step payloads carry that schema
	// (the translated table's / routine's) instead of TargetSchema.
	PreserveSourceSchemas bool
}

// copySourceVariantSystemTimeHistory is the copy_table payload
// source_variant read by the worker (internal/worker, same constant name)
// to copy the history rows of a MariaDB system-versioned table.
const copySourceVariantSystemTimeHistory = "system_time_history"

// Build produces a DAG from an inspected source schema + a translated PG plan.
// The planner is deterministic: steps are assigned sequential seq numbers and
// dependencies are encoded by UUID references.
//
// Ordering:
//  0. create_target_db (optional; only when opts.CreateTargetDB is true)
//  1. inspect (the freshly-captured source is already in DB; the step re-validates drift)
//  2. create_ddl (all CREATE TABLE, no indexes / no FKs yet)
//  3. copy_table:<name> for each table, parallelizable
//  4. create_index:<table> per table (depends on copy_table of the same table)
//  5. create_fk (depends on all create_index steps)
//  6. create_routine for each view/trigger/procedure/function (post-FK, once the schema is stable)
//     then create_ddl:check:<table> per CHECK calling a user function (after that function)
//  7. validate (depends on everything)
func Build(source *inspect.SourceSchema, pg *translate.Result, opts BuildOptions) *Plan {
	p := &Plan{}

	addStep := func(kind, target string, prio int16, payload map[string]any, deps ...uuid.UUID) uuid.UUID {
		s := Step{
			ID: uuid.New(), Seq: len(p.Steps), Kind: kind, Target: target,
			Priority: prio, Payload: payload, DependsOn: deps,
		}
		p.Steps = append(p.Steps, s)
		return s.ID
	}

	// Optional create_target_db step: when the user chose the dedicated_db
	// mapping strategy, squishy must CREATE DATABASE on the admin pool
	// before anything else (the per-migration target pool isn't connected
	// to a database that exists yet). Idempotent on the worker side.
	var preDeps []uuid.UUID
	if opts.CreateTargetDB {
		createDBID := addStep("create_target_db", "", 5, map[string]any{
			"db_name": opts.TargetDBName,
		})
		preDeps = []uuid.UUID{createDBID}
	}

	// targetSchema is the PG schema where the migrated objects live. The
	// translator already qualifies its DDL with this name; we propagate it
	// into every step payload so the worker handlers can target the same
	// schema (instead of the legacy hard-coded "mig").
	targetSchema := opts.TargetSchema
	if targetSchema == "" {
		targetSchema = "public"
	}

	inspectID := addStep("inspect", "", 10, map[string]any{"database": source.Database}, preDeps...)
	ddlID := addStep("create_ddl", "", 20, map[string]any{
		"script": pg.DDLScript,
	}, inspectID)

	// One copy_table step per base table — skipped under SkipData.
	copyIDs := make(map[string]uuid.UUID)
	// copySchemas maps a copy step target to the PG schema the rows land
	// in (create_index payloads reuse it).
	copySchemas := make(map[string]string)
	if !opts.SkipData {
		for _, tbl := range source.Tables {
			pgTbl := translatedTable(pg, tbl)
			if tbl.Schema != "" && pgTbl == nil {
				// A SQL Server table the translator did not create — the
				// loser of a fold collision ([Orders] vs [orders] in a
				// case-sensitive database, reported as the blocking
				// name.fold_collision) or a table it skipped — has no PG
				// table of its own: copying it would target another
				// table (or none). No copy_table, hence no create_index,
				// and no validate check (tableChecks skips it too).
				continue
			}
			// A SQL Server snapshot carries its T-SQL schema (the pool is
			// opened on the database): the source table is schema.table,
			// and its rows go to the PG schema the translator mapped it
			// to. The other dialects read <database>.<table> into the
			// migration's target schema.
			srcSchema, tgtSchema, target := tbl.Database, targetSchema, tbl.Name
			if tbl.Schema != "" {
				srcSchema, target = tbl.Schema, tbl.Schema+"."+tbl.Name
				if pgTbl != nil && pgTbl.Schema != "" {
					tgtSchema = pgTbl.Schema
				}
			}
			payload := map[string]any{
				"schema":        srcSchema,
				"table":         tbl.Name,
				"rows":          tbl.Rows,
				"target_schema": tgtSchema,
			}
			// The translator sets an explicit copy list when the source
			// catalog's default — every non-generated, non-spatial
			// column — does not match the PG table: an emulated MariaDB
			// system-versioned table (ROW START / ROW END included) or
			// refused generated columns created plain, whose values are
			// copied (translate.PGTable.CopyColumns).
			if pgTbl != nil && len(pgTbl.CopyColumns) > 0 {
				payload["columns"] = append([]string{}, pgTbl.CopyColumns...)
			}
			id := addStep("copy_table", target, 100, payload, ddlID)
			// Rows estimated from information_schema; actual count computed by the worker.
			p.Steps[len(p.Steps)-1].RowsTotal = tbl.Rows
			copyIDs[target] = id
			copySchemas[target] = tgtSchema
		}
		// MariaDB system-versioned tables emulated by the translator: the
		// closed row versions (`FOR SYSTEM_TIME ALL`, ROW END in the past)
		// go to the PG history table. Same DAG position as a table copy,
		// so create_fk — which installs the versioning triggers — waits
		// for it.
		for _, tbl := range pg.Plan.Tables {
			sv := tbl.SystemVersioning
			if sv == nil || sv.HistoryTable == "" {
				continue
			}
			id := addStep("copy_table", sv.HistoryTable, 100, map[string]any{
				"schema":         source.Database,
				"table":          tbl.Name,
				"target_schema":  targetSchema,
				"target_table":   sv.HistoryTable,
				"source_variant": copySourceVariantSystemTimeHistory,
				"row_end_col":    sv.RowEnd,
				// Every history-table column, generated ones included:
				// the history table stores their archived values.
				"columns": append([]string{}, sv.HistoryCopyColumns...),
			}, ddlID)
			copyIDs[sv.HistoryTable] = id
		}
		// SQL Server system-versioned tables emulated by the translator:
		// the source keeps the closed versions in a real history table
		// (left out of the inspected tables), copied as is into the PG
		// history table. Same DAG position as a table copy, so create_fk
		// — which installs the versioning triggers — waits for it.
		for _, tbl := range pg.Plan.Tables {
			tv := tbl.TSQLTemporal
			if tv == nil || !tv.CopyHistory {
				continue
			}
			target := tv.HistorySourceSchema + "." + tv.HistorySourceTable
			histPayload := map[string]any{
				"schema":        tv.HistorySourceSchema,
				"table":         tv.HistorySourceTable,
				"target_schema": tv.HistorySchema,
				"target_table":  tv.HistoryTable,
			}
			// The history table's explicit source column list: every
			// column of the current table, rowversion / spatial ones
			// included, which the copier's catalog default leaves out
			// while the PG history table declares them.
			if h := pgTableNamed(pg, tv.HistorySchema, tv.HistoryTable); h != nil && len(h.CopyColumns) > 0 {
				histPayload["columns"] = append([]string{}, h.CopyColumns...)
			}
			id := addStep("copy_table", target, 100, histPayload, ddlID)
			copyIDs[target] = id
			copySchemas[target] = tv.HistorySchema
		}
	}

	// One create_index step per table — depends on copy_table of the same
	// table. Skipped under SkipData (the existing indexes carry over).
	indexIDs := []uuid.UUID{}
	if !opts.SkipData {
		for tname, copyID := range copyIDs {
			idxSchema := targetSchema
			if s, ok := copySchemas[tname]; ok {
				idxSchema = s
			}
			id := addStep("create_index", tname, 200, map[string]any{
				"table":         tname,
				"target_schema": idxSchema,
			}, copyID)
			indexIDs = append(indexIDs, id)
		}
	}

	// Single create_fk step — depends on every create_index normally, or
	// directly on create_ddl when SkipData is set (no per-table indexes).
	fkDeps := indexIDs
	if opts.SkipData {
		fkDeps = []uuid.UUID{ddlID}
	}
	fkID := addStep("create_fk", "", 210, map[string]any{
		"script": pg.DDLPostCopy,
	}, fkDeps...)

	// Views first — they may be referenced by triggers (INSTEAD OF on a view)
	// or by other routines, so the trigger/routine dependency wiring below
	// can read the view IDs. With preserved source schemas (SQL Server)
	// views and routines are keyed and targeted schema-qualified (two
	// schemas may hold the same name) and each step targets the schema
	// its object lives in.
	objKey := func(schema, name string) string {
		if opts.PreserveSourceSchemas {
			return schema + "." + name
		}
		return name
	}
	objSchema := func(schema string) string {
		if opts.PreserveSourceSchemas && schema != "" {
			return schema
		}
		return targetSchema
	}
	viewIDs := make(map[string]uuid.UUID, len(pg.Plan.Views))
	viewNames := make(map[string]string, len(pg.Plan.Views))
	for _, v := range pg.Plan.Views {
		key := objKey(v.Schema, v.Name)
		id := addStep("create_routine", "view:"+key, 220, map[string]any{
			"name":          v.Name,
			"kind":          "view",
			"ddl":           v.DDL,
			"schema":        v.Schema,
			"target_schema": objSchema(v.Schema),
		}, fkID)
		viewIDs[key] = id
		viewNames[key] = v.Name
	}
	// Routines (triggers, procedures, functions). Each step carries the
	// target schema so hCreateRoutine can set search_path and resolve
	// unqualified identifiers in the MySQL-born body. Triggers that
	// reference a view (INSTEAD OF on a view, or bodies that touch a view)
	// must wait for the view to be created — otherwise the CREATE TRIGGER
	// fails with "relation does not exist".
	// fnSteps keeps the function steps and the views each one waits for
	// (view → function ordering below).
	type fnStep struct {
		id    uuid.UUID
		name  string
		views map[uuid.UUID]bool
	}
	var fnSteps []fnStep
	// fnIDs maps a function's "schema.name" to its step (deferred CHECKs).
	fnIDs := map[string]uuid.UUID{}
	for _, r := range pg.Plan.Routines {
		deps := []uuid.UUID{fkID}
		for vkey, vID := range viewIDs {
			if referencesIdent(r.DDL, viewNames[vkey]) {
				deps = append(deps, vID)
			}
		}
		id := addStep("create_routine", r.Kind+":"+objKey(r.Schema, r.Name), 220, map[string]any{
			"name":          r.Name,
			"kind":          r.Kind,
			"ddl":           r.DDL,
			"schema":        r.Schema,
			"target_schema": objSchema(r.Schema),
		}, deps...)
		if r.Kind == "function" {
			fnIDs[r.Schema+"."+r.Name] = id
			fs := fnStep{id: id, name: r.Name, views: map[uuid.UUID]bool{}}
			for _, d := range deps {
				fs.views[d] = true
			}
			fnSteps = append(fnSteps, fs)
		}
	}
	// Views can reference other views (e.g. the employees sample's
	// current_dept_emp joins dept_emp_latest_date). Wire view→view deps
	// so creation order is deterministic instead of relying on job
	// retries. A view translated from a typed body (MySQL / MariaDB)
	// carries References — the relations its SELECT reads, collected
	// from the AST — and is matched against the other view names by
	// set lookup. Views without References (Oracle, DB2, bodies the
	// parser could not type) fall back to the token walk of
	// referencesIdent over the DDL + source body.
	for i := range p.Steps {
		s := &p.Steps[i]
		if s.Kind != "create_routine" || !strings.HasPrefix(s.Target, "view:") {
			continue
		}
		vkey := strings.TrimPrefix(s.Target, "view:")
		var body string
		var refs []string
		for _, v := range pg.Plan.Views {
			if objKey(v.Schema, v.Name) == vkey {
				body = v.DDL + "\n" + v.SelectBody
				refs = v.References
				break
			}
		}
		for other, otherID := range viewIDs {
			if other == vkey {
				continue
			}
			var dep bool
			if refs != nil {
				dep = referencesName(refs, viewNames[other])
			} else {
				dep = referencesIdent(body, viewNames[other])
			}
			if dep {
				s.DependsOn = append(s.DependsOn, otherID)
			}
		}
		// SQL Server views read table-valued functions (`FROM
		// dbo.fn(…)`, `CROSS APPLY dbo.fn(…)`) and call scalar ones,
		// and CREATE VIEW checks that they exist: the view waits for
		// the function — unless the function itself waits for the view
		// (a cycle the job retries would not resolve either way). Kept
		// to preserved-schema plans so the other dialects' step graph is
		// unchanged.
		if opts.PreserveSourceSchemas {
			for _, fs := range fnSteps {
				if !fs.views[s.ID] && referencesIdent(body, fs.name) {
					s.DependsOn = append(s.DependsOn, fs.id)
				}
			}
		}
	}
	// Table CHECKs calling a user function (SQL Server): added by ALTER
	// TABLE once the functions they call exist. One step each, so a
	// function that fails to be created holds back its own CHECKs only.
	for _, dc := range pg.Plan.DeferredChecks {
		deps := []uuid.UUID{fkID}
		for _, f := range dc.Functions {
			if id, ok := fnIDs[f]; ok {
				deps = append(deps, id)
			}
		}
		target := "check:" + dc.Schema + "." + dc.Table
		if dc.Name != "" {
			target += "." + dc.Name
		}
		addStep("create_ddl", target, 230, map[string]any{"script": dc.DDL}, deps...)
	}
	// Events become a no-op here but land in warnings/explanations.

	// validate — depends on everything.
	depAll := make([]uuid.UUID, 0, len(p.Steps))
	for _, s := range p.Steps {
		depAll = append(depAll, s.ID)
	}
	validate := map[string]any{
		"tables":         tableNames(source.Tables),
		"history_tables": historyValidations(pg),
		"source_schema":  source.Database,
		"target_schema":  targetSchema,
	}
	if checks := tableChecks(source, pg); checks != nil {
		// SQL Server: every table has its own source and target schema,
		// which the single source_schema / target_schema pair cannot
		// express. table_checks lists them; tables stays empty so a
		// worker that only reads it does not count <database>.<table>.
		validate["tables"] = []string{}
		validate["table_checks"] = checks
	}
	addStep("validate", "", 300, validate, depAll...)

	assignLevels(p.Steps)
	return p
}

// assignLevels computes each step's topological level in place.
// A step with no deps is level 0; otherwise 1 + max(level of deps).
func assignLevels(steps []Step) {
	byID := make(map[uuid.UUID]int, len(steps))
	for i, s := range steps {
		byID[s.ID] = i
	}
	var resolve func(i int) int
	resolve = func(i int) int {
		s := &steps[i]
		if len(s.DependsOn) == 0 {
			s.Level = 0
			return 0
		}
		if s.Level > 0 {
			return s.Level
		}
		max := -1
		for _, d := range s.DependsOn {
			idx, ok := byID[d]
			if !ok {
				continue
			}
			if pl := resolve(idx); pl > max {
				max = pl
			}
		}
		s.Level = max + 1
		return s.Level
	}
	for i := range steps {
		resolve(i)
	}
}

// translatedTable returns the translated table of the inspected table
// snap, or nil. A MySQL/MariaDB (Oracle, DB2) table is matched by exact
// name: the translator names it after its SHOW CREATE TABLE, like the
// inspector's snapshot, and two tables may differ only by case on a
// case-sensitive source (lower_case_table_names=0). A SQL Server
// snapshot (Schema set) is matched against the source schema and name
// the translator recorded (PGTable.SourceSchema / SourceName), exactly:
// the inspector synthesizes the DDL from the same sys.* names, and in a
// case-sensitive database [Orders] and [orders] are two tables of which
// only the one the translator created (the other is a reported fold
// collision) has a PGTable — a case-insensitive fallback would map the
// dropped one onto the survivor and copy both into one PG table.
func translatedTable(pg *translate.Result, snap inspect.ObjectSnapshot) *translate.PGTable {
	if pg == nil {
		return nil
	}
	for i := range pg.Plan.Tables {
		t := &pg.Plan.Tables[i]
		if snap.Schema != "" {
			if t.SourceName == snap.Name && t.SourceSchema == snap.Schema {
				return t
			}
			continue
		}
		if t.Name == snap.Name {
			return t
		}
	}
	return nil
}

// pgTableNamed returns the PG table schema.name of the plan, or nil.
func pgTableNamed(pg *translate.Result, schema, name string) *translate.PGTable {
	if pg == nil {
		return nil
	}
	for i := range pg.Plan.Tables {
		if t := &pg.Plan.Tables[i]; t.Schema == schema && t.Name == name {
			return t
		}
	}
	return nil
}

// ValidateTableCheck is one entry of the validate step's table_checks
// payload (SQL Server): a copied table with its own source schema (the
// T-SQL schema, the source pool being opened on the database) and target
// schema / name (the PG ones the translator mapped).
type ValidateTableCheck struct {
	SourceSchema string `json:"source_schema"`
	SourceTable  string `json:"source_table"`
	TargetSchema string `json:"target_schema"`
	TargetTable  string `json:"target_table"`
}

// tableChecks returns the table_checks of the validate step: one per
// inspected table with a T-SQL schema whose translated table is known,
// in inspection order; nil when no snapshot carries a schema (every
// dialect but SQL Server).
func tableChecks(source *inspect.SourceSchema, pg *translate.Result) []ValidateTableCheck {
	var out []ValidateTableCheck
	for _, snap := range source.Tables {
		if snap.Schema == "" {
			continue
		}
		pgTbl := translatedTable(pg, snap)
		if pgTbl == nil {
			continue
		}
		out = append(out, ValidateTableCheck{
			SourceSchema: snap.Schema, SourceTable: snap.Name,
			TargetSchema: pgTbl.Schema, TargetTable: pgTbl.Name,
		})
	}
	// The history tables of emulated SQL Server system-versioned tables
	// are copied too (see Build): their counts are checked the same way.
	for _, tbl := range pg.Plan.Tables {
		if tv := tbl.TSQLTemporal; tv != nil && tv.CopyHistory {
			out = append(out, ValidateTableCheck{
				SourceSchema: tv.HistorySourceSchema, SourceTable: tv.HistorySourceTable,
				TargetSchema: tv.HistorySchema, TargetTable: tv.HistoryTable,
			})
		}
	}
	return out
}

// referencesName reports whether refs (the relation names a typed view
// body reads, see translate.PGView.References) contains name. Names are
// single identifiers, compared case-insensitively.
func referencesName(refs []string, name string) bool {
	for _, r := range refs {
		if strings.EqualFold(r, name) {
			return true
		}
	}
	return false
}

// referencesIdent reports whether body contains ident as a standalone SQL
// identifier token (case-insensitive). Used to detect view→view and
// routine→view references in PG-emitted DDL.
//
// The body is walked with the Oracle lexer, whose lexical rules match the
// PG DDL squishy emits ("quoted idents", 'strings', -- and /* */
// comments). A match is an IDENT, QUOTED_IDENT or KEYWORD token (an
// identifier that happens to be an Oracle keyword, e.g. a view named
// `level`, lexes as KEYWORD) whose literal equals ident
// case-insensitively. Consequently a name that only appears inside a
// string literal or a comment is NOT a reference, and a name that is
// merely a prefix of a longer identifier (dept_emp vs
// dept_emp_latest_date) never matches. Runes the lexer does not know
// (e.g. the `$` of a `$body$` dollar-quote) come out as single-rune error
// tokens, so the walk always advances and terminates.
func referencesIdent(body, ident string) bool {
	if body == "" || ident == "" {
		return false
	}
	l := oracle.NewLexer(body)
	for {
		t := l.Next()
		switch t.Kind {
		case oracle.TOK_EOF:
			return false
		case oracle.TOK_IDENT, oracle.TOK_QUOTED_IDENT, oracle.TOK_KEYWORD:
			if strings.EqualFold(t.Lit, ident) {
				return true
			}
		}
	}
}

// ValidateHistoryTable is one entry of the validate step's
// history_tables payload: an emulated MariaDB system-versioned table
// whose closed versions were copied into TargetTable. The worker counts
// the source through the same `FOR SYSTEM_TIME ALL` history read as the
// copy (row_end_col in the past) and compares it with TargetTable.
type ValidateHistoryTable struct {
	SourceTable string `json:"source_table"`
	TargetTable string `json:"target_table"`
	RowEndCol   string `json:"row_end_col"`
}

// historyValidations lists the history tables of pg's emulated
// system-versioned tables, in plan order.
func historyValidations(pg *translate.Result) []ValidateHistoryTable {
	out := []ValidateHistoryTable{}
	if pg == nil {
		return out
	}
	for _, tbl := range pg.Plan.Tables {
		sv := tbl.SystemVersioning
		if sv == nil || sv.HistoryTable == "" {
			continue
		}
		out = append(out, ValidateHistoryTable{
			SourceTable: tbl.Name, TargetTable: sv.HistoryTable, RowEndCol: sv.RowEnd,
		})
	}
	return out
}

func tableNames(ts []inspect.ObjectSnapshot) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

// Summary returns a one-line tally for logs.
func (p *Plan) Summary() string {
	counts := map[string]int{}
	for _, s := range p.Steps {
		counts[s.Kind]++
	}
	return fmt.Sprintf("plan: %d steps (%v)", len(p.Steps), counts)
}

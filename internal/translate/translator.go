package translate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gitlab.com/dalibo/squishy/internal/dialects"
	pgast "gitlab.com/dalibo/squishy/internal/dialects/postgres"
	"gitlab.com/dalibo/squishy/internal/sqlparse/ast"
)

// Options tunes the translator.
type Options struct {
	TargetSchema string // PG schema to materialize everything into (default "public")

	// SourceKind identifies the source dialect so the type mapper can pick the
	// right rule set. Empty defaults to MySQL (historical behavior).
	SourceKind dialects.Kind

	// TargetExtensions lists extensions installed on the target PG at plan
	// time. The translator uses this to decide whether it can emit native
	// types/calls (geometry, cron.schedule) or must fall back to placeholders
	// plus a blocking prerequisite telling the user to install the extension.
	//
	// Typical members: "postgis", "pg_cron", "pgcrypto", "citext", "vector".
	TargetExtensions []string

	// MariaDBRowEndMax is the value a MariaDB source stores in the ROW
	// END column of current rows of a system-versioned table — the
	// server's TIMESTAMP maximum, as UTC wall-clock text (e.g.
	// "2106-02-07 06:28:15.999999"), probed by the inspector
	// (inspect.SourceSchema.RowEndMax). The system-versioning emulation
	// stamps the same value on rows written in PostgreSQL; when it is
	// unknown the emulation is not attempted (warning + blocking
	// prerequisite instead).
	MariaDBRowEndMax string

	// ParseError is the error the source dialect's Parse returned with
	// the statements, nil when the source DDL parsed cleanly. Parser
	// error recovery can hand back a statement whose expressions were cut
	// short (e.g. MariaDB's `concat(v,'x') regexp 'ax'` parsed as
	// `concat(v,'x')`, or `binary concat(v,'x')` parsed as "binary"), so
	// every MySQL/MariaDB generated column is refused (blocking
	// prerequisite) while it is set.
	ParseError error

	// GeneratedOverrides are the user-provided PostgreSQL generation
	// expressions of MySQL/MariaDB generated columns, persisted on the
	// migration (squishy.migrations.generated_overrides). A column with
	// an override is emitted `GENERATED ALWAYS AS (<expression>) STORED`
	// verbatim — no translation, no refusal, an info explanation — and
	// an override that matches no source generated column is reported
	// (table.generated_override_unused). See mysql_generated_override.go.
	GeneratedOverrides []GeneratedOverride

	// PreserveSourceSchemas keeps each object in a PG schema derived
	// from its own source schema instead of materialising everything in
	// TargetSchema (SQL Server, where one database spans several
	// schemas: AdventureWorks' Person, Sales, …). The PG schema of
	// source schema s is SchemaPrefix + lower(s), "dbo" for an
	// unqualified object (translator.schemaFor). The DDL creates every
	// such schema and puts them all on the search_path.
	PreserveSourceSchemas bool
	// SchemaPrefix prefixes every preserved schema name: "" when the
	// migration has a database of its own (dedicated_db: dbo stays dbo),
	// "<database>_" when it shares the target database with others
	// (dedicated_schema: squishy_sample_dbo, squishy_sample_sales).
	SchemaPrefix string
}

// hasExt reports whether opt.TargetExtensions contains ext (case-insensitive).
func (o Options) hasExt(ext string) bool {
	for _, e := range o.TargetExtensions {
		if strings.EqualFold(e, ext) {
			return true
		}
	}
	return false
}

// Result is what Translate returns: a SchemaPlan ready for persistence and
// emission to the wizard, plus DDL strings split into pre-copy and post-copy
// scripts (post-copy holds indexes + FKs, created after the bulk data load).
type Result struct {
	Plan          SchemaPlan     `json:"plan"`
	DDLScript     string         `json:"ddl_script"`
	DDLPostCopy   string         `json:"ddl_post_script"`
	Explanations  []Explanation  `json:"explanations"`
	Warnings      []Warning      `json:"warnings"`
	TypeMappings  []TypeMapping  `json:"type_mappings"`
	Prerequisites []Prerequisite `json:"prerequisites"`
}

// Translate walks a list of MySQL AST statements and produces the PG migration
// artifacts. It never fails: errors are collected as Warnings so the wizard can
// surface them while still allowing the user to proceed with a best-effort
// migration plan.
func Translate(stmts []ast.Stmt, opt Options) *Result {
	if opt.TargetSchema == "" {
		opt.TargetSchema = "public"
	}
	t := &translator{opt: opt, res: &Result{}}
	t.res.Plan.PostActions = []string{}
	t.res.Plan.TargetExtensions = append([]string(nil), opt.TargetExtensions...)
	if dialects.IsSQLServer(opt.SourceKind) {
		// SQL Server has its own statement loop (translateTSQLScript):
		// the T-SQL object shapes (schemas, IDENTITY, computed columns,
		// statement-level triggers, table-valued functions) share the
		// plan structures and the DDL builder with the other dialects,
		// but none of their per-statement code paths.
		t.translateTSQLScript(stmts)
		t.harmonizeFKTypes()
		t.computeCopyColumns()
		t.buildDDL()
		t.buildPrerequisites()
		return t.res
	}
	// Pre-pass: register every CREATE TYPE the dump contains so that table
	// columns referencing those types (CUSTOMERS.cust_address →
	// CUST_ADDRESS_TYP) resolve to the migrated PG composite/array even if
	// the table appears earlier in the input than the type. The httpapi
	// concatenates Tables before Events, so without this pre-pass column
	// resolution always saw an empty userTypes registry.
	t.preRegisterUserTypes(stmts)
	t.preCollectPackageVars(stmts)
	t.preCollectTriggerTables(stmts)
	if dialects.IsMySQLFamily(opt.SourceKind) {
		t.mysqlSigs = collectMySQLRoutineSigs(stmts, opt.SourceKind, t.caps())
	}
	// emittedTypes tracks which CREATE TYPE we've already pushed into
	// Plan.PreActions during the dependency walk, so the main-loop
	// translateCreateType call doesn't double-emit. We pre-emit composite
	// types in topo order (a type that references another composite as an
	// attribute must be created after its dependency) — without this, a
	// dump that lists e.g. ACTIONS_T (which has a field of type ACTION_V →
	// ACTION_T[]) before ACTION_T would fail at apply time with
	// `type "mig.action_t[]" does not exist`.
	t.emittedTypes = map[string]bool{}
	t.emitTypesInTopoOrder(stmts)
	for _, s := range stmts {
		switch x := s.(type) {
		case *ast.CreateTable:
			t.translateTable(x)
		case *ast.CreateTableLike:
			t.translateTableLike(x)
		case *ast.CreateTableAs:
			t.translateTableAs(x)
		case *ast.DropObject:
			t.translateDropObject(x)
		case *ast.TruncateTable:
			t.translateTruncate(x)
		case *ast.RenameTable:
			t.translateRenameTable(x)
		case *ast.CreateView:
			t.translateView(x)
		case *ast.CreateTrigger:
			t.translateTrigger(x)
		case *ast.CreateProcedure:
			t.translateProcedure(x)
		case *ast.CreateFunction:
			t.translateFunction(x)
		case *ast.CreateEvent:
			t.translateEvent(x)
		case *ast.CreateSequence:
			t.translateSequence(x)
		case *ast.AlterSequence:
			t.translateAlterSequence(x)
		case *ast.AlterIndex:
			t.translateAlterIndex(x)
		case *ast.AlterTrigger:
			// Buffer the AlterTrigger; the actual emission runs after the
			// main loop so Plan.Routines is fully populated by every
			// CreateTrigger regardless of dump order. Without this, an
			// ALTER TRIGGER appearing before its matching CREATE in the
			// dump fell back to PreActions, which run BEFORE the CREATE
			// TABLE statements — and PG raised "relation does not exist".
			t.pendingAlterTriggers = append(t.pendingAlterTriggers, x)
		case *ast.AlterView:
			t.translateAlterView(x)
		case *ast.AlterType:
			t.translateAlterType(x)
		case *ast.AlterRoutine:
			t.translateAlterRoutine(x)
		case *ast.CreateType:
			t.translateCreateType(x)
		case *ast.CreateTypeBody:
			t.translateCreateTypeBody(x)
		case *ast.NoopStmt:
			t.translateNoop(x)
		case *ast.CreateIndex:
			t.translateCreateIndex(x)
		case *ast.AlterTable:
			// DBMS_METADATA emits the PK/UQ for non-IOT tables as a separate
			// `ALTER TABLE … ADD CONSTRAINT … PRIMARY KEY (...) USING INDEX …`
			// statement following the CREATE TABLE. Merge those into the
			// already-collected PGTable so that the PG CREATE TABLE carries
			// the PK and downstream FKs find a unique constraint to match.
			t.translateAlterTable(x)
		}
	}
	// Drain the pending AlterTrigger buffer now that every CreateTrigger
	// has populated Plan.Routines and triggerTable.
	for _, at := range t.pendingAlterTriggers {
		t.translateAlterTrigger(at)
	}
	t.harmonizeFKTypes()
	t.resolveMySQLGeneratedConcat()
	t.computeCopyColumns()
	t.emitSystemVersioning()
	t.buildDDL()
	t.buildPrerequisites()
	return t.res
}

// harmonizeFKTypes aligns the PG type of FK source columns with their
// referenced PK column type. Oracle lets a NUMBER (arbitrary precision) FK
// reference a NUMBER(p,0) PK because Oracle promotes both to the same
// internal type, but in PostgreSQL NUMERIC and INTEGER are distinct types
// and `cannot be implemented` for an FK. We rewrite the FK column type to
// match the referenced column type so the post-copy ADD FK succeeds.
//
// We only adjust the FK source column. The referenced column drives the type
// because it is the PK / UQ side that owns the constraint's semantics.
func (t *translator) harmonizeFKTypes() {
	tableByName := make(map[string]*PGTable, len(t.res.Plan.Tables))
	for i := range t.res.Plan.Tables {
		tbl := &t.res.Plan.Tables[i]
		tableByName[t.tableKey(tbl.Schema, tbl.Name)] = tbl
	}
	for _, fk := range t.res.Plan.ForeignKeys {
		srcTbl := tableByName[t.tableKey(fk.Schema, fk.Table)]
		refTbl := tableByName[t.tableKey(fk.RefSchema, fk.RefTable)]
		if srcTbl == nil || refTbl == nil {
			continue
		}
		if len(fk.Columns) != len(fk.RefColumns) {
			continue
		}
		for i, srcCol := range fk.Columns {
			refColName := fk.RefColumns[i]
			srcIdx := columnIndex(srcTbl.Columns, srcCol)
			refIdx := columnIndex(refTbl.Columns, refColName)
			if srcIdx < 0 || refIdx < 0 {
				continue
			}
			if srcTbl.Columns[srcIdx].Type == refTbl.Columns[refIdx].Type {
				continue
			}
			old := srcTbl.Columns[srcIdx].Type
			srcTbl.Columns[srcIdx].Type = refTbl.Columns[refIdx].Type
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: srcTbl.Name + "." + srcCol,
				Source: old,
				Target: refTbl.Columns[refIdx].Type,
				Reason: fmt.Sprintf("FK column %s.%s narrowed/widened from %s to %s to match %s.%s (PG requires identical types across an FK)",
					srcTbl.Name, srcCol, old, refTbl.Columns[refIdx].Type, refTbl.Name, refColName),
				Level: "info",
			})
		}
	}
}

// tableKey is the lookup key of a PG table among the plan's tables: the
// lower-cased name, schema-qualified when the plan spans several schemas
// (Options.PreserveSourceSchemas). The single-schema dialects keep their
// historical name-only matching.
func (t *translator) tableKey(schema, name string) string {
	if t.opt.PreserveSourceSchemas {
		return strings.ToLower(schema) + "." + strings.ToLower(name)
	}
	return strings.ToLower(name)
}

func columnIndex(cols []PGColumn, name string) int {
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

type translator struct {
	opt Options
	res *Result
	// mysqlSigs holds the PG parameter types of the MySQL / MariaDB
	// routines of the dump (see mysql_call_casts.go); nil otherwise.
	mysqlSigs *mysqlRoutineSigs
	// triggerTable maps a normalised (lowercase, unschema'd) trigger name
	// to the table it was created on. Populated by translateTrigger so
	// translateAlterTrigger can resolve `ALTER TRIGGER name ENABLE/DISABLE/
	// RENAME` into PG's table-aware form (`ALTER TABLE tbl ENABLE TRIGGER
	// name` / `ALTER TRIGGER name ON tbl RENAME TO …`).
	triggerTable map[string]string
	// userTypes records every CREATE TYPE this translation emits, keyed by
	// the source-side bare type name in lowercase. Populated by
	// translateCreateType; consulted via caps() so the type mapper can swap
	// column references like `OE.CUST_ADDRESS_TYP` for the migrated PG
	// composite or array form.
	userTypes map[string]UserTypeRef
	// objectAttrs caches the parser's CreateType.Attributes per Oracle type
	// name (lowercased, schema-stripped). Lets translateCreateType resolve
	// `UNDER parent` subtypes by inheriting the parent's attribute list —
	// PG has no composite-type inheritance, so we inline the chain at
	// emit time.
	objectAttrs map[string]objectTypeInfo
	// emittedTypes is the set of CREATE TYPE source names already pushed
	// into Plan.PreActions, keyed via userTypeKey. Populated by
	// emitTypesInTopoOrder; consulted by translateCreateType to avoid
	// double-emitting once the main loop reaches the same statement.
	emittedTypes map[string]bool
	// packageVars maps a lowercased Oracle package name to its declared
	// session-scoped variables. Populated by preCollectPackageVars before
	// any routine body is translated; consulted from TranslateRoutineBody
	// (via t.translateRoutineBody) so `<pkg>.<var>` references in
	// procedures, functions, triggers, views, and type bodies are
	// rewritten to `current_setting('squishy.<pkg>.<var>', true)::<type>`
	// (read) or `PERFORM set_config(...)` (write).
	packageVars map[string][]packageVar
	// usedAdminpack is set when any routine body's rewrite emitted a
	// `pg_file_write(...)` call (translated from Oracle UTL_FILE.PUT_LINE
	// / PUT / PUTF / NEW_LINE). Drives a blocking prerequisite that
	// instructs the operator to install the `adminpack` extension on the
	// target database before applying the routines, since pg_file_write
	// lives there.
	usedAdminpack bool
	// pendingAlterTriggers buffers every AlterTrigger encountered during
	// the main loop. They're drained AFTER the loop so the routine
	// lookup sees a fully populated Plan.Routines, regardless of the
	// dump's CREATE/ALTER ordering.
	pendingAlterTriggers []*ast.AlterTrigger
	// pendingGenConcat buffers the MySQL/MariaDB generated columns (CONCAT
	// rewrite / text-conversion refusal). They are resolved after
	// harmonizeFKTypes, against the final PG column types
	// (resolveMySQLGeneratedConcat).
	pendingGenConcat []mysqlGenPending
	// sysverDropped maps a lower-cased table name to the lower-cased
	// system-versioning period columns translateTable dropped from it
	// (non-emulated MariaDB system-versioned tables), so a later
	// ALTER TABLE ADD PRIMARY KEY / UNIQUE leaves them out too.
	sysverDropped map[string]map[string]bool
	// sequenceNames lists the name of every CREATE SEQUENCE the
	// translation emits (translateSequence). A PostgreSQL sequence is a
	// relation, so emitSystemVersioning keeps the history-table names it
	// derives clear of them.
	sequenceNames []string
	// spatialCols maps a Plan.Tables index to the lower-cased names of
	// its spatial source columns (*ast.SpatialType), which the data
	// copier cannot transfer: computeCopyColumns leaves them out of an
	// explicit copy list.
	spatialCols map[int]map[string]bool

	// tsql is the SQL Server state (translateTSQLScript); nil for the
	// other dialects.
	tsql *tsqlState
	// sourceObjects is the set of objects the SQL Server script
	// creates (sourceObjectKey), read by HookRun.ResolveRelation.
	sourceObjects map[string]bool
}

// markSpatialColumn records a spatial source column of the table at
// Plan.Tables index tableIdx.
func (t *translator) markSpatialColumn(tableIdx int, col string) {
	if t.spatialCols == nil {
		t.spatialCols = map[int]map[string]bool{}
	}
	if t.spatialCols[tableIdx] == nil {
		t.spatialCols[tableIdx] = map[string]bool{}
	}
	t.spatialCols[tableIdx][strings.ToLower(col)] = true
}

// computeCopyColumns sets PGTable.CopyColumns on every table whose
// current-table copy cannot use the source catalog's default column list
// (every non-generated, non-spatial column): an emulated system-versioned
// table (its ROW START / ROW END are GENERATED in the catalog) and a
// table with refused generated columns created plain (CopiedGenerated).
// The list is every translated column without a PG generation expression,
// spatial source columns excluded, in source order. Other tables keep a
// nil list. It runs after resolveMySQLGeneratedConcat (which turns the
// refused generated columns plain) and before emitSystemVersioning (which
// appends the history tables, copied through HistoryCopyColumns).
func (t *translator) computeCopyColumns() {
	if dialects.IsSQLServer(t.opt.SourceKind) {
		t.computeTSQLCopyColumns()
		return
	}
	for i := range t.res.Plan.Tables {
		tbl := &t.res.Plan.Tables[i]
		if tbl.SystemVersioning == nil && len(tbl.CopiedGenerated) == 0 {
			continue
		}
		spatial := t.spatialCols[i]
		cols := make([]string, 0, len(tbl.Columns))
		for _, c := range tbl.Columns {
			if c.Generated != nil || spatial[strings.ToLower(c.Name)] {
				continue
			}
			cols = append(cols, c.Name)
		}
		tbl.CopyColumns = cols
	}
}

type objectTypeInfo struct {
	ParentType string
	Attributes []ast.ColumnDef
}

// skippedTriggerMarker is stored as the "table" entry in triggerTable
// when translateTrigger decides to drop a CREATE TRIGGER (XDB-internal,
// nested-table INSTEAD OF, owning relation absent from the plan).
// translateAlterTrigger reads this back to convert the matching `ALTER
// TRIGGER name ENABLE` (emitted by DBMS_METADATA as a separate
// statement) into an info-level explanation rather than a blocking
// "resolve the table" prereq.
const skippedTriggerMarker = "__skipped__"

// rememberTrigger records the (trigger → table) association so a later
// ALTER TRIGGER in the same dump can be re-emitted with the table name PG
// requires. Idempotent — last write wins, which matches Oracle's "the most
// recent CREATE OR REPLACE TRIGGER" semantics.
func (t *translator) rememberTrigger(trigger, table string) {
	if t.triggerTable == nil {
		t.triggerTable = make(map[string]string)
	}
	t.triggerTable[strings.ToLower(trigger)] = table
}

// preCollectTriggerTables walks the entire statement list and seeds the
// trigger→table map from every CreateTrigger before the main translation
// loop. DBMS_METADATA dumps occasionally emit `ALTER TRIGGER name ENABLE`
// alongside (or before) the matching CREATE TRIGGER; without this pass
// the ALTER would be processed first, find an empty registry, and surface
// a blocking "Résoudre la table" prerequisite for what is in fact a
// resolvable construct.
//
// We populate the map with the trigger's table name in PG-friendly form
// (normalised through the Oracle ident folding when applicable). The
// main-loop translateTrigger still calls rememberTrigger to overwrite
// the entry with the final emitted name, so this pre-pass is a
// lower-priority seed.
func (t *translator) preCollectTriggerTables(stmts []ast.Stmt) {
	for _, s := range stmts {
		ct, ok := s.(*ast.CreateTrigger)
		if !ok {
			continue
		}
		tbl := ct.Table.Name
		if dialects.IsOracle(t.opt.SourceKind) {
			tbl = normalizeOracleIdent(tbl)
		}
		if tbl == "" {
			continue
		}
		name := ct.Name
		if dialects.IsOracle(t.opt.SourceKind) {
			name = normalizeOracleIdent(name)
		}
		t.rememberTrigger(name, tbl)
	}
}

// caps snapshots the translator's capability flags derived from
// opt.TargetExtensions — used by MapType and event translation to decide
// between native PG types/calls and placeholders + blocking prereqs.
func (t *translator) caps() Caps {
	return Caps{
		HasPostGIS:  t.opt.hasExt("postgis"),
		HasPgCron:   t.opt.hasExt("pg_cron"),
		HasPgVector: t.opt.hasExt("vector") || t.opt.hasExt("pgvector"),
		UserTypes:   t.userTypes,
	}
}

// preRegisterUserTypes walks the entire statement list and seeds the
// userTypes registry from every CREATE TYPE found, before the main
// per-statement translation loop runs. The httpapi concatenates source
// snapshots Tables→Views→Triggers→Procedures→Functions→Events, so types
// (which live under Events) would otherwise be processed AFTER the tables
// that reference them — leaving the column-type resolver with an empty
// registry and forcing every user-typed column to fall back to TEXT.
//
// Only the registry is populated here; the actual DDL emission still
// happens during the main pass when we hit the CreateType statement.
func (t *translator) preRegisterUserTypes(stmts []ast.Stmt) {
	// First sweep: stash every OBJECT type's attribute list so the second
	// sweep (and translateCreateType) can resolve `UNDER parent` chains by
	// inheriting parent attrs.
	for _, s := range stmts {
		ct, ok := s.(*ast.CreateType)
		if !ok {
			continue
		}
		if !strings.EqualFold(ct.Kind, "OBJECT") {
			continue
		}
		key := userTypeKey(ct.Name)
		if t.objectAttrs == nil {
			t.objectAttrs = make(map[string]objectTypeInfo)
		}
		t.objectAttrs[key] = objectTypeInfo{
			ParentType: ct.ParentType,
			Attributes: ct.Attributes,
		}
	}
	// Second sweep: register the migrated PG name (composite or array form)
	// so column-type resolution at table-translation time can swap the
	// reference. We call flattenObjectAttrs here so subtypes that *only*
	// inherit attrs (no own ones) still register as composites.
	for _, s := range stmts {
		ct, ok := s.(*ast.CreateType)
		if !ok {
			continue
		}
		schema := t.opt.TargetSchema
		if dialects.IsOracle(t.opt.SourceKind) {
			schema = normalizeOracleIdent(schema)
		}
		name := ct.Name
		if dialects.IsOracle(t.opt.SourceKind) {
			name = normalizeOracleIdent(name)
		}
		switch strings.ToUpper(ct.Kind) {
		case "OBJECT":
			if len(t.flattenObjectAttrs(ct)) > 0 {
				t.registerUserType(ct.Name, UserTypeRef{
					Kind:   "composite",
					Schema: schema,
					Name:   name,
				})
			}
		case "VARRAY", "TABLE":
			if elemPG, kind := t.renderCollectionElement(ct.ElementType); elemPG != "" {
				t.registerUserType(ct.Name, UserTypeRef{
					Kind:   kind,
					ElemPG: elemPG,
				})
			}
		}
	}
}

// emitTypesInTopoOrder walks every CREATE TYPE in the input and pushes the
// corresponding DDL into Plan.PreActions in dependency order: a composite is
// emitted only after every other composite it references through one of
// its attributes (directly, or via an array_composite VARRAY/TABLE OF). PG
// has no shell-composite-type forward declaration, so the apply-time
// `CREATE TYPE foo AS (bar foo_elem[])` would otherwise fail with `type
// foo_elem does not exist` whenever the dump's natural order wasn't
// already correct.
func (t *translator) emitTypesInTopoOrder(stmts []ast.Stmt) {
	type typeStmt struct {
		st *ast.CreateType
		// deps is the set of userTypeKey()-ed names this composite depends
		// on (other composites referenced as field types).
		deps map[string]bool
	}
	byKey := map[string]*typeStmt{}
	for _, s := range stmts {
		ct, ok := s.(*ast.CreateType)
		if !ok {
			continue
		}
		// Only OBJECT types emit DDL — VARRAY/TABLE OF are anonymous
		// arrays at use sites. Skip them in the topo walk.
		if !strings.EqualFold(ct.Kind, "OBJECT") {
			continue
		}
		k := userTypeKey(ct.Name)
		ts := &typeStmt{st: ct, deps: map[string]bool{}}
		// Parent of an UNDER subtype: depends on parent so we can inline
		// its attributes via flattenObjectAttrs (parent must be in
		// objectAttrs by now — preRegisterUserTypes runs first).
		if ct.ParentType != "" {
			ts.deps[userTypeKey(ct.ParentType)] = true
		}
		// Attribute types: any attr whose type is itself a registered
		// composite must be created first. We resolve via the type-mapper
		// using the in-progress userTypes registry; if the attr maps to
		// `"mig"."<name>"` (composite) or `"mig"."<name>"[]`
		// (array_composite), record the name as a dep.
		for _, attr := range t.flattenObjectAttrs(ct) {
			r := MapType(t.opt.SourceKind, attr.Type, attr.Name, t.caps())
			pg := r.PG
			pg = strings.TrimSuffix(pg, "[]")
			if dep, ok := compositeKeyFromPG(pg); ok && dep != k {
				ts.deps[dep] = true
			}
		}
		byKey[k] = ts
	}
	// Stable topo sort: visit each node, recursing into deps first.
	visited := map[string]bool{}
	var visit func(k string)
	visit = func(k string) {
		if visited[k] {
			return
		}
		ts, ok := byKey[k]
		if !ok {
			return
		}
		visited[k] = true
		// Stable order: walk deps in sorted name order so the emitted
		// DDL is deterministic across runs.
		var depKeys []string
		for d := range ts.deps {
			depKeys = append(depKeys, d)
		}
		sort.Strings(depKeys)
		for _, d := range depKeys {
			visit(d)
		}
		t.emitCompositeFor(ts.st)
	}
	// Walk in input order so independent types stay close to where they
	// appeared in the dump.
	for _, s := range stmts {
		ct, ok := s.(*ast.CreateType)
		if !ok || !strings.EqualFold(ct.Kind, "OBJECT") {
			continue
		}
		visit(userTypeKey(ct.Name))
	}
}

// emitCompositeFor pushes the CREATE TYPE … AS (...) DDL for a single
// OBJECT type into Plan.PreActions and marks the source type as emitted so
// the main-loop translateCreateType skips re-emission. Side-effects on
// res.Explanations / res.Prerequisites are deferred to translateCreateType
// so the per-type explanations land in the same order as the rest of the
// translation pipeline.
func (t *translator) emitCompositeFor(s *ast.CreateType) {
	key := userTypeKey(s.Name)
	if t.emittedTypes[key] {
		return
	}
	attrs := t.flattenObjectAttrs(s)
	if len(attrs) == 0 {
		return
	}
	schema := t.opt.TargetSchema
	if dialects.IsOracle(t.opt.SourceKind) {
		schema = normalizeOracleIdent(schema)
	}
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	qname := fmt.Sprintf("%s.%s", quoteIdent(schema), quoteIdent(name))
	parts := make([]string, 0, len(attrs))
	for _, attr := range attrs {
		attrName := attr.Name
		if dialects.IsOracle(t.opt.SourceKind) {
			attrName = normalizeOracleIdent(attrName)
		}
		typeRes := MapType(t.opt.SourceKind, attr.Type, attr.Name, t.caps())
		parts = append(parts, fmt.Sprintf("%s %s", quoteIdent(attrName), typeRes.PG))
	}
	ddl := fmt.Sprintf("CREATE TYPE %s AS (%s);", qname, strings.Join(parts, ", "))
	t.res.Plan.PreActions = append(t.res.Plan.PreActions, ddl)
	t.emittedTypes[key] = true
}

// compositeKeyFromPG extracts the bare composite-type name from a PG type
// expression of the form `"mig"."foo"` (or with a trailing `[]`, already
// stripped by the caller). Returns ok=false for scalar / non-composite
// expressions like `varchar(20)` or `numeric`.
func compositeKeyFromPG(pg string) (string, bool) {
	pg = strings.TrimSpace(pg)
	if pg == "" {
		return "", false
	}
	// Look for the last `"<schema>"."<name>"` shape — the composite ones we
	// emit always go through pgQualified() and quote both segments.
	if !strings.HasPrefix(pg, `"`) {
		return "", false
	}
	parts := strings.Split(strings.Trim(pg, `"`), `"."`)
	if len(parts) != 2 {
		return "", false
	}
	return strings.ToLower(strings.Trim(parts[1], `"`)), true
}

// userTypeKey normalises a (possibly schema-qualified, possibly quoted)
// Oracle type identifier to the lowercase bare name we use as registry key.
func userTypeKey(raw string) string {
	k := strings.Trim(raw, `"`)
	if i := strings.LastIndex(k, "."); i >= 0 {
		k = strings.Trim(k[i+1:], `"`)
	}
	return strings.ToLower(k)
}

// flattenObjectAttrs returns the attribute list for an OBJECT type with the
// `UNDER parent` chain inlined: parent attrs first, then own attrs. PG
// composite types have no inheritance — we materialise the full attribute
// list at emit time so a subtype is queryable without relying on a parent
// composite. Cycle-safe via a visited set (Oracle rejects cycles, but a
// malformed dump shouldn't loop us forever).
func (t *translator) flattenObjectAttrs(s *ast.CreateType) []ast.ColumnDef {
	if t.objectAttrs == nil {
		return append([]ast.ColumnDef(nil), s.Attributes...)
	}
	visited := map[string]bool{}
	var collect func(name string, own []ast.ColumnDef, parent string) []ast.ColumnDef
	collect = func(name string, own []ast.ColumnDef, parent string) []ast.ColumnDef {
		if name != "" {
			if visited[name] {
				return own
			}
			visited[name] = true
		}
		var attrs []ast.ColumnDef
		if parent != "" {
			pkey := userTypeKey(parent)
			if pinfo, ok := t.objectAttrs[pkey]; ok {
				attrs = collect(pkey, pinfo.Attributes, pinfo.ParentType)
			}
		}
		attrs = append(attrs, own...)
		return attrs
	}
	return collect(userTypeKey(s.Name), s.Attributes, s.ParentType)
}

// registerUserType records that a CREATE TYPE was emitted earlier in the
// migration so that subsequent column-type references (CUSTOMERS.cust_address
// → CUST_ADDRESS_TYP) resolve to the migrated PG name instead of falling
// back to TEXT + warning. Names are stored lowercase to match the
// case-insensitive Oracle lookup convention.
func (t *translator) registerUserType(srcName string, ref UserTypeRef) {
	if t.userTypes == nil {
		t.userTypes = make(map[string]UserTypeRef)
	}
	key := strings.ToLower(strings.Trim(srcName, `"`))
	if i := strings.LastIndex(key, "."); i >= 0 {
		key = strings.Trim(key[i+1:], `"`)
	}
	t.userTypes[key] = ref
}

// mysqlEveryToCron converts `EVERY N UNIT` to an approximate cron expression.
// pg_cron uses standard 5-field cron syntax. For units that don't map cleanly
// (EVERY 2 HOUR, EVERY 15 MINUTE) we emit a best-effort expression.
func mysqlEveryToCron(n int64, unit string) string {
	unit = strings.ToUpper(unit)
	if n <= 0 {
		n = 1
	}
	switch unit {
	case "MINUTE":
		if n == 1 {
			return "* * * * *"
		}
		return fmt.Sprintf("*/%d * * * *", n)
	case "HOUR":
		if n == 1 {
			return "0 * * * *"
		}
		return fmt.Sprintf("0 */%d * * *", n)
	case "DAY":
		if n == 1 {
			return "0 3 * * *"
		}
		return fmt.Sprintf("0 3 */%d * *", n)
	case "WEEK":
		return "0 3 * * 1"
	case "MONTH":
		if n == 1 {
			return "0 3 1 * *"
		}
		return fmt.Sprintf("0 3 1 */%d *", n)
	case "SECOND":
		// pg_cron supports seconds via a different syntax; fall back to every minute.
		return "* * * * *"
	}
	return "0 3 * * *"
}

// ---------------------------------------------------------------------------
// CREATE TABLE
// ---------------------------------------------------------------------------

func (t *translator) translateTable(s *ast.CreateTable) {
	if dialects.IsOracle(t.opt.SourceKind) {
		normalizeOracleTable(s)
	}
	tbl := PGTable{Schema: t.opt.TargetSchema, Name: s.Name, Comment: s.Options.Comment}

	// MariaDB `CREATE OR REPLACE TABLE` has no PG counterpart. Emit a
	// `DROP TABLE IF EXISTS … CASCADE` pre-action so dependent objects don't
	// fail the recreation.
	if s.OrReplace {
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("DROP TABLE IF EXISTS %s.%s CASCADE;",
				quoteIdent(t.opt.TargetSchema), quoteIdent(s.Name)))
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: s.Name,
			Source: "CREATE OR REPLACE TABLE",
			Target: "DROP TABLE IF EXISTS … CASCADE; CREATE TABLE …",
			Reason: "PostgreSQL has no OR REPLACE for tables; DROP IF EXISTS + CREATE preserves the source intent. CASCADE is needed because dependent FKs/views would otherwise block the DROP.",
			Level:  "info",
		})
	}

	// MariaDB SYSTEM VERSIONING period columns (`GENERATED ALWAYS AS ROW
	// START|END`) have no PG equivalent and are marked STORED GENERATED by the
	// source, which means the data copier (`internal/dataxfer`) filters them
	// out of the SELECT list. Keeping them in the PG DDL therefore yields
	// NOT-NULL violations on COPY. Drop them here, and exclude them from any
	// primary key that references them.
	//
	// Exception: a table whose SYSTEM_TIME period names two explicit ROW
	// START / ROW END columns is emulated (see mariadb_temporal.go): the
	// columns are kept, the copier transfers them, and a history table +
	// triggers reproduce the versioning. The forms that cannot be emulated
	// (implicit hidden columns, transaction-precise BIGINT UNSIGNED
	// columns, unknown source ROW END sentinel — see
	// mariadbSystemVersioning) keep the drop-and-warn path below.
	//
	// dropped is keyed by lower-cased column name (MySQL/MariaDB column
	// identifiers are case-insensitive).
	//
	// The implicit form (hidden row_start / row_end columns) is first
	// rewritten to the equivalent explicit declaration
	// (withImplicitSystemTime), so it is emulated the same way. When the
	// table cannot be emulated anyway (e.g. unknown ROW END sentinel), the
	// declared statement is kept: hidden columns the source never listed
	// are not reported as dropped.
	withPeriod, implicitSysver := withImplicitSystemTime(s)
	sv, notEmulated := mariadbSystemVersioning(withPeriod, t.opt.MariaDBRowEndMax)
	if sv != nil {
		s = withPeriod
		sv.Implicit = implicitSysver
	}
	dropped := map[string]bool{}
	for _, c := range s.Columns {
		if c.SystemVersioning && sv == nil {
			dropped[strings.ToLower(c.Name)] = true
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: s.Name + "." + c.Name,
				Source: "GENERATED ALWAYS AS ROW START|END (SYSTEM VERSIONING)",
				Target: "(dropped)",
				Reason: "MariaDB system-versioning period columns have no PG equivalent. Dropped from target; remove from any PK/index that references them.",
				Level:  "warn",
			})
		}
	}

	// PERIOD FOR (start_col, end_col) declarations that don't carry a
	// matching ROW START/END column (e.g. application-time periods, or a
	// SYSTEM_TIME period with explicit timestamp columns) — surface them too
	// so the user knows the temporal semantics aren't replicated.
	for _, pd := range s.Periods {
		kind := "PERIOD FOR " + pd.Name
		if strings.EqualFold(pd.Name, "SYSTEM_TIME") && sv != nil {
			// Emulated: explained once by the SYSTEM VERSIONING block below.
			continue
		}
		if strings.EqualFold(pd.Name, "SYSTEM_TIME") {
			// Folded into the system-versioning prereq below; just record
			// the column pair for traceability.
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: s.Name,
				Source: kind + " (" + pd.StartCol + ", " + pd.EndCol + ")",
				Target: "(dropped)",
				Reason: "PostgreSQL has no PERIOD FOR clause, and this table's system versioning is not emulated (see its table.system_versioning warning): the ROW START / ROW END columns " + pd.StartCol + " / " + pd.EndCol + " are dropped with it; rebuild row-versioning logic via triggers or the temporal_tables extension.",
				Level:  "warn",
			})
		} else {
			// Application-time period. At the schema level MariaDB's
			// PERIOD FOR <name> (s, e) is exactly two plain columns plus
			// an implicit table CHECK named after the period
			// (information_schema.CHECK_CONSTRAINTS lists it as
			// `CONSTRAINT <name> CHECK (s < e)`, and an INSERT with
			// s >= e fails with "CONSTRAINT `<name>` failed"). Replicate
			// that constraint as a named PG CHECK built from AST nodes.
			// The rest of the feature is DML syntax (UPDATE/DELETE …
			// FOR PORTION OF): a migrated routine using it fails to parse
			// and is reported on its own, application SQL is outside the
			// migrated schema — hence an info note. A key declared
			// `WITHOUT OVERLAPS` over the period is reported separately
			// (see the key handling below).
			t.periodCheck(&tbl, s.Name, pd)
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: s.Name,
				Source: kind + " (" + pd.StartCol + ", " + pd.EndCol + ")",
				Target: "CONSTRAINT " + pgQuote(pd.Name) + " CHECK (" + pgQuote(pd.StartCol) + " < " + pgQuote(pd.EndCol) + ")",
				Reason: "MariaDB application-time periods are two plain columns plus an implicit CHECK (start < end) named after the period; both are migrated. The period itself only adds DML syntax (UPDATE/DELETE … FOR PORTION OF " + pd.Name + "), which PostgreSQL does not have: application queries using it must be rewritten as explicit UPDATE/INSERT splits of the affected rows.",
				Level:  "info",
			})
		}
	}

	// `WITH SYSTEM VERSIONING` (MariaDB 10.3+): no native equivalent in PG.
	// Emit a blocking prerequisite so the user explicitly chooses a remediation
	// path (history table + triggers, or the temporal_tables extension) before
	// the migration silently loses temporal history.
	if s.SystemVersioned && sv != nil {
		// Emulated — the history table, triggers and the explanation are
		// produced by emitSystemVersioning once every table is known (the
		// history table name must not collide with a source table).
	} else if s.SystemVersioned {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: s.Name,
			Source: "WITH SYSTEM VERSIONING",
			Target: "(plain table — temporal history NOT replicated)",
			Reason: "PostgreSQL has no native system-versioning. The current row is migrated as a plain table; historical rows (the system-versioned shadow table in MariaDB) and the AS OF / FOR SYSTEM_TIME query semantics are NOT carried over. Not emulated: " + sysverNotEmulatedReason(notEmulated) + ".",
			Level:  "warn",
		})
		t.warn(s.Name, "table.system_versioning",
			"WITH SYSTEM VERSIONING has no PG equivalent — temporal history not replicated ("+sysverNotEmulatedReason(notEmulated)+")")
	}

	if len(dropped) > 0 {
		if t.sysverDropped == nil {
			t.sysverDropped = map[string]map[string]bool{}
		}
		t.sysverDropped[strings.ToLower(s.Name)] = dropped
	}

	// Columns
	for _, c := range s.Columns {
		if dropped[strings.ToLower(c.Name)] {
			continue
		}
		pgCol, expl, mappings := t.translateColumn(s.Name, c, s.Columns, s.Options)
		if _, spatial := c.Type.(*ast.SpatialType); spatial {
			// The data copier cannot transfer a spatial column: an
			// explicit copy list must leave it out (computeCopyColumns).
			// This table is appended to Plan.Tables right after its
			// columns: its index is the current length.
			t.markSpatialColumn(len(t.res.Plan.Tables), c.Name)
		}
		if sv != nil && (isColumn(c.Name, sv.RowStart) || isColumn(c.Name, sv.RowEnd)) {
			// MariaDB period columns are implicitly NOT NULL.
			pgCol.NotNull = true
		}
		tbl.Columns = append(tbl.Columns, pgCol)
		t.res.Explanations = append(t.res.Explanations, expl...)
		t.res.TypeMappings = append(t.res.TypeMappings, mappings...)
		// Inline PK in column def
		if c.PrimaryKey {
			tbl.PK = append(tbl.PK, c.Name)
		}
	}

	// Collect PK/UQ/FK from table constraints
	for _, cons := range s.Constraints {
		switch c := cons.(type) {
		case *ast.PKConstraint:
			if t.dropDisabledConstraint(s.Name, "PRIMARY KEY", c.Name, c.State) {
				continue
			}
			t.warnUnsupportedConstraintState(s.Name, "PRIMARY KEY", c.Name, c.State)
			if t.skipWithoutOverlapsKey(s.Name, "PRIMARY KEY", c.Name, c.Columns) {
				continue
			}
			for _, col := range c.Columns {
				if dropped[strings.ToLower(col.Name)] {
					continue
				}
				if sv != nil && isColumn(col.Name, sv.RowEnd) {
					// MariaDB appends ROW END to the primary key so a key
					// value can repeat across versions. The PG current
					// table holds one version per key (ROW END is the
					// constant sentinel there); the history table carries
					// the (key, ROW END) key instead.
					continue
				}
				tbl.PK = append(tbl.PK, col.Name)
			}
		case *ast.UQConstraint:
			if t.dropDisabledConstraint(s.Name, "UNIQUE", c.Name, c.State) {
				continue
			}
			t.warnUnsupportedConstraintState(s.Name, "UNIQUE", c.Name, c.State)
			if t.skipWithoutOverlapsKey(s.Name, "UNIQUE", c.Name, c.Columns) {
				continue
			}
			// Unique via index (created post-copy). On an emulated
			// system-versioned table MariaDB appends ROW END to every
			// unique key; the current table holds one version per row,
			// so the key is enforced without it (see the PK case).
			uqCols := withoutColumn(c.Columns, dropped, sv)
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("uq_%s_%s", s.Name, joinCols(uqCols))
			}
			t.res.Plan.Indexes = append(t.res.Plan.Indexes, PGIndex{
				Schema: t.opt.TargetSchema, Table: s.Name, Name: name,
				Unique: true, Columns: columnsNames(uqCols),
			})
		case *ast.FKConstraint:
			if t.dropDisabledConstraint(s.Name, "FOREIGN KEY", c.Name, c.State) {
				continue
			}
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("fk_%s_%s", s.Name, strings.Join(c.Columns, "_"))
			}
			// DBMS_METADATA qualifies every FK reference with the source owner
			// ("SQUISHY"."CUSTOMERS") — we always migrate into a single
			// target schema, so any captured source-schema prefix must be
			// replaced, not preserved.
			refSchema := t.opt.TargetSchema
			if c.RefSchema != "" && !dialects.IsOracle(t.opt.SourceKind) {
				refSchema = c.RefSchema
			}
			t.res.Plan.ForeignKeys = append(t.res.Plan.ForeignKeys, PGForeignKey{
				Schema: t.opt.TargetSchema, Table: s.Name, Name: name,
				Columns: c.Columns, RefSchema: refSchema, RefTable: c.RefTable,
				RefColumns: c.RefColumns, OnDelete: c.OnDelete, OnUpdate: c.OnUpdate,
				NotValid:          c.State.NoValidate,
				Deferrable:        c.State.Deferrable,
				InitiallyDeferred: c.State.InitiallyDeferred,
			})
			if c.State.Rely {
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: s.Name + "." + name,
					Source: "FOREIGN KEY … RELY",
					Target: "(no PG equivalent)",
					Reason: "Oracle RELY tells the cost-based optimiser to trust an unenforced or unvalidated constraint when rewriting queries (e.g. join elimination). PostgreSQL's planner has no equivalent hint.",
					Level:  "info",
				})
			}
		case *ast.CheckConstraint:
			if t.dropDisabledConstraint(s.Name, "CHECK", c.Name, c.State) {
				continue
			}
			t.warnUnsupportedConstraintState(s.Name, "CHECK", c.Name, c.State)
			tbl.Checks = append(tbl.Checks, rawExpr(t.castMySQLDDLExpr("table."+s.Name, c.Expr)))
			tbl.CheckNames = append(tbl.CheckNames, c.Name)
			if !c.Enforced {
				// MariaDB CHECK ... NOT ENFORCED is parsed but not actually
				// validated. PG has no NOT ENFORCED equivalent — every CHECK
				// is enforced. Surface this so existing rows that violate the
				// CHECK (legal in MariaDB) don't blindside the user at COPY time.
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: s.Name,
					Source: "CHECK ... NOT ENFORCED",
					Target: "CHECK (always enforced in PG)",
					Reason: "MariaDB allows NOT ENFORCED to keep the CHECK as documentation only; PostgreSQL enforces every CHECK. Existing rows that violated the constraint in MariaDB will fail to COPY into PG.",
					Level:  "warn",
				})
			}
		}
	}

	// Secondary indexes
	for _, idx := range s.Indexes {
		name := idx.Name
		if name == "" {
			name = fmt.Sprintf("idx_%s_%s", s.Name, joinCols(idx.Columns))
		}
		cols, dirs, isExpr, hadDir, hadExpr := indexColumnPayload(idx.Columns)
		pgIdx := PGIndex{
			Schema: t.opt.TargetSchema, Table: s.Name, Name: name,
			Columns: cols, Using: strings.ToLower(idx.Using),
		}
		if hadDir {
			pgIdx.ColumnDirs = dirs
		}
		if hadExpr {
			pgIdx.ColumnIsExpr = isExpr
		}
		// MySQL prefix length `col(N)` has no PG equivalent — drop with a
		// note so the user can decide whether to add a functional
		// `LEFT(col, N)` index manually.
		for _, c := range idx.Columns {
			if c.PrefixLen > 0 {
				t.warn(s.Name, "index.prefix",
					fmt.Sprintf("INDEX %s: prefix length on %s(%d) dropped; PG indexes the full value. Consider a functional index `(LEFT(%s, %d))` if storage matters.",
						name, c.Name, c.PrefixLen, c.Name, c.PrefixLen))
			}
		}
		if idx.Invisible {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: s.Name + "." + name,
				Source: "INVISIBLE",
				Target: "(no PG equivalent)",
				Reason: "MySQL INVISIBLE keeps the index up to date but hides it from the planner; PG has no equivalent. Drop the index manually if you want the same effect.",
				Level:  "info",
			})
		}
		switch idx.Kind {
		case "FULLTEXT":
			stmt := buildFulltextIndexDDL(t.opt.TargetSchema, s.Name, name, pgIdx.Columns)
			t.res.Plan.PostActions = append(t.res.Plan.PostActions, stmt)
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: s.Name + "." + name,
				Source: "FULLTEXT(" + strings.Join(pgIdx.Columns, ",") + ")",
				Target: "GIN expression index on to_tsvector('simple', …)",
				Reason: "MySQL FULLTEXT mapped to a PG GIN index on a to_tsvector expression. The 'simple' configuration is language-agnostic — swap to 'english'/'french'/… for stemming if desired.",
				Level:  "info",
			})
			continue
		case "SPATIAL":
			if t.caps().HasPostGIS {
				pgIdx.Using = "gist"
				t.res.Plan.Indexes = append(t.res.Plan.Indexes, pgIdx)
				continue
			}
			t.warn(s.Name, "index.spatial",
				"SPATIAL index requires PostGIS; index deferred")
			continue
		case "VECTOR":
			// MariaDB 11.7+ VECTOR INDEX → pgvector HNSW. Default to cosine
			// distance which matches MariaDB's default; users can swap to
			// `vector_l2_ops` / `vector_ip_ops` post-migration if needed.
			pgIdx.Using = "hnsw"
			if len(pgIdx.Columns) == 1 {
				// Encode the operator class on the single column expression.
				pgIdx.Columns = []string{pgIdx.Columns[0] + " vector_cosine_ops"}
				pgIdx.ColumnIsExpr = []bool{true}
				pgIdx.ColumnDirs = nil
			}
			if t.caps().HasPgVector {
				t.res.Plan.Indexes = append(t.res.Plan.Indexes, pgIdx)
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: s.Name + "." + name,
					Source: "VECTOR INDEX",
					Target: "USING hnsw (... vector_cosine_ops)",
					Reason: "MariaDB VECTOR INDEX (HNSW-style ANN over a VECTOR column) mapped to pgvector's HNSW with cosine distance — MariaDB's default. Switch the operator class to vector_l2_ops or vector_ip_ops if your similarity semantics differ.",
					Level:  "info",
				})
			} else {
				t.warn(s.Name+"."+name, "type",
					"VECTOR INDEX requires the pgvector extension — install it on the target before running the migration")
			}
			continue
		}
		t.res.Plan.Indexes = append(t.res.Plan.Indexes, pgIdx)
	}

	// ON UPDATE CURRENT_TIMESTAMP → trigger function
	for _, c := range s.Columns {
		if c.OnUpdate != nil {
			t.emitOnUpdateTrigger(s.Name, c.Name)
		}
	}

	// Oracle DEFAULT ON NULL → trigger that coalesces explicit NULLs to the
	// default expression. Plain PG DEFAULT only fires when the column is
	// omitted, so without this trigger an `INSERT … VALUES (…, NULL, …)`
	// would store NULL instead of the documented fallback.
	for _, c := range s.Columns {
		if c.DefaultOnNull && c.HasDefault && c.Default != nil {
			t.emitDefaultOnNullTrigger(s.Name, c.Name, rawExpr(c.Default))
		}
	}

	// AUTO_INCREMENT columns → post-copy identity restart. The copy
	// inserts the source key values explicitly (GENERATED BY DEFAULT), so
	// the identity sequence is still at 1 afterwards and the next INSERT
	// that relies on it would collide with a copied row.
	t.emitIdentityRestarts(s, tbl)
	if s.Options.Engine != "" && !strings.EqualFold(s.Options.Engine, "InnoDB") {
		eng := strings.ToUpper(s.Options.Engine)
		// MariaDB-specific engines have semantics that go well beyond storage
		// layout (Spider/S3 are sharding/remote, ColumnStore is OLAP, Aria is
		// crash-safe MyISAM-like). The translator emits a normal PG table for
		// the schema in every case; surface a tailored warning per engine so
		// the user knows what is silently dropped.
		var detail string
		switch eng {
		case "ARIA":
			detail = "MariaDB Aria (crash-safe MyISAM successor) — translates to a regular PG table; tune autovacuum if needed for the workload that previously relied on Aria's per-table page caching."
		case "COLUMNSTORE":
			detail = "MariaDB ColumnStore (column-oriented OLAP engine) — schema migrates as a row-store PG table. For analytical workloads, evaluate citus, hydra, or pg_duckdb on the PG side; ColumnStore-specific aggregations and partitioning are NOT replicated."
		case "SPIDER":
			detail = "MariaDB Spider (transparent sharding/federated proxy) — only the local table shape is migrated; the federated routing across remote backends is dropped. Re-create the federation via postgres_fdw + foreign tables, or by sharding via Citus, depending on the topology."
		case "S3":
			detail = "MariaDB S3 (read-only tables backed by S3 objects) — schema migrates as a regular PG table but the S3-backed data is NOT copied. Use aws_s3 / aws_lambda extensions or COPY from a downloaded snapshot to re-load."
		case "MYISAM", "MEMORY", "BLACKHOLE", "ARCHIVE", "FEDERATED", "MRG_MYISAM", "CSV":
			detail = "non-InnoDB MySQL engine '" + s.Options.Engine + "' — PG has a single storage engine. The table migrates normally; engine-specific semantics (no transactions, in-memory only, …) are dropped."
		default:
			detail = "non-InnoDB engine '" + s.Options.Engine + "' ignored; PG has a single storage engine"
		}
		t.warn(s.Name, "engine", detail)
	}

	// MySQL/MariaDB PARTITION BY clause (structured AST) → PG declarative
	// partitioning. Same failure semantics as Oracle below: degrade to an
	// unpartitioned table and surface the cause as a warning.
	if s.Partitioning != nil && !dialects.IsOracle(t.opt.SourceKind) && s.Partitioning.Method == "SYSTEM_TIME" {
		// MariaDB history partitioning: storage layout of the versions,
		// carried by the system-versioning emulation (or reported with
		// it) — see systemTimePartitioning.
		t.systemTimePartitioning(s, sv)
	} else if s.Partitioning != nil && !dialects.IsOracle(t.opt.SourceKind) {
		part, notes, err := translateMysqlPartitioning(s.Partitioning)
		for _, n := range notes {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "PARTITION BY " + s.Partitioning.Method,
				Target: "PG declarative partitioning (degraded)",
				Reason: n,
				Level:  "warn",
			})
		}
		if err != nil {
			t.warn(s.Name, "partitioning",
				"could not translate MySQL PARTITION BY clause; table emitted unpartitioned: "+err.Error())
		} else if part != nil {
			tbl.Partitioning = part
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + tbl.Name,
				Source: "PARTITION BY " + s.Partitioning.Method,
				Target: fmt.Sprintf("PG declarative %s partitioning (%d partitions)", part.Method, len(part.Partitions)),
				Reason: "MySQL partitioning lifted to PostgreSQL declarative partitioning; data routes automatically through the parent.",
				Level:  "info",
			})
		}
	}

	// Oracle PARTITION BY clause → PG declarative partitioning. Failures
	// downgrade to an unpartitioned table + warning so the run still succeeds.
	if raw := strings.TrimSpace(s.Options.OraclePartitioning); raw != "" && dialects.IsOracle(t.opt.SourceKind) {
		part, notes, err := parseOraclePartitioning(raw)
		t.applyOraclePartitioningNotes(tbl.Name, notes)
		switch {
		case err != nil:
			t.warn(s.Name, "partitioning",
				"could not translate Oracle PARTITION BY clause; table emitted unpartitioned: "+err.Error())
		case part != nil:
			tbl.Partitioning = part
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + tbl.Name,
				Source: "PARTITION BY " + part.Method,
				Target: fmt.Sprintf("PG declarative %s partitioning (%d partitions)", part.Method, len(part.Partitions)),
				Reason: "Oracle " + part.Method + " partitioning lifted to PostgreSQL declarative partitioning; data routes automatically through the parent.",
				Level:  "info",
			})
		}
	}

	// Oracle 21c+/23c table-level qualifiers (IMMUTABLE / BLOCKCHAIN /
	// SHARDED / DUPLICATED / PRIVATE TEMPORARY) have no PG counterpart —
	// the table is emitted as a regular heap (or TEMPORARY for the temp
	// variants). Surface a per-qualifier explanation so the user knows
	// the locked-row / sharding / per-session semantics were dropped.
	if dialects.IsOracle(t.opt.SourceKind) {
		if s.Options.OracleImmutable {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "CREATE IMMUTABLE TABLE",
				Target: "PG heap (no IMMUTABLE constraint)",
				Reason: "Oracle IMMUTABLE TABLE rejects all UPDATE/DELETE after the row is committed. PostgreSQL has no DDL equivalent — enforce via row-level security + policy that DENIES UPDATE/DELETE, or via a BEFORE UPDATE/DELETE trigger that RAISE EXCEPTIONs.",
				Level:  "warn",
			})
		}
		if s.Options.OracleBlockchain {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "CREATE BLOCKCHAIN TABLE",
				Target: "PG heap (no tamper-evident chaining)",
				Reason: "Oracle BLOCKCHAIN TABLE chains rows with cryptographic hashes for tamper evidence. PostgreSQL has no built-in equivalent — install pg_audit or roll a hash-chain trigger pattern manually if integrity attestation matters.",
				Level:  "warn",
			})
		}
		if s.Options.OracleSharded {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "CREATE SHARDED TABLE",
				Target: "PG heap (no sharding)",
				Reason: "Oracle Sharding distributes rows across multiple databases via SHARDING_KEY. PostgreSQL has no built-in sharding — use Citus, partitioning + foreign tables, or app-level routing.",
				Level:  "warn",
			})
		}
		if s.Options.OracleDuplicated {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "CREATE DUPLICATED TABLE",
				Target: "PG heap (no auto-replication to every shard)",
				Reason: "Oracle DUPLICATED TABLE replicates the same content to every shard for star-schema dimension lookups. PostgreSQL has no equivalent — replicate manually via logical replication or app-level fan-out.",
				Level:  "warn",
			})
		}
		if s.Options.OraclePrivateTemp {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "CREATE PRIVATE TEMPORARY TABLE",
				Target: "PG TEMPORARY (per-session, dropped at end-of-session)",
				Reason: "Oracle Private Temporary Tables (`ORA$PTT_…`) live for a single transaction or session. PostgreSQL TEMPORARY tables are per-session by default — close enough that we keep the TEMPORARY emission; for the per-transaction variant (`ON COMMIT DELETE ROWS` / `ON COMMIT DROP`), add the corresponding clause manually.",
				Level:  "info",
			})
		}
	}

	// Oracle ORGANIZATION EXTERNAL / INDEX (IOT) — surface as
	// info/blocking prerequisites since the table is emitted as a regular
	// PG heap (no FOREIGN TABLE / IOT semantics).
	if dialects.IsOracle(t.opt.SourceKind) {
		switch strings.ToUpper(s.Options.OracleOrganization) {
		case "EXTERNAL":
			t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
				Severity:    SeverityBlocking,
				Category:    CatManualReview,
				Object:      "table." + s.Name,
				Title:       "Reimplement Oracle external table " + s.Name + " as a PG FOREIGN TABLE",
				Description: "The Oracle dump contains an ORGANIZATION EXTERNAL table with a TYPE / DEFAULT DIRECTORY / ACCESS PARAMETERS / LOCATION clause. squishy emitted the table as a regular PG heap and copied no rows (the source data lives on the filesystem outside the database). To preserve the original 'data lives in a flat file' semantics, recreate the table as a PG FOREIGN TABLE backed by an FDW.",
				Remediation: `Pick the FDW that matches the Oracle ACCESS DRIVER:

  - ORACLE_LOADER (csv/text)        → file_fdw
      CREATE EXTENSION file_fdw;
      CREATE SERVER files FOREIGN DATA WRAPPER file_fdw;
      CREATE FOREIGN TABLE mig.` + s.Name + ` (...) SERVER files
        OPTIONS (filename '/path/to/file', format 'csv', header 'true');

  - ORACLE_DATAPUMP (binary export) → no direct FDW; reload via impdp +
      regular CREATE TABLE on the PG side.

  - ORACLE_HDFS / ORACLE_HIVE       → hdfs_fdw / hive_fdw or move the data
      into a real PG table.

The regular PG table squishy emitted is empty — DROP it once the
FOREIGN TABLE is in place if you don't want both.`,
			})
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "ORGANIZATION EXTERNAL",
				Target: "PG heap (no FDW configured)",
				Reason: "Oracle external table semantics (data on the filesystem, accessed via ACCESS DRIVERs) lifted to a regular PG heap. See the matching prerequisite for FDW remediation.",
				Level:  "warn",
			})
		case "INDEX":
			// Index-organized table. PG has no IOT; the closest analogue
			// is a normal heap with the PK index covering all columns
			// (CLUSTER + INCLUDE), which approximates the locality but
			// not the storage savings.
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + s.Name,
				Source: "ORGANIZATION INDEX (IOT)",
				Target: "PG heap (no IOT — approximate via CLUSTER + INCLUDE)",
				Reason: "Oracle Index-Organized Tables store row data inline in the PK B-tree leaf, eliminating the separate heap and giving range-scan locality. PostgreSQL has no IOT — the table was emitted as a regular heap. To approximate the locality, run `CLUSTER mig." + s.Name + " USING <pk_index>` after the data load (PG re-clustering is one-shot, not auto-maintained); covering indexes (CREATE INDEX … INCLUDE (cols)) eliminate the heap fetch for index-only scans.",
				Level:  "info",
			})
		}
	}

	if sv != nil {
		// The history copy transfers every column of the translated
		// table (see PGSystemVersioning.HistoryCopyColumns). The
		// current-table list (PGTable.CopyColumns) is computed by
		// computeCopyColumns, once resolveMySQLGeneratedConcat has
		// turned the refused generated columns into plain ones.
		for _, c := range tbl.Columns {
			sv.HistoryCopyColumns = append(sv.HistoryCopyColumns, c.Name)
		}
	}
	tbl.SystemVersioning = sv
	t.res.Plan.Tables = append(t.res.Plan.Tables, tbl)
}

// applyOraclePartitioningNotes turns the advanced-form discoveries the
// Oracle partitioning lifter records into structured warnings + blocking
// prerequisites so the user sees exactly which Oracle-only semantic was
// dropped during the PG downgrade.
//
// REFERENCE and SYSTEM partitioning have no PG equivalent at all, so the
// caller will have set part=nil and the table is emitted unpartitioned;
// we surface a blocking prereq pointing at the manual remediation. The
// remaining notes (INTERVAL, AUTOMATIC LIST, composite SUBPARTITION BY,
// SUBPARTITION TEMPLATE) describe semantics that were stripped from the
// clause but where the top-level partitioning could still be lifted —
// those flow through as info/warn explanations + manual-review prereqs.
func (t *translator) applyOraclePartitioningNotes(tableName string, n oraclePartNotes) {
	obj := "table." + tableName

	if n.HasReference {
		t.warn(tableName, "partitioning.reference",
			"PARTITION BY REFERENCE ("+n.ReferenceConstraint+") has no PostgreSQL equivalent; table emitted unpartitioned. Child rows will not auto-route by parent partition.")
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      obj,
			Title:       "Reimplement Oracle REFERENCE partitioning manually",
			Description: "PostgreSQL has no built-in equivalent of Oracle's PARTITION BY REFERENCE. Child rows in '" + tableName + "' were partitioned by the parent's partition key via foreign key constraint '" + n.ReferenceConstraint + "'. squishy emitted the table without partitioning so the run can complete; the equivalent locality must be re-established by hand.",
			Remediation: `Two viable approaches in PG:

1. Add the parent's partition key as a column on the child table (denormalised),
   then declare the child PARTITION BY <method> on that column with the same
   bounds as the parent. Maintain the column via a BEFORE INSERT trigger that
   reads the parent row.

2. Skip child-side partitioning entirely and rely on PG's partition-pruning
   for queries that join parent + child on the partition key. This is simpler
   but loses the per-partition maintenance benefits.

Pick (1) only if you regularly run partition-level operations (DROP PARTITION,
EXCHANGE PARTITION, parallel maintenance) on the child table.`,
		})
	}

	if n.HasSystem {
		t.warn(tableName, "partitioning.system",
			"PARTITION BY SYSTEM has no PostgreSQL equivalent; table emitted unpartitioned. Application-managed partition routing must be re-implemented.")
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      obj,
			Title:       "Reimplement Oracle SYSTEM partitioning manually",
			Description: "Oracle PARTITION BY SYSTEM is application-controlled — INSERT statements must explicitly name the target partition. PostgreSQL has no equivalent; the table was emitted unpartitioned.",
			Remediation: `Either:
  • Pick a real partition key (column-based RANGE/LIST/HASH) and migrate the
    application's explicit partition-targeting code to standard INSERT.
  • Keep the table unpartitioned and rely on regular indexes; SYSTEM partitioning
    in Oracle is rarely a performance win on its own.`,
		})
	}

	if n.HasInterval {
		t.warn(tableName, "partitioning.interval",
			"INTERVAL ("+n.IntervalExpr+") auto-creation dropped: PostgreSQL has no native interval partitioning. The pre-existing partitions become a fixed snapshot — new ranges must be created manually or via pg_partman.")
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      obj,
			Title:       "Replace Oracle INTERVAL partitioning with pg_partman or a cron job",
			Description: "Oracle's INTERVAL clause auto-creates the next RANGE partition when an INSERT lands beyond the highest bound. PostgreSQL does not auto-create partitions. The fixed snapshot squishy emitted will reject inserts past the last bound with `no partition of relation … found for row`.",
			Remediation: `Pick one:

1. (recommended) Install pg_partman and convert this table:
     CREATE EXTENSION IF NOT EXISTS pg_partman;
     SELECT partman.create_parent(
       p_parent_table => 'mig.` + tableName + `',
       p_control      => '<partition_key_column>',
       p_type         => 'native',
       p_interval     => '1 month',                -- match Oracle INTERVAL
       p_premake      => 4
     );
   Then schedule run_maintenance_proc() in cron or pg_cron to keep new ranges
   ahead of the writer.

2. Add a cron job that issues
     CREATE TABLE mig.` + tableName + `_yYYYY_mMM PARTITION OF mig.` + tableName + `
       FOR VALUES FROM ('YYYY-MM-01') TO ('YYYY-MM-01'::date + interval '1 month');
   on the schedule that matches the Oracle INTERVAL.`,
		})
	}

	if n.HasAutomaticList {
		t.warn(tableName, "partitioning.automatic_list",
			"AUTOMATIC LIST partitioning dropped: PostgreSQL has no auto-create for new LIST values. INSERTs of unseen values will fail unless a DEFAULT partition exists.")
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      obj,
			Title:       "Replace Oracle AUTOMATIC LIST with a DEFAULT partition or pg_partman",
			Description: "Oracle's AUTOMATIC LIST option auto-creates a new partition when an INSERT brings a previously-unseen LIST value. PostgreSQL has no equivalent; unseen values will raise `no partition of relation … found for row`.",
			Remediation: `Either:
  1. Add a catch-all DEFAULT partition so unseen values land somewhere:
       CREATE TABLE mig.` + tableName + `_default
         PARTITION OF mig.` + tableName + ` DEFAULT;
     Periodically split rows out of _default into proper LIST partitions.

  2. Trigger-based auto-creation via pg_partman with p_type='native', or a
     BEFORE INSERT trigger on the parent that runs CREATE TABLE … PARTITION
     OF on the fly when the value is new.`,
		})
	}

	if n.HasSubpartitioning {
		method := n.SubpartitionMethod
		if method == "" {
			method = "?"
		}
		t.warn(tableName, "partitioning.subpartition",
			"SUBPARTITION BY "+method+" flattened: only the top-level partitioning was lifted. Per-partition subpartition data will be co-located in the top-level partition rather than split further.")
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      obj,
			Title:       "Reimplement Oracle composite (SUB)partitioning manually",
			Description: "Oracle composite partitioning (e.g. RANGE-HASH, LIST-HASH) maps to PG's nested PARTITION BY but each top-level partition must declare its own subpartition spec — Oracle's SUBPARTITION TEMPLATE doesn't translate. squishy emitted only the top level so the migration can run.",
			Remediation: `For each top-level partition emitted, decide whether to add a second level:

  ALTER TABLE mig.` + tableName + ` DETACH PARTITION mig.<child>;
  -- recreate as PARTITION BY ` + method + ` (...) and re-attach with the same bound:
  CREATE TABLE mig.<child>_repart (...)
    PARTITION BY ` + method + ` (<sub_key>);
  -- create each subpartition explicitly (no TEMPLATE in PG):
  CREATE TABLE mig.<child>_sp1 PARTITION OF mig.<child>_repart ...;
  ALTER TABLE mig.` + tableName + ` ATTACH PARTITION mig.<child>_repart
    FOR VALUES FROM (…) TO (…);

If you don't need the second level (HASH subpartitioning is often cosmetic
in Oracle once the data fits in memory), the as-emitted single-level table
is the simpler choice.`,
		})
	}

	if n.HasSubpartTemplate && !n.HasSubpartitioning {
		// Stray template (no SUBPARTITION BY found) — should be rare;
		// surface as info so the user is at least aware.
		t.warn(tableName, "partitioning.subpartition_template",
			"SUBPARTITION TEMPLATE clause stripped (PG has no template syntax — each subpartition must be declared explicitly).")
	}
}

// translateTableLike handles `CREATE TABLE dst LIKE src`. Postgres has the
// same shape natively (`CREATE TABLE dst (LIKE src INCLUDING ALL)`) so we
// can emit it as a pre-action without a manual review. We do flag it as an
// info-level explanation so the user is aware the column types and
// constraints are inherited from the source-side translation.
func (t *translator) translateTableLike(s *ast.CreateTableLike) {
	srcRef := pgQuote(s.LikeName)
	if s.LikeSchema != "" {
		srcRef = pgQuote(s.LikeSchema) + "." + pgQuote(s.LikeName)
	} else {
		srcRef = pgQuote(t.opt.TargetSchema) + "." + pgQuote(s.LikeName)
	}
	ifne := ""
	if s.IfNotExists {
		ifne = "IF NOT EXISTS "
	}
	stmt := fmt.Sprintf("CREATE TABLE %s%s.%s (LIKE %s INCLUDING ALL);",
		ifne, pgQuote(t.opt.TargetSchema), pgQuote(s.Name), srcRef)
	t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "table." + s.Name,
		Source: "CREATE TABLE " + s.Name + " LIKE " + s.LikeName,
		Target: "CREATE TABLE … (LIKE " + s.LikeName + " INCLUDING ALL)",
		Reason: "MySQL CREATE TABLE … LIKE mapped to PG's native (LIKE source INCLUDING ALL); column types and constraints are inherited from the previously translated source table.",
		Level:  "info",
	})
}

// translateTableAs handles `CREATE TABLE dst [(cols)] [opts] AS <select>`.
// The SELECT body almost always references MySQL-specific functions or
// column-name casing, so we emit it as a manual-review prerequisite and
// drop the table from the auto-generated plan.
func (t *translator) translateTableAs(s *ast.CreateTableAs) {
	t.warn(s.Name, "create_table_as",
		"CREATE TABLE … AS SELECT skipped: the SELECT body must be reviewed and rewritten for PG before running. Source body preserved in remediation.")
	t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
		ID:          "create_table_as_" + s.Name,
		Severity:    SeverityBlocking,
		Category:    CatManualReview,
		Object:      "table." + s.Name,
		Title:       "Manual review: CREATE TABLE " + s.Name + " AS SELECT …",
		Description: "MySQL `CREATE TABLE … AS SELECT` translates 1:1 to PG, but the embedded SELECT typically references MySQL-specific syntax (backtick identifiers, builtin functions) that PG rejects. Review and adapt the SELECT body before running.",
		Remediation: fmt.Sprintf("Adapt and run manually:\n\nCREATE TABLE %s.%s AS\n%s;\n",
			t.opt.TargetSchema, s.Name, s.SelectBody),
	})
}

// translateDropObject lifts MySQL/MariaDB DROP {INDEX|VIEW|PROCEDURE|
// FUNCTION|TRIGGER|EVENT} into the equivalent PG pre-action. The result is
// queued as a Plan.PreActions entry so it executes before the new schema is
// created (typical use: idempotent dump replays).
//
// Forms with no PG analogue (DROP EVENT) emit a manual-review prereq
// instead, so the user is aware that a dropped pg_cron schedule needs
// hand-removal.
func (t *translator) translateDropObject(s *ast.DropObject) {
	ifexists := ""
	if s.IfExists {
		ifexists = "IF EXISTS "
	}
	schema := t.opt.TargetSchema
	// Oracle quoting / case-folding: ident from the parser is uppercase
	// (DBMS_METADATA convention), so we normalise to PG's lowercase before
	// quoting. MySQL/MariaDB names round-trip as-is.
	caseFold := func(name string) string {
		if dialects.IsOracle(t.opt.SourceKind) {
			return normalizeOracleIdent(name)
		}
		return name
	}
	q := func(name string) string { return pgQuote(schema) + "." + pgQuote(caseFold(name)) }
	tail := ""
	if s.Cascade {
		tail = " CASCADE"
	} else if s.Restrict {
		tail = " RESTRICT"
	}

	switch s.Kind {
	case "INDEX":
		// PG's `DROP INDEX` doesn't take an `ON table` clause — the index
		// name alone is enough. The MySQL `ON table` qualifier is used to
		// disambiguate (per-table index namespaces) but PG indexes share a
		// per-schema namespace, so we drop the qualifier.
		stmt := fmt.Sprintf("DROP INDEX %s%s.%s%s;",
			ifexists, pgQuote(schema), pgQuote(caseFold(s.Name)), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "VIEW":
		var qualified []string
		if len(s.Names) > 0 {
			for _, ref := range s.Names {
				qualified = append(qualified, q(ref.Name))
			}
		} else {
			qualified = []string{q(s.Name)}
		}
		stmt := fmt.Sprintf("DROP VIEW %s%s%s;",
			ifexists, strings.Join(qualified, ", "), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "MATERIALIZED VIEW":
		stmt := fmt.Sprintf("DROP MATERIALIZED VIEW %s%s%s;",
			ifexists, q(s.Name), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "SEQUENCE":
		stmt := fmt.Sprintf("DROP SEQUENCE %s%s%s;",
			ifexists, q(s.Name), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "PROCEDURE":
		// PG procedures require argument types for unambiguous resolution,
		// but we don't have them at parse time. Emit the unqualified form;
		// PG will use it as long as the name is unique in the schema.
		stmt := fmt.Sprintf("DROP PROCEDURE %s%s%s;", ifexists, q(s.Name), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "FUNCTION":
		stmt := fmt.Sprintf("DROP FUNCTION %s%s%s;", ifexists, q(s.Name), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "TRIGGER":
		name := caseFold(s.Name)
		// Oracle: resolve the owning table from the migration plan so PG's
		// table-aware DROP TRIGGER syntax can be emitted directly. MySQL
		// drops still rely on the TODO placeholder since MySQL has no
		// table-name in the source statement.
		if dialects.IsOracle(t.opt.SourceKind) && t.triggerTable != nil {
			if tbl, ok := t.triggerTable[strings.ToLower(name)]; ok {
				stmt := fmt.Sprintf("DROP TRIGGER %s%s ON %s.%s%s;",
					ifexists, pgQuote(name), pgQuote(schema), pgQuote(tbl), tail)
				t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
				return
			}
		}
		t.warn(s.Name, "drop_trigger",
			"DROP TRIGGER "+s.Name+" emitted as a TODO comment because PG requires the table name; review and adjust before running.")
		stmt := fmt.Sprintf("-- TODO: DROP TRIGGER %s%s ON <table>;",
			ifexists, pgQuote(name))
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "TYPE":
		stmt := fmt.Sprintf("DROP TYPE %s%s%s;", ifexists, q(s.Name), tail)
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, stmt)
	case "TYPE BODY":
		// Oracle's TYPE BODY holds the implementation of object-type
		// methods. PG composite types have no methods → no body to drop.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + caseFold(s.Name),
			Source: "DROP TYPE BODY " + s.Name,
			Target: "(no PG equivalent — dropped)",
			Reason: "Oracle TYPE BODY holds method implementations for object types; PG composite types have no methods, so there is no body to drop. The matching DROP TYPE (when present) handles the type itself.",
			Level:  "info",
		})
	case "PACKAGE", "PACKAGE BODY":
		// PG has no packages — package routines were promoted to standalone
		// functions during CREATE translation (MD-07/Oracle path). Surface
		// an info explanation pointing the user at the manual cleanup.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "package." + caseFold(s.Name),
			Source: "DROP " + s.Kind + " " + s.Name,
			Target: "(no PG equivalent — dropped)",
			Reason: "PostgreSQL has no PACKAGE concept. The package's routines were translated to standalone PG functions; if you no longer need them, drop those functions individually (`DROP FUNCTION pkg_routine`).",
			Level:  "info",
		})
	case "EVENT":
		// MySQL events are scheduled jobs; the PG counterpart is pg_cron.
		// We don't auto-remove pg_cron jobs (we don't know the cron
		// schedule's id), so surface as a manual review.
		t.warn(s.Name, "drop_event",
			"DROP EVENT "+s.Name+" has no automatic PG equivalent. If pg_cron was used to schedule it, unschedule manually.")
	}
}

// translateTruncate maps `TRUNCATE TABLE name` to the equivalent PG
// statement, emitted as a pre-action.
func (t *translator) translateTruncate(s *ast.TruncateTable) {
	t.res.Plan.PreActions = append(t.res.Plan.PreActions,
		fmt.Sprintf("TRUNCATE TABLE %s.%s;",
			pgQuote(t.opt.TargetSchema), pgQuote(s.Table.Name)))
}

// translateCreateIndex handles standalone `CREATE [UNIQUE|BITMAP] INDEX
// name ON table (cols-or-exprs)` statements (Oracle's DBMS_METADATA emits
// secondary indexes this way; MySQL dumps may also). Inline KEY/INDEX
// declarations inside CREATE TABLE go through translateTable's own
// per-index loop.
//
// Function-based / expression keys (Oracle's `LOWER(col)` or `(col1+col2)`,
// MySQL's `((LOWER(col)))`) are preserved verbatim via IndexedCol.IsExpr →
// PGIndex.ColumnIsExpr; the PG writer wraps each one in `(expr)`.
//
// FULLTEXT / SPATIAL / VECTOR variants are not currently emitted by the
// Oracle parser through this path (Oracle uses BITMAP / domain indexes for
// those), but the dispatch mirrors the inline-KEY logic so MySQL standalone
// CREATE FULLTEXT INDEX would also work.
func (t *translator) translateCreateIndex(s *ast.CreateIndex) {
	tblName := s.Table.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		tblName = normalizeOracleIdent(tblName)
	}
	name := s.Name
	if name == "" {
		name = fmt.Sprintf("idx_%s_%s", tblName, joinCols(s.Columns))
	}
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	cols, dirs, isExpr, hadDir, hadExpr := indexColumnPayload(s.Columns)
	// Bare-column entries are case-folded to the PG convention (lowercase
	// for Oracle); expression entries carry mixed-case source text and are
	// passed through unchanged.
	if dialects.IsOracle(t.opt.SourceKind) {
		for i := range cols {
			if !isExpr[i] {
				cols[i] = normalizeOracleIdent(cols[i])
			}
		}
	}
	pgIdx := PGIndex{
		Schema:  t.opt.TargetSchema,
		Table:   tblName,
		Name:    name,
		Unique:  s.Unique,
		Columns: cols,
		Using:   strings.ToLower(s.Using),
	}
	if hadDir {
		pgIdx.ColumnDirs = dirs
	}
	if hadExpr {
		pgIdx.ColumnIsExpr = isExpr
	}
	switch s.Kind {
	case "BITMAP":
		// Oracle BITMAP indexes have no PG equivalent — emit a plain
		// B-tree with an info-level note. PG's planner handles equality
		// joins on low-cardinality columns adequately on B-tree.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: tblName + "." + name,
			Source: "BITMAP INDEX",
			Target: "B-tree (no PG bitmap index DDL)",
			Reason: "Oracle BITMAP indexes have no PG equivalent — they're synthesised on the fly by the planner for AND/OR over multiple B-trees. The B-tree emitted here is functionally equivalent for most workloads.",
			Level:  "info",
		})
	}
	t.res.Plan.Indexes = append(t.res.Plan.Indexes, pgIdx)
}

// translateRenameTable expands MySQL's multi-pair `RENAME TABLE a TO b,
// c TO d` into N PG `ALTER TABLE … RENAME TO …` statements (PG only renames
// one table per ALTER).
func (t *translator) translateRenameTable(s *ast.RenameTable) {
	for _, pair := range s.Pairs {
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("ALTER TABLE %s.%s RENAME TO %s;",
				pgQuote(t.opt.TargetSchema), pgQuote(pair.From.Name),
				pgQuote(pair.To.Name)))
	}
}

// translateAlterTable handles ALTER TABLE statements emitted by the source
// inspector — currently only ADD CONSTRAINT (PK / UQ / FK / CHECK), which
// DBMS_METADATA emits separately for non-IOT Oracle tables. The constraints
// are merged into the previously translated PGTable so the PG CREATE TABLE
// carries the PK; without this the post-copy FK constraints fail with
// "no unique constraint matching given keys for referenced table".
func (t *translator) translateAlterTable(s *ast.AlterTable) {
	if dialects.IsOracle(t.opt.SourceKind) {
		normalizeOracleAlterTable(s)
	}
	tblIdx := -1
	for i := range t.res.Plan.Tables {
		if strings.EqualFold(t.res.Plan.Tables[i].Name, s.Table.Name) {
			tblIdx = i
			break
		}
	}
	for _, act := range s.Actions {
		if act.Kind != "ADD_CONSTRAINT" || act.Constraint == nil {
			continue
		}
		switch c := act.Constraint.(type) {
		case *ast.PKConstraint:
			if tblIdx < 0 {
				continue
			}
			if t.skipWithoutOverlapsKey(s.Table.Name, "PRIMARY KEY", c.Name, c.Columns) {
				continue
			}
			tbl := &t.res.Plan.Tables[tblIdx]
			// Only set if not already populated (avoid duplicating an inline PK).
			// The MariaDB system-versioning period columns are left out
			// exactly as in translateTable: ROW END of an emulated table
			// (the history table carries the (pk…, ROW END) key), or the
			// period columns dropped from a non-emulated one.
			if len(tbl.PK) == 0 {
				for _, col := range withoutColumn(c.Columns, t.sysverDropped[strings.ToLower(s.Table.Name)], tbl.SystemVersioning) {
					tbl.PK = append(tbl.PK, col.Name)
				}
			}
		case *ast.UQConstraint:
			if t.skipWithoutOverlapsKey(s.Table.Name, "UNIQUE", c.Name, c.Columns) {
				continue
			}
			uqCols := c.Columns
			if tblIdx >= 0 {
				// Same key-part filtering as translateTable's UNIQUE.
				uqCols = withoutColumn(c.Columns, t.sysverDropped[strings.ToLower(s.Table.Name)], t.res.Plan.Tables[tblIdx].SystemVersioning)
			}
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("uq_%s_%s", s.Table.Name, joinCols(uqCols))
			}
			t.res.Plan.Indexes = append(t.res.Plan.Indexes, PGIndex{
				Schema: t.opt.TargetSchema, Table: s.Table.Name, Name: name,
				Unique: true, Columns: columnsNames(uqCols),
			})
		case *ast.FKConstraint:
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("fk_%s_%s", s.Table.Name, strings.Join(c.Columns, "_"))
			}
			refSchema := t.opt.TargetSchema
			if c.RefSchema != "" && !dialects.IsOracle(t.opt.SourceKind) {
				refSchema = c.RefSchema
			}
			t.res.Plan.ForeignKeys = append(t.res.Plan.ForeignKeys, PGForeignKey{
				Schema: t.opt.TargetSchema, Table: s.Table.Name, Name: name,
				Columns: c.Columns, RefSchema: refSchema, RefTable: c.RefTable,
				RefColumns: c.RefColumns, OnDelete: c.OnDelete, OnUpdate: c.OnUpdate,
			})
		case *ast.CheckConstraint:
			if tblIdx < 0 {
				continue
			}
			t.res.Plan.Tables[tblIdx].Checks = append(
				t.res.Plan.Tables[tblIdx].Checks, rawExpr(t.castMySQLDDLExpr("table."+s.Table.Name, c.Expr)))
			t.res.Plan.Tables[tblIdx].CheckNames = append(
				t.res.Plan.Tables[tblIdx].CheckNames, c.Name)
			if !c.Enforced {
				// See translateTable: NOT ENFORCED has no PG equivalent.
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: s.Table.Name,
					Source: "ALTER TABLE … ADD CHECK … NOT ENFORCED",
					Target: "CHECK (always enforced in PG)",
					Reason: "MariaDB allows NOT ENFORCED to keep the CHECK as documentation only; PostgreSQL enforces every CHECK. Existing rows that violated the constraint in MariaDB will fail at validation time.",
					Level:  "warn",
				})
			}
		}
	}
}

func (t *translator) translateColumn(tableName string, c *ast.ColumnDef, tableCols []*ast.ColumnDef, tableOpts ast.TableOptions) (PGColumn, []Explanation, []TypeMapping) {
	expls := []Explanation{}
	mappings := []TypeMapping{}

	tr := MapType(t.opt.SourceKind, c.Type, c.Name, t.caps())
	pg := PGColumn{Name: c.Name, Type: tr.PG, NotNull: c.NotNull, Comment: c.Comment}

	// AUTO_INCREMENT handling:
	//   - integer types (SMALLINT/INTEGER/BIGINT): use native IDENTITY.
	//   - NUMERIC(20,0) (only used for BIGINT UNSIGNED to preserve full range):
	//     PG IDENTITY requires an integer type, so we emit an explicit
	//     SEQUENCE + DEFAULT nextval — the bigint-sized sequence covers
	//     allocation up to 2^63-1; values beyond that still round-trip via
	//     the COPY (they're preserved literally, just not auto-allocated).
	if c.AutoInc {
		pg.NotNull = true
		if strings.HasPrefix(pg.Type, "NUMERIC") {
			seqName := tableName + "_" + c.Name + "_seq"
			// Double-quote identifiers inside the regclass string literal so
			// PG preserves the original case (e.g. "t_Case_sensitive_id_seq").
			seqRef := fmt.Sprintf(`"%s"."%s"`,
				strings.ReplaceAll(t.opt.TargetSchema, `"`, `""`),
				strings.ReplaceAll(seqName, `"`, `""`))
			t.res.Plan.PreActions = append(t.res.Plan.PreActions,
				fmt.Sprintf("CREATE SEQUENCE IF NOT EXISTS %s.%s AS bigint;",
					quoteIdent(t.opt.TargetSchema), quoteIdent(seqName)))
			pg.Default = fmt.Sprintf("nextval('%s')",
				strings.ReplaceAll(seqRef, `'`, `''`))
			// After data load, bump the sequence past existing values so
			// subsequent inserts don't collide with copied data.
			t.res.Plan.PostActions = append(t.res.Plan.PostActions,
				fmt.Sprintf("SELECT setval('%s', COALESCE((SELECT max(%s)::bigint FROM %s.%s), 1));",
					strings.ReplaceAll(seqRef, `'`, `''`),
					quoteIdent(c.Name),
					quoteIdent(t.opt.TargetSchema), quoteIdent(tableName)))
			expls = append(expls, Explanation{
				Object: tableName + "." + c.Name,
				Source: "AUTO_INCREMENT BIGINT UNSIGNED",
				Target: "NUMERIC(20,0) DEFAULT nextval(seq)",
				Reason: "PG IDENTITY requires an integer type; using explicit sequence to preserve the 0..2^64-1 range of BIGINT UNSIGNED.",
				Level:  "info",
			})
		} else {
			if !strings.HasPrefix(pg.Type, "INTEGER") && !strings.HasPrefix(pg.Type, "BIGINT") && !strings.HasPrefix(pg.Type, "SMALLINT") {
				pg.Type = "BIGINT"
			}
			pg.Identity = true
			expls = append(expls, Explanation{
				Object: tableName + "." + c.Name,
				Source: "AUTO_INCREMENT",
				Target: "GENERATED BY DEFAULT AS IDENTITY",
				Reason: "MySQL AUTO_INCREMENT → PG identity column. Sequence restart adjusted post-copy.",
				Level:  "info",
			})
		}
	}

	// Oracle ROWID/UROWID → surrogate BIGINT with auto-sequence. See
	// mapOracleType's RowIdType case for rationale. We mirror the
	// AUTO_INCREMENT/NUMERIC sequence scaffolding below: create a sequence,
	// wire DEFAULT nextval, and emit a post-copy setval so subsequent
	// INSERTs don't collide with rows that arrived with an explicit value.
	if _, isRowid := c.Type.(*ast.RowIdType); isRowid {
		seqName := tableName + "_" + c.Name + "_rowid_seq"
		seqRef := fmt.Sprintf(`"%s"."%s"`,
			strings.ReplaceAll(t.opt.TargetSchema, `"`, `""`),
			strings.ReplaceAll(seqName, `"`, `""`))
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("CREATE SEQUENCE IF NOT EXISTS %s.%s AS bigint;",
				quoteIdent(t.opt.TargetSchema), quoteIdent(seqName)))
		pg.Default = fmt.Sprintf("nextval('%s')",
			strings.ReplaceAll(seqRef, `'`, `''`))
		t.res.Plan.PostActions = append(t.res.Plan.PostActions,
			fmt.Sprintf("SELECT setval('%s', COALESCE((SELECT max(%s)::bigint FROM %s.%s), 1));",
				strings.ReplaceAll(seqRef, `'`, `''`),
				quoteIdent(c.Name),
				quoteIdent(t.opt.TargetSchema), quoteIdent(tableName)))
		expls = append(expls, Explanation{
			Object: tableName + "." + c.Name,
			Source: "ROWID",
			Target: "BIGINT DEFAULT nextval(seq)",
			Reason: "Oracle ROWID is an opaque row pointer with no PG equivalent. Materialized as a surrogate BIGINT + sequence so each row still has a unique monotonic handle.",
			Level:  "info",
		})
	}

	// DEFAULT translation
	if c.HasDefault && c.Default != nil {
		def := t.castMySQLDDLExpr(tableName+"."+c.Name, c.Default)
		if dialects.IsMySQLFamily(t.opt.SourceKind) && pg.Type == "BOOLEAN" {
			// TINYINT(1) / BIT(1) DEFAULT 0 → DEFAULT FALSE.
			def = mysqlBoolDefault(def)
		}
		pg.Default = translateDefault(def)
		// Oracle-specific expression rewrites (SYSDATE/SYSTIMESTAMP/NVL/…).
		// PG parses `DEFAULT SYSDATE` as a column-reference because SYSDATE is
		// not a PG function; we substitute these before emission.
		if dialects.IsOracle(t.opt.SourceKind) {
			pg.Default = rewriteOracleExpr(pg.Default)
		}
	}

	// GENERATED
	if c.Generated != nil {
		stored := !c.Generated.Virtual // PG only supports STORED
		genExpr := t.castMySQLDDLExpr(tableName+"."+c.Name, c.Generated.Expr)
		if dialects.IsMySQLFamily(t.opt.SourceKind) {
			// PG generation expressions must be immutable: CONCAT is
			// either rewritten into a || chain or refused, and a text
			// conversion PG prints differently (hex / bit literal,
			// boolean converted or stored as text) is refused, once every
			// column type is final (resolveMySQLGeneratedConcat). With
			// parse errors every generated column is refused there: the
			// recovered expression may have lost its CONCAT.
			// translateCreateTable appends this column's table to
			// Plan.Tables right after its columns: its index is the
			// current length (a name lookup would confuse `u` and `U`).
			t.pendingGenConcat = append(t.pendingGenConcat, mysqlGenPending{
				table: tableName, tableIdx: len(t.res.Plan.Tables),
				col: c, expr: genExpr, cols: tableCols, opts: tableOpts,
			})
		}
		pg.Generated = &PGGenerated{Expr: rawExpr(genExpr), Stored: true}
		// MySQL/MariaDB: the VIRTUAL → STORED note is emitted by
		// resolveMySQLGeneratedConcat, only for a column that keeps a
		// generation expression (a refused one becomes a plain column).
		if !stored && !dialects.IsMySQLFamily(t.opt.SourceKind) {
			expls = append(expls, Explanation{
				Object: tableName + "." + c.Name,
				Source: "GENERATED ... VIRTUAL",
				Target: "GENERATED ALWAYS AS (...) STORED",
				Reason: "PostgreSQL only supports STORED generated columns; VIRTUAL is promoted to STORED.",
				Level:  "warn",
			})
		}
	}

	// Column-level CHECK
	check := tr.Check
	promotedJSON := false
	if c.Check != nil {
		colCheck := rawExpr(t.castMySQLDDLExpr(tableName+"."+c.Name, c.Check))
		// MariaDB/MySQL's idiom for JSON columns is LONGTEXT + CHECK(JSON_VALID(col)).
		// PG has no JSON_VALID function; the clean equivalent is a native JSONB
		// column with no CHECK needed. Promote and drop the check.
		if isJSONValidCheck(c.Check, c.Name) {
			pg.Type = "JSONB"
			promotedJSON = true
			expls = append(expls, Explanation{
				Object: tableName + "." + c.Name,
				Source: mysqlTypeRepr(c.Type) + " CHECK(JSON_VALID)",
				Target: "JSONB",
				Reason: "MariaDB LONGTEXT + CHECK(JSON_VALID(col)) is the historical JSON idiom. Promoted to native PG JSONB; the CHECK is dropped as jsonb validates on insert.",
				Level:  "info",
			})
			colCheck = ""
		}
		if colCheck != "" {
			if check != "" {
				check = check + " AND (" + colCheck + ")"
			} else {
				check = colCheck
			}
		}
	}
	if check != "" {
		pg.Check = check
	}

	// Per-column COLLATE / CHARSET. parseDataType consumes the inline
	// `[CHARACTER SET x] [COLLATE y]` clause for CHAR/VARCHAR/TEXT and
	// stores it on the type itself; the column-def option loop owns the
	// outer-form clauses (`col TYPE COLLATE …`). Try the column field first,
	// then fall back to the type's.
	colColl, colCharset := c.Collation, c.Charset
	if colColl == "" {
		if t, ok := c.Type.(*ast.CharType); ok {
			colColl, colCharset = t.Collation, t.Charset
		} else if t, ok := c.Type.(*ast.TextType); ok {
			colColl, colCharset = t.Collation, t.Charset
		}
	}
	if promotedJSON && (colColl != "" || colCharset != "") {
		// MariaDB's JSON alias is LONGTEXT CHARACTER SET utf8mb4 COLLATE
		// utf8mb4_bin + CHECK(JSON_VALID(col)); the collation only governs
		// byte-wise comparison of the JSON text. The column is now a
		// native jsonb, which is not a collatable type — PG rejects
		// `jsonb COLLATE …` ("collations are not supported by type
		// jsonb"). jsonb compares by value, so the collation is dropped.
		expls = append(expls, Explanation{
			Object: tableName + "." + c.Name,
			Source: collationSource(colColl, colCharset),
			Target: "(none — jsonb is not collatable)",
			Reason: "The source collation only applied to the textual JSON storage. The column was promoted to jsonb, which compares by JSON value and accepts no COLLATE clause, so the collation is dropped.",
			Level:  "info",
		})
		colColl, colCharset = "", ""
	}
	if colColl != "" || colCharset != "" {
		pgColl, note := mapMySQLColumnCollation(colColl, colCharset)
		if pgColl != "" {
			pg.Collation = pgColl
		}
		if note != "" {
			expls = append(expls, Explanation{
				Object: tableName + "." + c.Name,
				Source: collationSource(colColl, colCharset),
				Target: collationTarget(pgColl),
				Reason: note,
				Level:  "info",
			})
		}
	}

	// Explanations
	if tr.Note != "" {
		expls = append(expls, Explanation{
			Object: tableName + "." + c.Name,
			Source: mysqlTypeRepr(c.Type),
			Target: tr.PG,
			Reason: tr.Note,
			Level:  "info",
		})
	}
	if tr.Warning != "" {
		t.warnSev(tableName+"."+c.Name, "type", tr.Warning, tr.WarningSeverity)
	}

	mappings = append(mappings, TypeMapping{
		Object: tableName + "." + c.Name,
		MySQL:  mysqlTypeRepr(c.Type),
		PG:     pg.Type,
		Note:   tr.Note,
	})

	// INVISIBLE column (MySQL 8 / MariaDB 10.3+): kept hidden from `SELECT *`
	// but still selectable by name. PG has no native equivalent — the column is
	// migrated as a normal column. Surface the divergence so apps relying on
	// `SELECT *` not returning it can adjust.
	if c.Invisible {
		expls = append(expls, Explanation{
			Object: tableName + "." + c.Name,
			Source: "INVISIBLE column",
			Target: "(plain column — visible to SELECT *)",
			Reason: "MySQL/MariaDB INVISIBLE columns are excluded from `SELECT *` but still readable by explicit reference. PostgreSQL has no equivalent; the column is migrated as a regular column and will appear in `SELECT *`. Adjust queries or use a view if you relied on the hiding.",
			Level:  "info",
		})
	}

	// COMPRESSED column (MariaDB transparent per-column compression). PG's
	// TOAST compresses out-of-line storage automatically for variable-length
	// types — no explicit setting required. Surface as info so the user knows
	// the storage saving is preserved through a different mechanism.
	if c.Compressed {
		expls = append(expls, Explanation{
			Object: tableName + "." + c.Name,
			Source: "COMPRESSED column",
			Target: "(PG TOAST handles compression transparently)",
			Reason: "MariaDB per-column COMPRESSED requires an explicit attribute; PostgreSQL TOAST compresses oversized variable-length values automatically (default `pglz`, optionally `lz4` via `ALTER TABLE … ALTER COLUMN … SET COMPRESSION lz4`). No DDL change needed for equivalent storage.",
			Level:  "info",
		})
	}

	return pg, expls, mappings
}

// emitDefaultOnNullTrigger creates a PG BEFORE INSERT/UPDATE trigger that
// emulates Oracle's `DEFAULT ON NULL <expr>` clause: when an INSERT (or
// UPDATE) explicitly sets the column to NULL, replace it with the default
// expression. Plain PG DEFAULT only fires when the column is omitted, so
// without this trigger the source's documented fallback is silently
// dropped on every NULL write.
func (t *translator) emitDefaultOnNullTrigger(tbl, col, defaultExpr string) {
	schema := t.opt.TargetSchema
	fnName := fmt.Sprintf("default_on_null_%s_%s", tbl, col)
	body := fmt.Sprintf(`
BEGIN
  IF NEW.%s IS NULL THEN
    NEW.%s := %s;
  END IF;
  RETURN NEW;
END;`, quoteIdent(col), quoteIdent(col), defaultExpr)
	q := pgast.DollarQuote("", body)
	fn := fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.%s() RETURNS trigger LANGUAGE plpgsql AS %s%s%s;`,
		quoteIdent(schema), quoteIdent(fnName), q, body, q)
	trgName := fmt.Sprintf("trg_default_on_null_%s_%s", tbl, col)
	trg := fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT OR UPDATE OF %s ON %s.%s
  FOR EACH ROW EXECUTE FUNCTION %s.%s();`,
		quoteIdent(trgName), quoteIdent(col),
		quoteIdent(schema), quoteIdent(tbl),
		quoteIdent(schema), quoteIdent(fnName))
	t.res.Plan.PostActions = append(t.res.Plan.PostActions, fn, trg)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "table." + tbl + "." + col,
		Source: "DEFAULT ON NULL " + defaultExpr,
		Target: "BEFORE INSERT OR UPDATE trigger that COALESCEs NULL → default",
		Reason: "Oracle's DEFAULT ON NULL fires both when the column is omitted AND when it's explicitly set to NULL. PostgreSQL's plain DEFAULT only fires for omitted columns, so squishy wraps the default in a trigger that catches the explicit-NULL case too.",
		Level:  "info",
	})
}

// emitOnUpdateTrigger creates a PG trigger that emulates MySQL's
// `ON UPDATE CURRENT_TIMESTAMP` clause using the set_updated_at() helper.
func (t *translator) emitOnUpdateTrigger(tbl, col string) {
	schema := quoteIdent(t.opt.TargetSchema)
	fnName := quoteIdent("set_" + tbl + "_" + col)
	fn := fmt.Sprintf(`CREATE OR REPLACE FUNCTION %s.%s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.%s := now();
  RETURN NEW;
END;$$;`, schema, fnName, quoteIdent(col))
	trg := fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE ON %s.%s
  FOR EACH ROW EXECUTE FUNCTION %s.%s();`,
		quoteIdent("trg_"+tbl+"_"+col), schema, quoteIdent(tbl),
		schema, fnName)
	t.res.Plan.PostActions = append(t.res.Plan.PostActions, fn, trg)
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

func (t *translator) translateView(s *ast.CreateView) {
	name := s.View.Name
	// Oracle stores unquoted identifiers in uppercase. The rest of the
	// pipeline (tables, columns, params) lowercases them so that the PG-side
	// schema matches the convention used by `mig.sales`, `mig.costs`, etc.
	// Without this the view ends up as mig."PROFITS" while its referenced
	// tables are mig.sales — the SELECT body still resolves but every caller
	// must quote the view name, which breaks `validate` and surprises users.
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	// Oracle's `CREATE VIEW name (col1, col2, …) AS …` exports column names
	// double-quoted (DBMS_METADATA always quotes idents), so what was
	// canonical case-insensitive on the source side becomes a CASE-SENSITIVE
	// quoted identifier on PG once the AST writer re-emits the column list.
	// Other Oracle pipeline objects (tables, columns, params) are normalised
	// to lowercase via normalizeOracleIdent so a downstream `p.product_id`
	// reference works without quoting; do the same for the view's column
	// list. Otherwise dependent views (e.g. bombay_inventory referencing
	// products.product_id) fail with `column p.product_id does not exist`.
	cols := s.Columns
	if dialects.IsOracle(t.opt.SourceKind) {
		cols = make([]string, len(s.Columns))
		for i, c := range s.Columns {
			cols[i] = normalizeOracleIdent(c)
		}
	}
	// Object-view positional binding: when the source view is `OF
	// <type_name>`, Oracle binds each SELECT column positionally to the
	// type's attributes. PG has no such binding — the column names come
	// straight from the SELECT, which (for `ROW(...)::type` casts and
	// multi-arg expressions) gives unhelpful auto-names like `row` or the
	// function name. Pull the attribute list from the OBJECT type
	// registry and use it as the view's explicit column list so callers
	// see the same names they'd see on Oracle.
	if dialects.IsOracle(t.opt.SourceKind) && len(cols) == 0 && s.OfType != "" {
		if attrs := t.flattenOfTypeAttrs(s.OfType); len(attrs) > 0 {
			cols = make([]string, len(attrs))
			for i, a := range attrs {
				cols[i] = normalizeOracleIdent(a.Name)
			}
		}
	}
	var (
		rewritten string
		refs      []string
		reason    string
		level     = "info"
	)
	switch {
	case dialects.IsOracle(t.opt.SourceKind):
		// Oracle view bodies still go through the Oracle text passes
		// (LISTAGG → string_agg, NVL → COALESCE, SYSDATE → …) over the
		// captured source text. Moving them onto the typed AST is a
		// follow-up; the MySQL lexer is no longer involved here.
		rewritten = rewriteOracleExpr(s.SelectBody)
		// Rewrite Oracle composite-type constructor calls (`warehouse_typ(
		// w.warehouse_id, w.warehouse_name, w.location_id)`) into the PG
		// `ROW(...)::"mig"."<type>"` form. Without this the CREATE VIEW
		// fails with `function warehouse_typ(...) does not exist` because
		// PG composite types don't double as constructor functions.
		rewritten = rewriteOracleCompositeConstructors(rewritten, t.userTypes, t.opt.TargetSchema)
		// Object-relational rewrites: `MAKE_REF(view, key)` collapses to
		// just the key value (PG has no REF type, so we keep the
		// observable identity), `DEREF(expr)` collapses to expr, and
		// `CAST(MULTISET(SELECT …) AS list_typ)` becomes
		// `ARRAY(SELECT ROW(t.*)::"mig"."<elem>" FROM (…) t)` for object
		// collections or `ARRAY(SELECT col FROM …)` for scalar collections.
		rewritten = rewriteOracleMakeRef(rewritten)
		rewritten = rewriteOracleDeref(rewritten)
		rewritten = rewriteOracleMultisetCast(rewritten, t.userTypes)
		// Oracle's `c.cust_address.country_id` (composite-attribute access
		// inside a SELECT) needs the PG-mandatory parens:
		// `(c.cust_address).country_id`. Apply for every column we know
		// the migration emitted with a composite type.
		rewritten = rewriteOracleCompositeAttrAccess(rewritten, t.compositeColumnNames())
		// DBMS_METADATA appends `WITH READ ONLY` to view bodies; PG has no
		// equivalent (read-only is enforced via privileges or rules). Strip
		// it. `WITH CHECK OPTION` is also Oracle-specific in this position;
		// PG models it via `CREATE VIEW … WITH CHECK OPTION` on the view
		// statement, not inside the SELECT body, so strip it too.
		rewritten = stripOracleViewTrailers(rewritten)
		// Oracle's `(+)` outer-join syntax must be rewritten into ANSI
		// LEFT/RIGHT JOIN before PG can parse it. The rewriter restructures
		// FROM/WHERE in-place; on success it returns the ANSI-form body, on
		// failure it returns the original (which then surfaces as a parse
		// error downstream rather than being silently miscompiled).
		if hasOuterJoinPlus(rewritten) {
			rewritten = rewriteOraclePlusOuterJoins(rewritten)
		}
		reason = "View body translated by the Oracle expression rewriter; review function usage."
	case s.Select != nil:
		// MySQL / MariaDB: the dialect parser typed the body. Rewrite
		// the MySQL idioms on the AST (GROUP_CONCAT → string_agg,
		// JSON_EXTRACT paths, bare JOIN → CROSS JOIN, INTERVAL, <=>, …)
		// and render it with the PG writer.
		sel := rewriteMySQLSelect(s.Select)
		// Calls to the migrated stored functions: cast the arguments
		// to the parameter types, as MySQL converts them (see
		// mysql_call_casts.go).
		sel, callDiags := castMySQLCallArgsInSelect(sel, t.mysqlSigs)
		for _, d := range callDiags {
			t.warn("view."+name, "view.call_args", d)
		}
		rewritten = pgast.WriteSelectStmt(sel)
		refs = collectTableRefs(sel)
		if refs == nil {
			// Typed body that reads no relation: keep References
			// non-nil so the planner trusts it instead of falling back
			// to the text token walk.
			refs = []string{}
		}
		if labels := mysqlResidualIdioms(sel); len(labels) > 0 {
			t.warn("view."+name, "view.functions",
				"view uses MySQL-specific functions the translator could not rewrite ("+
					strings.Join(labels, "; ")+"); manual review required")
		}
		reason = "View body parsed and translated (MySQL idioms rewritten by AST passes)."
	default:
		// No typed body: the MySQL parser failed on it, or the source
		// dialect (DB2) does not type view bodies. Copy the source text
		// verbatim and say so — never pass it through silently.
		rewritten = s.SelectBody
		// A real parse failure is blocking; a dialect that never types
		// view bodies (DB2 today) is surfaced as info so every DB2 view
		// does not gate the run — the body is the source's own SQL.
		cause := s.SelectParseError
		sev := SeverityBlocking
		if cause == "" {
			cause = "no typed SELECT for source kind " + string(t.opt.SourceKind)
			if t.opt.SourceKind != "" && !dialects.IsMySQLFamily(t.opt.SourceKind) {
				sev = SeverityInfo
			}
		}
		t.warnSev("view."+name, "view.parse",
			"view body could not be parsed ("+cause+"); copied verbatim — manual review required", sev)
		reason = "View body could not be parsed and is copied verbatim; manual review required."
		level = "warn"
	}
	node := &pgast.CreateView{
		Schema:      t.opt.TargetSchema,
		Name:        name,
		Columns:     cols,
		Body:        rewritten,
		CheckOption: s.CheckOption,
		Security:    s.SQLSecurity,
	}
	t.res.Plan.Views = append(t.res.Plan.Views, PGView{
		Schema: t.opt.TargetSchema, Name: name,
		SelectBody: s.SelectBody, CheckOption: s.CheckOption,
		Security:   s.SQLSecurity,
		DDL:        pgast.Write([]pgast.Stmt{node}),
		References: refs,
	})
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "view." + name,
		Source: "CREATE VIEW",
		Target: "CREATE OR REPLACE VIEW",
		Reason: reason,
		Level:  level,
	})
}

// ---------------------------------------------------------------------------
// Triggers
// ---------------------------------------------------------------------------

func (t *translator) translateTrigger(s *ast.CreateTrigger) {
	// Oracle system triggers (BEFORE/AFTER CREATE/ALTER/DROP/LOGON/…) attach
	// to ON DATABASE / ON SCHEMA, not a table. PG has event triggers but
	// the firing semantics differ enough that auto-translation would
	// silently miscompile (e.g. Oracle SERVERERROR → PG ddl_command_end is
	// NOT equivalent). Surface a blocking prereq with PG event-trigger
	// guidance and skip the rest of the translation pipeline.
	if s.SystemTrigger {
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      "trigger." + s.Name,
			Title:       "Reimplement Oracle system trigger " + s.Name + " as a PG event trigger",
			Description: "The Oracle dump contains a system trigger on " + s.SystemEvent + " (scope: " + s.SystemScope + "). PostgreSQL has CREATE EVENT TRIGGER which fires on a similar set of DDL events but the firing semantics, available context information, and security model differ — auto-translation would silently miscompile the body.",
			Remediation: `For DDL events (CREATE/ALTER/DROP/TRUNCATE), the closest PG fit is:
  CREATE OR REPLACE FUNCTION ` + s.Name + `_fn() RETURNS event_trigger AS $$
  BEGIN
    -- Reimplement the Oracle body here. PG exposes:
    --   tg_event   ('ddl_command_start','ddl_command_end','sql_drop','table_rewrite')
    --   tg_tag     (the verb, e.g. 'CREATE TABLE')
    --   pg_event_trigger_ddl_commands() / pg_event_trigger_dropped_objects()
  END;
  $$ LANGUAGE plpgsql;
  CREATE EVENT TRIGGER ` + s.Name + ` ON ddl_command_end EXECUTE FUNCTION ` + s.Name + `_fn();

For LOGON/LOGOFF: PG has no equivalent — use connection logging
(log_connections=on) or a connection-pool plugin instead.

For STARTUP/SHUTDOWN/SERVERERROR/SUSPEND/DB_ROLE_CHANGE: no PG counterpart;
move the logic to your operational tooling (systemd unit, healthcheck,
Postgres extension hook).`,
		})
		t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
			Kind: "trigger", Schema: t.opt.TargetSchema, Name: s.Name,
			RawBody: s.Body,
			DDL:     "-- System trigger " + s.Name + " on " + s.SystemEvent + " skipped — see prerequisite for PG event-trigger guidance.\n",
		})
		return
	}

	// Skip triggers whose owning relation isn't part of the migration
	// plan. Oracle inspect intentionally drops object/nested-storage
	// tables (which can't be DBMS_METADATA-dumped or relationally
	// translated), but those tables can still own auto-generated
	// infrastructure triggers (XML DB's `*$xd`, advanced-queue triggers,
	// etc.) — creating those against a non-existent PG table would fail
	// with `relation does not exist`. We also accept views as the owning
	// relation: PG supports CREATE TRIGGER … INSTEAD OF … ON view, which
	// is the natural translation of Oracle's INSTEAD OF triggers on
	// object views (oc_orders, oc_customers, …).
	tblNorm := s.Table.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		tblNorm = normalizeOracleIdent(tblNorm)
	}
	tableInPlan := false
	for _, tab := range t.res.Plan.Tables {
		if tab.Name == tblNorm {
			tableInPlan = true
			break
		}
	}
	viewInPlan := false
	if !tableInPlan {
		for _, v := range t.res.Plan.Views {
			if v.Name == tblNorm {
				viewInPlan = true
				break
			}
		}
	}
	// Oracle XDB-internal triggers (`*$xd`, body uses xdb.xdb_pitrig_pkg)
	// are auto-generated by Oracle when an XML object table is created.
	// They have no PG counterpart — drop them silently. The presence of
	// `xdb.xdb_pitrig_pkg` in the body is the unambiguous tell.
	xdbInternal := strings.Contains(strings.ToLower(s.Body), "xdb.xdb_pitrig_pkg")
	// Triggers on Oracle nested-table columns (`INSTEAD OF INSERT ON
	// NESTED TABLE …`) have no PG counterpart — PG's nested-table model
	// is just an array column, with no per-row trigger semantics.
	nested := s.NestedTableTrigger
	if !tableInPlan && !viewInPlan || xdbInternal || nested {
		reason := "trigger references " + s.Table.Name + " which is not in the migration plan — skipped"
		switch {
		case xdbInternal:
			reason = "Oracle XDB-internal trigger (`xdb.xdb_pitrig_pkg.*`) — auto-generated by Oracle for XML object tables, no PG equivalent. Skipped."
		case nested:
			reason = "Oracle `INSTEAD OF INSERT ON NESTED TABLE` has no PG equivalent (nested-table model is a plain array column with no per-row trigger semantics). Skipped."
		case !tableInPlan && !viewInPlan:
			reason = "trigger references `" + s.Table.Name + "` which is not in the migration plan (object/nested table not exportable) — skipped"
		}
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "trigger." + s.Name,
			Source: "CREATE TRIGGER",
			Target: "-- skipped",
			Reason: reason,
			Level:  "info",
		})
		// Mark the trigger as skipped so the matching ALTER TRIGGER
		// statement (which Oracle emits as a separate `ALTER TRIGGER
		// name ENABLE`) drops to an info-level explanation instead of
		// the unresolved-table blocking prereq.
		t.rememberTrigger(s.Name, skippedTriggerMarker)
		return
	}

	// COMPOUND TRIGGER has no PostgreSQL equivalent — Oracle wraps up to
	// four timing-point sections (BEFORE/AFTER EACH ROW/STATEMENT) under
	// a single declaration. We auto-split into N standalone CREATE
	// TRIGGER statements (one per timing-point section) when the body
	// matches the canonical shape. If the split fails (shared state in
	// the DECLARE preamble, unrecognised section, etc.) we fall back to
	// the manual-review prereq.
	if strings.EqualFold(s.Time, "COMPOUND") {
		if t.tryAutoSplitCompoundTrigger(s) {
			return
		}
		t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
			Kind: "trigger", Schema: t.opt.TargetSchema, Name: s.Name,
			RawBody: s.Body,
			DDL: "-- Compound trigger " + s.Name + " was skipped: PostgreSQL has no compound-trigger\n" +
				"-- equivalent. Split the timing-point sections into N standard triggers\n" +
				"-- (one per BEFORE/AFTER EACH ROW/STATEMENT) and adapt the shared state\n" +
				"-- via a session-scoped table if needed.\n",
		})
		t.warnSev("trigger."+s.Name, "trigger.compound",
			"Oracle COMPOUND TRIGGER has no PG equivalent — skipped; split manually into N triggers",
			SeverityInfo)
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityBlocking,
			Category:    CatManualReview,
			Object:      "trigger." + s.Name,
			Title:       "Split Oracle COMPOUND TRIGGER " + s.Name + " into N PG triggers",
			Description: "Oracle COMPOUND TRIGGER bundles up to four timing-point sections (BEFORE STATEMENT, BEFORE EACH ROW, AFTER EACH ROW, AFTER STATEMENT) plus a shared declaration block under a single declaration. PostgreSQL has no compound trigger — each timing point requires its own CREATE TRIGGER, and shared state has to live somewhere both halves can reach (session-local temp table, GUC, or a per-session counter table).",
			Remediation: `For each timing-point section in the compound body, emit one PG trigger:

  CREATE FUNCTION ` + s.Name + `_before_each_row_fn() RETURNS trigger LANGUAGE plpgsql
  AS $$ … BEFORE EACH ROW body … $$;
  CREATE TRIGGER ` + s.Name + `_before_row BEFORE INSERT OR UPDATE OR DELETE
    ON <table> FOR EACH ROW EXECUTE FUNCTION ` + s.Name + `_before_each_row_fn();

  CREATE FUNCTION ` + s.Name + `_after_each_row_fn() …
  CREATE TRIGGER ` + s.Name + `_after_row AFTER … FOR EACH ROW …;

  CREATE FUNCTION ` + s.Name + `_before_stmt_fn() …
  CREATE TRIGGER ` + s.Name + `_before_stmt BEFORE … FOR EACH STATEMENT …;

For the shared DECLARE block, two patterns work:
  - In-memory: a session-local temp table (CREATE TEMP TABLE … ON COMMIT DROP)
    plus DELETE/INSERT for state writes. Cheap when the trigger fires often.
  - Per-statement: a transition table on the statement-level trigger
    (REFERENCING NEW TABLE AS new_rows) — populates a real relation that the
    AFTER STATEMENT body can iterate.

The compound source body is preserved in the routines plan as a comment so
you can copy/paste each section into the right place.`,
		})
		// Same trick as for the table-not-in-plan branch: record the
		// trigger as skipped so the matching `ALTER TRIGGER name ENABLE`
		// (which DBMS_METADATA emits as a separate statement) doesn't
		// fire its own redundant blocking "resolve the table" prereq.
		t.rememberTrigger(s.Name, skippedTriggerMarker)
		return
	}

	fnName := s.Name + "_fn"
	retRow := t.triggerReturnRow(s, s.Time)
	retStmt := triggerReturnStmt(retRow)

	// Phase 3.8: thread REFERENCING aliases through to the AST visitor
	// orchestrator so the row-alias rename happens on the parsed Idents
	// before pgast translation. The legacy rewriteRowAlias text pass
	// stays as a safety net during the transition window — it's a no-op
	// when the AST visitor already substituted the names.
	pgBody, untranslated, notes, usedAdmin := translateRoutineBodyWithSigs(
		s.Body, t.opt.SourceKind, s.NewAlias, s.OldAlias, "", t.mysqlSigs,
		makeTriggerBareReturnVisitor(retRow),
	)
	pgBody = rewritePackageVarRefs(pgBody, t.packageVars)
	if usedAdmin {
		t.usedAdminpack = true
	}
	// Belt-and-suspenders: text-level row-alias rewrite catches any
	// reference the AST visitor missed (RawExpr-bound text, SQL strings,
	// etc.). Once Phase 5 retires the legacy passes the AST visitor
	// becomes the sole renamer.
	if s.NewAlias != "" && !strings.EqualFold(s.NewAlias, "NEW") {
		pgBody = rewriteRowAlias(pgBody, s.NewAlias, "NEW")
	}
	if s.OldAlias != "" && !strings.EqualFold(s.OldAlias, "OLD") {
		pgBody = rewriteRowAlias(pgBody, s.OldAlias, "OLD")
	}
	// If the incoming body already started with BEGIN/END, preserve it and
	// just append the RETURN statement. Otherwise wrap in BEGIN ... END.
	body := wrapTriggerBody(pgBody, retStmt)

	fn := &pgast.CreateFunction{
		Schema:  t.opt.TargetSchema,
		Name:    fnName,
		Returns: "trigger",
		Body:    body,
	}
	// Oracle reports table names in UPPERCASE (DBMS_METADATA convention) but
	// our CREATE TABLE DDL folds them to lowercase via normalizeOracleTable.
	// The trigger's ON clause must reference the PG-side name, not the Oracle
	// original, or PG will quote-search for "ORDERS" and fail.
	tblName := s.Table.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		tblName = normalizeOracleIdent(tblName)
	}
	// FOR EACH STATEMENT vs FOR EACH ROW: Oracle defaults to STATEMENT-level
	// when the clause is absent. PG defaults to STATEMENT too if FOR EACH is
	// omitted. We pass through the explicit choice when known.
	forEach := ""
	if s.HasForEach {
		if s.ForEachRow {
			forEach = "ROW"
		} else {
			forEach = "STATEMENT"
		}
	}
	// FOLLOWS / PRECEDES ordering is honoured by renaming the PG trigger
	// (see below). The name is settled here, before the CREATE TRIGGER
	// node is built, so the rename lands in the AST instead of being
	// patched into the emitted DDL text.
	pgTrigName := s.Name
	orderRename := ""
	if s.Order == "FOLLOWS" || s.Order == "PRECEDES" {
		if nn := autoRenameForOrder(s.Name, s.OrderRef, s.Order); nn != "" && nn != s.Name {
			orderRename = nn
			pgTrigName = nn
		}
	}
	trg := &pgast.CreateTrigger{
		Name:     pgTrigName,
		Timing:   s.Time,
		Event:    s.Event,
		Schema:   t.opt.TargetSchema,
		Table:    tblName,
		FnName:   fnName,
		ForEach:  forEach,
		WhenCond: s.WhenCond,
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "trigger", Schema: t.opt.TargetSchema, Name: pgTrigName,
		RawBody: s.Body,
		DDL:     pgast.Write([]pgast.Stmt{fn, trg}),
		Table:   tblName, FnName: fnName,
	})
	t.rememberTrigger(s.Name, tblName)
	for _, u := range untranslated {
		t.warn("trigger."+s.Name, "routine.untranslated_construct", u)
	}
	for _, n := range notes {
		t.warnSev("trigger."+s.Name, "routine.translated_with_remarks", n, SeverityInfo)
	}
	if s.Order == "FOLLOWS" || s.Order == "PRECEDES" {
		// Intrinsic PG limitation: PG orders same-event triggers
		// alphabetically by name. We translate Oracle's FOLLOWS/PRECEDES
		// by auto-renaming the dependent trigger so its alphabetical
		// order matches the requested ordering — same firing semantics
		// without forcing the user to do the rename by hand.
		//
		// FOLLOWS R : this trigger must fire AFTER R. Need name > R.
		// PRECEDES R: this trigger must fire BEFORE R. Need name < R.
		if newName := orderRename; newName != "" {
			// The CREATE TRIGGER node above already carries newName.
			// The matching `ALTER TRIGGER <orig> ENABLE` that DBMS_METADATA
			// emits separately can no longer find a trigger under the old
			// name (we renamed it) AND the ENABLE is a no-op anyway since
			// PG creates triggers enabled by default. Mark the original
			// name as skipped so translateAlterTrigger absorbs it as an
			// info-level explanation instead of trying to ALTER TABLE
			// orders ENABLE TRIGGER <orig> — which would (a) fail because
			// the trigger is now named differently, and (b) land in
			// PreActions before the CREATE TABLE for orders.
			t.rememberTrigger(s.Name, skippedTriggerMarker)
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "trigger." + s.Name,
				Source: "Oracle " + s.Order + " " + s.OrderRef,
				Target: "PG trigger renamed to `" + newName + "` to preserve alphabetical ordering",
				Reason: "PostgreSQL fires same-event triggers in alphabetical order; squishy renames the dependent trigger so its alphabetical position matches the Oracle FOLLOWS/PRECEDES intent. The matching ALTER TRIGGER ENABLE is dropped (PG creates triggers enabled by default).",
				Level:  "info",
			})
		} else {
			// Already in the right alphabetical order — just record an
			// info note so the user knows.
			t.warnSev("trigger."+s.Name, "trigger.follows",
				"Oracle "+s.Order+" "+s.OrderRef+" preserved by alphabetical ordering — no rename needed",
				SeverityInfo)
		}
	}
}

// autoRenameForOrder computes a renamed identifier for a trigger that
// has an Oracle FOLLOWS/PRECEDES dependency, so PG's alphabetical
// firing order matches the requested execution order. Returns the
// original name when no rename is needed.
//
//	FOLLOWS  R : name must be > R alphabetically. Prepend "zz_" if not.
//	PRECEDES R : name must be < R alphabetically. Prepend "aa_" if not.
//
// Names are compared and emitted lowercased — Oracle identifiers fold
// to lowercase on the PG side and that's also the order PG uses to
// schedule trigger firing.
func autoRenameForOrder(name, ref, order string) string {
	if ref == "" {
		return name
	}
	curLower := strings.ToLower(name)
	refLower := strings.ToLower(ref)
	switch strings.ToUpper(order) {
	case "FOLLOWS":
		if curLower > refLower {
			return name
		}
		return "zz_" + name
	case "PRECEDES":
		if curLower < refLower {
			return name
		}
		return "aa_" + name
	}
	return name
}

// tryAutoSplitCompoundTrigger attempts to split an Oracle COMPOUND
// TRIGGER body into one PG CREATE TRIGGER per timing-point section.
// Oracle's compound shape is:
//
//	[shared DECLARE block]
//	BEFORE STATEMENT IS BEGIN … END BEFORE STATEMENT;
//	BEFORE EACH ROW  IS BEGIN … END BEFORE EACH ROW;
//	AFTER  EACH ROW  IS BEGIN … END AFTER  EACH ROW;
//	AFTER  STATEMENT IS BEGIN … END AFTER  STATEMENT;
//	END <trigger_name>;
//
// PG models each timing-point as its own CREATE TRIGGER + plpgsql
// function. We extract each section's body, generate one PG trigger per
// section, then call rememberTrigger so the matching `ALTER TRIGGER
// name ENABLE` lands on the new schema instead of firing the
// unresolved-table prereq.
//
// Returns true on a successful split (caller short-circuits and skips
// the legacy blocking prereq path); returns false when the body has a
// non-empty shared DECLARE block (state we can't trivially route
// through PG), or when no recognised section is found.
func (t *translator) tryAutoSplitCompoundTrigger(s *ast.CreateTrigger) bool {
	sections := splitCompoundTriggerSections(s.Body)
	if len(sections) == 0 {
		return false
	}
	// Reject bodies whose preamble has anything other than whitespace and
	// `COMPOUND TRIGGER` — a real DECLARE block needs shared state we
	// can't auto-route. The user gets the original blocking prereq with
	// the manual-rewrite guidance.
	preamble := strings.ToUpper(strings.TrimSpace(sections[0].preamble))
	preamble = strings.TrimPrefix(preamble, "COMPOUND TRIGGER")
	preamble = strings.TrimSpace(preamble)
	if preamble != "" {
		return false
	}
	tblName := s.Table.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		tblName = normalizeOracleIdent(tblName)
	}
	for _, sec := range sections {
		fnName := strings.ToLower(s.Name) + "_" + sec.suffix + "_fn"
		retRow := t.triggerReturnRow(s, sec.timing)
		retStmt := triggerReturnStmt(retRow)
		pgBody, untranslated, notes, usedAdmin := translateRoutineBodyWithSigs(
			sec.body, t.opt.SourceKind, "", "", "", t.mysqlSigs,
			makeTriggerBareReturnVisitor(retRow),
		)
		pgBody = rewritePackageVarRefs(pgBody, t.packageVars)
		if usedAdmin {
			t.usedAdminpack = true
		}
		body := wrapTriggerBody(pgBody, retStmt)

		fn := &pgast.CreateFunction{
			Schema:  t.opt.TargetSchema,
			Name:    fnName,
			Returns: "trigger",
			Body:    body,
		}
		forEach := "STATEMENT"
		if sec.eachRow {
			forEach = "ROW"
		}
		trgName := strings.ToLower(s.Name) + "_" + sec.suffix
		trg := &pgast.CreateTrigger{
			Name:    trgName,
			Timing:  sec.timing, // "BEFORE" | "AFTER"
			Event:   s.Event,
			Schema:  t.opt.TargetSchema,
			Table:   tblName,
			FnName:  fnName,
			ForEach: forEach,
		}
		t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
			Kind: "trigger", Schema: t.opt.TargetSchema, Name: trgName,
			RawBody: sec.body,
			DDL:     pgast.Write([]pgast.Stmt{fn, trg}),
			Table:   tblName, FnName: fnName,
		})
		for _, u := range untranslated {
			t.warn("trigger."+s.Name+"."+sec.suffix, "routine.untranslated_construct", u)
		}
		for _, n := range notes {
			t.warnSev("trigger."+s.Name+"."+sec.suffix, "routine.translated_with_remarks", n, SeverityInfo)
		}
	}
	// Mark the original trigger name as skipped so that the matching
	// `ALTER TRIGGER trg_compound ENABLE` (emitted as a separate
	// statement by DBMS_METADATA) doesn't try to enable a trigger that
	// no longer exists under that name — the auto-split renamed each
	// section to `<orig>_<section>`. PG triggers are enabled by default
	// after CREATE, so the ALTER is a semantic no-op anyway; absorbing
	// it as an info-level explanation is the right call.
	t.rememberTrigger(s.Name, skippedTriggerMarker)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "trigger." + s.Name,
		Source: "Oracle COMPOUND TRIGGER",
		Target: fmt.Sprintf("%d standalone PG triggers (one per timing-point section)", len(sections)),
		Reason: "Oracle COMPOUND TRIGGER auto-split into N CREATE TRIGGER statements — each timing-point section (BEFORE/AFTER STATEMENT/EACH ROW) becomes its own PG trigger function on the same table. No shared DECLARE state in this trigger, so the split is semantics-preserving.",
		Level:  "info",
	})
	return true
}

// compoundSection is one timing-point block extracted from an Oracle
// COMPOUND TRIGGER body.
type compoundSection struct {
	timing   string // "BEFORE" | "AFTER"
	eachRow  bool   // true for EACH ROW, false for STATEMENT
	suffix   string // "before_stmt" | "before_row" | "after_row" | "after_stmt"
	body     string // the BEGIN … END section content (raw PL/SQL)
	preamble string // text from the start of the trigger body up to the
	// first section header (only populated on the first
	// element so the caller can validate emptiness — the
	// shared DECLARE block lives here).
}

// splitCompoundTriggerSections walks the trigger body looking for the
// canonical timing-point sections and returns one entry per match. The
// returned slice is empty when the body doesn't follow Oracle's
// compound-trigger shape.
func splitCompoundTriggerSections(body string) []compoundSection {
	if body == "" {
		return nil
	}
	upper := strings.ToUpper(body)
	type hit struct {
		start, after int
		timing       string
		eachRow      bool
		suffix       string
	}
	var hits []hit
	headers := []struct {
		keyword string
		timing  string
		eachRow bool
		suffix  string
	}{
		{"BEFORE STATEMENT IS", "BEFORE", false, "before_stmt"},
		{"BEFORE EACH ROW IS", "BEFORE", true, "before_row"},
		{"AFTER EACH ROW IS", "AFTER", true, "after_row"},
		{"AFTER STATEMENT IS", "AFTER", false, "after_stmt"},
	}
	for _, h := range headers {
		// Allow extra whitespace between keywords by collapsing the
		// header to a regex-like scan: find each token in order.
		idx := indexHeaderSequence(upper, h.keyword)
		if idx < 0 {
			continue
		}
		hits = append(hits, hit{
			start:   idx,
			after:   idx + headerKeywordLen(upper, idx, h.keyword),
			timing:  h.timing,
			eachRow: h.eachRow,
			suffix:  h.suffix,
		})
	}
	if len(hits) == 0 {
		return nil
	}
	// Sort by start offset so the first hit also bounds the preamble.
	sort.Slice(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
	preamble := body[:hits[0].start]
	out := make([]compoundSection, 0, len(hits))
	for i, h := range hits {
		// The body of section i runs from after the header up to the
		// matching `END BEFORE/AFTER STATEMENT/EACH ROW;`. We could
		// rely on the next header start, but trailing semicolons and
		// the closing `END <name>;` need explicit handling. Find the
		// END-of-section marker by scanning for `END` followed by the
		// same timing/scope keywords as the header.
		endMarker := strings.ToUpper(strings.Replace(headers[indexOfHeader(headers, h.suffix)].keyword, " IS", "", 1))
		// scan from after the header for `END <endMarker>;`
		body0 := h.after
		bodyEnd := -1
		j := h.after
		for j < len(body) {
			// skip strings
			if body[j] == '\'' {
				j++
				for j < len(body) && body[j] != '\'' {
					j++
				}
				if j < len(body) {
					j++
				}
				continue
			}
			if matchKeywordAt(upper, "END", j) {
				k := j + len("END")
				for k < len(body) && (body[k] == ' ' || body[k] == '\t' || body[k] == '\r' || body[k] == '\n') {
					k++
				}
				if k+len(endMarker) <= len(upper) && upper[k:k+len(endMarker)] == endMarker {
					bodyEnd = j
					break
				}
			}
			j++
		}
		if bodyEnd < 0 {
			// Malformed section — bail out.
			return nil
		}
		secBody := strings.TrimSpace(body[body0:bodyEnd])
		secBody = strings.TrimPrefix(secBody, "BEGIN")
		secBody = strings.TrimSpace(secBody)
		sec := compoundSection{
			timing:  h.timing,
			eachRow: h.eachRow,
			suffix:  h.suffix,
			body:    "BEGIN\n" + secBody + "\nEND;",
		}
		if i == 0 {
			sec.preamble = preamble
		}
		out = append(out, sec)
	}
	return out
}

// indexOfHeader returns the index of the header descriptor whose suffix
// matches `suffix` — small helper to keep the splitter readable.
func indexOfHeader(headers []struct {
	keyword string
	timing  string
	eachRow bool
	suffix  string
}, suffix string) int {
	for i, h := range headers {
		if h.suffix == suffix {
			return i
		}
	}
	return -1
}

// indexHeaderSequence finds the first whitespace-tolerant occurrence of
// `kw` (a multi-word phrase like "BEFORE EACH ROW IS") in `upper`. The
// match collapses any run of whitespace between the words, so `BEFORE
// \n\t  EACH  ROW   IS` matches `BEFORE EACH ROW IS`. Returns -1 when
// not found.
func indexHeaderSequence(upper, kw string) int {
	words := strings.Fields(kw)
	if len(words) == 0 {
		return -1
	}
	for i := 0; i < len(upper); {
		// find first word as whole word
		k := indexKeyword(upper, words[0], i)
		if k < 0 {
			return -1
		}
		j := k + len(words[0])
		ok := true
		for w := 1; w < len(words); w++ {
			for j < len(upper) && (upper[j] == ' ' || upper[j] == '\t' || upper[j] == '\r' || upper[j] == '\n') {
				j++
			}
			if !matchKeywordAt(upper, words[w], j) {
				ok = false
				break
			}
			j += len(words[w])
		}
		if ok {
			return k
		}
		i = k + len(words[0])
	}
	return -1
}

// headerKeywordLen returns the number of bytes consumed by a multi-word
// header at offset `at` — used to position the cursor at the start of
// the section body after the IS keyword.
func headerKeywordLen(upper string, at int, kw string) int {
	words := strings.Fields(kw)
	if len(words) == 0 {
		return 0
	}
	j := at + len(words[0])
	for w := 1; w < len(words); w++ {
		for j < len(upper) && (upper[j] == ' ' || upper[j] == '\t' || upper[j] == '\r' || upper[j] == '\n') {
			j++
		}
		j += len(words[w])
	}
	return j - at
}

// rewriteRowAlias replaces every word-boundary occurrence of `from` (case-
// insensitive) with `to` in a trigger body. Used to map Oracle's
// `REFERENCING NEW AS x OLD AS y` aliases back to PG's fixed NEW/OLD
// pseudorecord names. The substitution preserves quoted-string contents
// and existing identifiers that merely contain `from` as a substring.
func rewriteRowAlias(body, from, to string) string {
	if from == "" || strings.EqualFold(from, to) {
		return body
	}
	upper := strings.ToUpper(body)
	upperFrom := strings.ToUpper(from)
	var b strings.Builder
	b.Grow(len(body))
	inSingle := false
	for i := 0; i < len(body); {
		c := body[i]
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(body) && body[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if c == '\'' {
			b.WriteByte(c)
			inSingle = true
			i++
			continue
		}
		if i+len(upperFrom) <= len(body) && upper[i:i+len(upperFrom)] == upperFrom {
			leftOK := i == 0 || !isIdentChar(body[i-1])
			rightOK := i+len(upperFrom) == len(body) || !isIdentChar(body[i+len(upperFrom)])
			if leftOK && rightOK {
				b.WriteString(to)
				i += len(upperFrom)
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// wrapTriggerBody ensures the translated PL/pgSQL is a proper BEGIN ... END
// block and has a trailing RETURN statement (PG trigger functions must
// return NEW or OLD). Early bare `RETURN;` statements are not handled
// here: makeTriggerBareReturnVisitor already replaced them on the parsed
// AST (translateRoutineBodyWithSigs) before the body was rendered.
func wrapTriggerBody(pgBody, retStmt string) string {
	trimmed := strings.TrimSpace(pgBody)
	// If the body is a naked single statement (no BEGIN), wrap it.
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "BEGIN") {
		return fmt.Sprintf("BEGIN\n  %s\n  %s\nEND;", trimmed, retStmt)
	}
	// Strip trailing END/END;/END <kw> so we can insert the RETURN before
	// the closing END. We scan backward over trailing whitespace, optional
	// trailing ';' and inter-token whitespace, then check for the keyword
	// END preceded by a non-identifier byte (so we do not match e.g. `LEGEND`).
	if cut := findTrailingEnd(trimmed); cut >= 0 {
		inner := strings.TrimSpace(trimmed[:cut])
		return fmt.Sprintf("%s\n  %s\nEND;", inner, retStmt)
	}
	return fmt.Sprintf("%s\n  %s", trimmed, retStmt)
}

// findTrailingEnd returns the byte offset of the trailing `END[;]` keyword in
// s, or -1 when there is none. Replacement for the previous regex
// `(?i)\bEND\s*;?\s*$`. Whitespace and an optional trailing semicolon after
// END are tolerated and excluded from the returned offset's tail content.
func findTrailingEnd(s string) int {
	i := len(s)
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '\r' || s[i-1] == '\n') {
		i--
	}
	if i > 0 && s[i-1] == ';' {
		i--
		for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '\r' || s[i-1] == '\n') {
			i--
		}
	}
	if i < 3 {
		return -1
	}
	tail := s[i-3 : i]
	if !strings.EqualFold(tail, "END") {
		return -1
	}
	if i-3 > 0 && isIdentByte(s[i-4]) {
		return -1
	}
	return i - 3
}

// ---------------------------------------------------------------------------
// Procedures / Functions
// ---------------------------------------------------------------------------

func (t *translator) translateProcedure(s *ast.CreateProcedure) {
	sig := pgProcSignature(s.Params, false, t.caps(), t.opt.SourceKind)
	pgBody, untranslated, notes, usedAdmin := translateRoutineBodyWithSigs(s.Body, t.opt.SourceKind, "", "", t.opt.TargetSchema, t.mysqlSigs, nil)
	pgBody = rewritePackageVarRefs(pgBody, t.packageVars)
	if usedAdmin {
		t.usedAdminpack = true
	}
	body := wrapProcedureBody(pgBody)

	node := &pgast.CreateProcedure{
		Schema:   t.opt.TargetSchema,
		Name:     s.Name,
		Params:   sig,
		Security: s.Characteristics.SQLSecurity,
		Body:     body,
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "procedure", Schema: t.opt.TargetSchema, Name: s.Name,
		Signature: sig, Security: s.Characteristics.SQLSecurity,
		RawBody: s.Body,
		DDL:     pgast.Write([]pgast.Stmt{node}),
	})
	for _, u := range untranslated {
		t.warn("procedure."+s.Name, "routine.untranslated_construct", u)
	}
	for _, n := range notes {
		t.warnSev("procedure."+s.Name, "routine.translated_with_remarks", n, SeverityInfo)
	}
}

// wrapProcedureBody ensures the translated text is a proper BEGIN ... END
// block; if the body was already a block, returns it unchanged.
func wrapProcedureBody(pgBody string) string {
	trimmed := strings.TrimSpace(pgBody)
	if strings.HasPrefix(strings.ToUpper(trimmed), "BEGIN") {
		return trimmed
	}
	if trimmed == "" {
		return "BEGIN\n  NULL;\nEND;"
	}
	return fmt.Sprintf("BEGIN\n  %s\nEND;", trimmed)
}

func (t *translator) translateFunction(s *ast.CreateFunction) {
	sig := pgProcSignature(s.Params, true, t.caps(), t.opt.SourceKind)
	ret := MapType(t.opt.SourceKind, s.Returns, "ret", t.caps()).PG
	vol := "VOLATILE"
	switch {
	case s.Characteristics.SQLDataAccess == "NO SQL" && s.Characteristics.Deterministic:
		vol = "IMMUTABLE"
	case s.Characteristics.SQLDataAccess == "READS SQL DATA":
		vol = "STABLE"
	case s.Characteristics.Deterministic && s.Characteristics.SQLDataAccess == "":
		vol = "IMMUTABLE"
	}
	pgBody, untranslated, notes, usedAdmin := translateRoutineBodyWithSigs(s.Body, t.opt.SourceKind, "", "", t.opt.TargetSchema, t.mysqlSigs, nil)
	pgBody = rewritePackageVarRefs(pgBody, t.packageVars)
	if usedAdmin {
		t.usedAdminpack = true
	}
	body := wrapProcedureBody(pgBody) // same wrapper logic

	node := &pgast.CreateFunction{
		Schema:   t.opt.TargetSchema,
		Name:     s.Name,
		Params:   sig,
		Returns:  ret,
		Volatile: vol,
		Security: s.Characteristics.SQLSecurity,
		Body:     body,
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "function", Schema: t.opt.TargetSchema, Name: s.Name,
		Signature: sig, Returns: ret, Volatile: vol,
		Security: s.Characteristics.SQLSecurity, RawBody: s.Body,
		DDL: pgast.Write([]pgast.Stmt{node}),
	})
	for _, u := range untranslated {
		t.warn("function."+s.Name, "routine.untranslated_construct", u)
	}
	for _, n := range notes {
		t.warnSev("function."+s.Name, "routine.translated_with_remarks", n, SeverityInfo)
	}
}

// ---------------------------------------------------------------------------
// Events → pg_cron suggestion
// ---------------------------------------------------------------------------

func (t *translator) translateEvent(s *ast.CreateEvent) {
	cronExpr := mysqlEveryToCron(s.EveryN, s.EveryUnit)

	var snippet string
	switch s.ScheduleKind {
	case "EVERY":
		body := " " + strings.TrimSpace(s.Body) + " "
		q := pgast.DollarQuote("", body)
		snippet = fmt.Sprintf("SELECT cron.schedule(%s, %s, %s%s%s);",
			sqlString(s.Name), sqlString(cronExpr), q, body, q)
	case "AT":
		// one-shot: schedule now() + small delay as-is — pg_cron doesn't
		// natively support one-shot; user should adjust.
		body := " " + strings.TrimSpace(s.Body) + " "
		q := pgast.DollarQuote("", body)
		snippet = fmt.Sprintf("-- one-shot MySQL EVENT %s AT %s\nSELECT cron.schedule(%s, '<cron expr>', %s%s%s);",
			s.Name, s.At, sqlString(s.Name), q, body, q)
	}

	if t.caps().HasPgCron && s.ScheduleKind == "EVERY" {
		// Schedule it for real — the create_routine step will execute this.
		t.res.Plan.Events = append(t.res.Plan.Events, PGEvent{
			Name: s.Name, PgCron: snippet, Comment: s.Comment,
		})
		t.res.Plan.PostActions = append(t.res.Plan.PostActions, snippet)
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "event." + s.Name,
			Source: "CREATE EVENT",
			Target: "cron.schedule('" + cronExpr + "')",
			Reason: "pg_cron is installed on target; the MySQL EVENT is scheduled automatically.",
			Level:  "info",
		})
		return
	}

	// pg_cron IS installed and schedule is AT (one-shot): emit a self-firing
	// + self-unscheduling DO block. PG evaluates the AT expression at run
	// time, derives the cron expression from it, schedules the job, and the
	// job's body unschedules itself after the first fire.
	if t.caps().HasPgCron && s.ScheduleKind == "AT" {
		// The AT expression is typed by the MySQL parser; rewrite its
		// idioms (CURRENT_TIMESTAMP, INTERVAL n UNIT, DATE_ADD, …) on
		// the AST and render it with the PG writer. An expression the
		// parser could not type is copied verbatim and flagged.
		var atExpr string
		if s.AtExpr != nil {
			at, callDiags := castMySQLCallArgsInExpr(rewriteMySQLExpr(s.AtExpr), t.mysqlSigs)
			for _, d := range callDiags {
				t.warn("event."+s.Name, "event.call_args", d)
			}
			atExpr = pgast.WriteExpr(at)
		} else {
			atExpr = s.At
			t.warn("event."+s.Name, "event.at",
				"ON SCHEDULE AT expression could not be parsed; copied verbatim")
		}
		body := strings.TrimSpace(s.Body)
		if body == "" {
			body = "-- empty body"
		}
		job := fmt.Sprintf(" %s; PERFORM cron.unschedule(%s); ", body, sqlString(s.Name))
		jq := pgast.DollarQuote("job", job)
		do := fmt.Sprintf(`
DECLARE
  fire_at   TIMESTAMPTZ := %s;
  cron_expr TEXT := to_char(fire_at AT TIME ZONE 'UTC',
                            'MI FMHH24 FMDD FMMM') || ' *';
BEGIN
  PERFORM cron.schedule(%s, cron_expr,
    %s%s%s);
END
`, atExpr, sqlString(s.Name), jq, job, jq)
		dq := pgast.DollarQuote("do", do)
		selfScheduling := "DO " + dq + do + dq + ";"

		t.res.Plan.Events = append(t.res.Plan.Events, PGEvent{
			Name: s.Name, PgCron: selfScheduling, Comment: s.Comment,
		})
		t.res.Plan.PostActions = append(t.res.Plan.PostActions, selfScheduling)
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "event." + s.Name,
			Source: "CREATE EVENT ... ON SCHEDULE AT " + s.At,
			Target: "DO block: schedule at computed cron expression, job body unschedules itself after firing",
			Reason: "pg_cron has no native one-shot mode, but a self-unscheduling wrapper simulates it faithfully: the body runs once at the target time, then removes its own cron entry.",
			Level:  "info",
		})
		return
	}

	// pg_cron missing or one-shot event: keep as prerequisite for the user.
	t.res.Plan.Events = append(t.res.Plan.Events, PGEvent{
		Name: s.Name, PgCron: snippet, Comment: s.Comment,
	})
	if !t.caps().HasPgCron {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "event." + s.Name,
			Source: "CREATE EVENT",
			Target: "pg_cron snippet (extension missing)",
			Reason: "MySQL EVENT scheduler has no PG counterpart. Install pg_cron and apply the provided snippet.",
			Level:  "warn",
		})
		t.warn("event."+s.Name, "event.pg_cron_required",
			"pg_cron extension not installed — event deferred; snippet provided for manual scheduling")
		return
	}
	// pg_cron IS installed but this is an AT (one-shot) event, which pg_cron
	// doesn't model natively. Distinguish from the "not installed" case so
	// the checklist remediation stays accurate.
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "event." + s.Name,
		Source: "CREATE EVENT ... ON SCHEDULE AT",
		Target: "manual cron.schedule with one-shot semantics",
		Reason: "pg_cron is installed but does not natively support one-shot AT schedules. Review the suggested snippet and adjust the cron expression for your desired fire time.",
		Level:  "warn",
	})
	t.warn("event."+s.Name, "event.one_shot",
		"one-shot MySQL EVENT AT ... requires manual cron expression in pg_cron")
}

// ---------------------------------------------------------------------------
// CREATE SEQUENCE (MariaDB 10.3+ / Oracle)
// ---------------------------------------------------------------------------

// translateSequence emits a Postgres CREATE SEQUENCE pre-action mirroring the
// source options. PG and MariaDB share the same option vocabulary (INCREMENT,
// MINVALUE / NO MINVALUE, MAXVALUE / NO MAXVALUE, START, CACHE, CYCLE), so the
// mapping is largely 1:1. PG has no `OR REPLACE` for sequences — when the
// source uses it we emit a `DROP SEQUENCE IF EXISTS` first to preserve the
// "replace" semantics.
func (t *translator) translateSequence(s *ast.CreateSequence) {
	// Always materialise the sequence in the target schema (`mig` by
	// default). Preserving the source-side schema (e.g. Oracle's `HR`)
	// would emit `CREATE SEQUENCE "HR".… ` against a Postgres database
	// that has no `HR` schema, which is what made the Oracle HR smoke
	// fail with `schema "HR" does not exist`. Sequence names are unique
	// per schema, so dropping the source qualifier is always correct.
	qname := fmt.Sprintf("%s.%s",
		quoteIdent(t.opt.TargetSchema), quoteIdent(s.Name))

	if s.OrReplace {
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("DROP SEQUENCE IF EXISTS %s;", qname))
	}

	var b strings.Builder
	b.WriteString("CREATE ")
	if s.Temporary {
		b.WriteString("TEMPORARY ")
	}
	b.WriteString("SEQUENCE ")
	if s.IfNotExists || s.OrReplace {
		// IF NOT EXISTS is harmless under OR REPLACE — we just dropped it.
		b.WriteString("IF NOT EXISTS ")
	}
	b.WriteString(qname)
	if s.HasIncr {
		fmt.Fprintf(&b, " INCREMENT BY %d", s.Increment)
	}
	switch {
	case s.NoMin:
		b.WriteString(" NO MINVALUE")
	case s.HasMin:
		fmt.Fprintf(&b, " MINVALUE %d", s.MinValue)
	}
	switch {
	case s.NoMax:
		b.WriteString(" NO MAXVALUE")
	case s.HasMax:
		fmt.Fprintf(&b, " MAXVALUE %d", s.MaxValue)
	}
	if s.HasStart {
		fmt.Fprintf(&b, " START WITH %d", s.Start)
	}
	switch {
	case s.NoCache:
		// PG has no NO CACHE — CACHE 1 is the closest equivalent (the per-
		// session preallocation window is one value, i.e. effectively no cache).
		b.WriteString(" CACHE 1")
	case s.HasCache:
		fmt.Fprintf(&b, " CACHE %d", s.Cache)
	}
	if s.HasCycle {
		if s.Cycle {
			b.WriteString(" CYCLE")
		} else {
			b.WriteString(" NO CYCLE")
		}
	}
	b.WriteString(";")
	t.res.Plan.PreActions = append(t.res.Plan.PreActions, b.String())
	t.sequenceNames = append(t.sequenceNames, s.Name)

	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "sequence." + s.Name,
		Source: "CREATE SEQUENCE",
		Target: "PG CREATE SEQUENCE",
		Reason: "MariaDB and PostgreSQL share the same sequence option vocabulary; the definition maps 1:1 (OR REPLACE is rewritten as DROP IF EXISTS + CREATE).",
		Level:  "info",
	})
	if len(s.IgnoredOptions) > 0 {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "sequence." + s.Name,
			Source: "CREATE SEQUENCE … " + strings.Join(s.IgnoredOptions, " "),
			Target: "(no PG equivalent — option dropped)",
			Reason: "PostgreSQL sequences have no equivalent of the Oracle-only options " + strings.Join(s.IgnoredOptions, ", ") + " (cluster-ordering / RAC affinity / scalable-sequence / sharing model). The bulk of the spec was emitted; these knobs were dropped.",
			Level:  "info",
		})
	}
}

// translateAlterSequence emits a Postgres ALTER SEQUENCE pre-action for
// each Oracle sequence option that has a PG counterpart. Most specs map
// 1:1; the Oracle-only knobs (ORDER/NOORDER/KEEP/NOKEEP/SCALE/NOSCALE/
// SHARD/SHARING/SESSION/GLOBAL) are listed in IgnoredOptions and surface
// as a single info-level explanation. Oracle's plain `ALTER SEQUENCE …
// START WITH N` is rewritten to PG's `RESTART WITH N` since PG ALTER
// SEQUENCE accepts START only at CREATE time.
func (t *translator) translateAlterSequence(s *ast.AlterSequence) {
	schema := s.Schema
	if schema == "" || !dialects.IsOracle(t.opt.SourceKind) {
		// Non-Oracle sources: like translateSequence, the sequence always
		// lives in the target schema — a source database qualifier
		// (MariaDB `db`.`seq`) names no PG schema.
		schema = t.opt.TargetSchema
	}
	if dialects.IsOracle(t.opt.SourceKind) {
		schema = normalizeOracleIdent(schema)
	}
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	qname := fmt.Sprintf("%s.%s", quoteIdent(schema), quoteIdent(name))

	var b strings.Builder
	b.WriteString("ALTER SEQUENCE ")
	b.WriteString(qname)
	wrote := 0
	if s.HasIncr {
		fmt.Fprintf(&b, " INCREMENT BY %d", s.Increment)
		wrote++
	}
	switch {
	case s.NoMin:
		b.WriteString(" NO MINVALUE")
		wrote++
	case s.HasMin:
		fmt.Fprintf(&b, " MINVALUE %d", s.MinValue)
		wrote++
	}
	switch {
	case s.NoMax:
		b.WriteString(" NO MAXVALUE")
		wrote++
	case s.HasMax:
		fmt.Fprintf(&b, " MAXVALUE %d", s.MaxValue)
		wrote++
	}
	if s.HasStart {
		fmt.Fprintf(&b, " START WITH %d", s.Start)
		wrote++
	}
	if s.HasRestart {
		if s.HasStartWith {
			fmt.Fprintf(&b, " RESTART WITH %d", s.StartWith)
		} else {
			b.WriteString(" RESTART")
		}
		wrote++
	}
	switch {
	case s.NoCache:
		b.WriteString(" CACHE 1")
		wrote++
	case s.HasCache:
		fmt.Fprintf(&b, " CACHE %d", s.Cache)
		wrote++
	}
	if s.HasCycle {
		if s.Cycle {
			b.WriteString(" CYCLE")
		} else {
			b.WriteString(" NO CYCLE")
		}
		wrote++
	}
	if wrote == 0 && len(s.IgnoredOptions) == 0 {
		// Nothing actionable in the ALTER — Oracle accepts a no-op `ALTER
		// SEQUENCE name;` (effectively a recompile); PG doesn't, so skip.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "sequence." + name,
			Source: "ALTER SEQUENCE (no spec)",
			Target: "(skipped)",
			Reason: "Oracle accepts a bare `ALTER SEQUENCE name;` to bump its DDL timestamp / recompile dependencies. PostgreSQL has no equivalent and rejects an empty ALTER, so the statement is dropped.",
			Level:  "info",
		})
		return
	}
	if wrote > 0 {
		b.WriteString(";")
		t.res.Plan.PreActions = append(t.res.Plan.PreActions, b.String())
	}

	if len(s.IgnoredOptions) > 0 {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "sequence." + name,
			Source: "ALTER SEQUENCE " + strings.Join(s.IgnoredOptions, " "),
			Target: "(no PG equivalent — option dropped)",
			Reason: "PostgreSQL sequences have no equivalent of the Oracle-only options " + strings.Join(s.IgnoredOptions, ", ") + ". The remaining ALTER specs were translated; these knobs were dropped.",
			Level:  "info",
		})
	}

	if wrote > 0 {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "sequence." + name,
			Source: "ALTER SEQUENCE",
			Target: "PG ALTER SEQUENCE",
			Reason: "Oracle and PostgreSQL share the bulk of the sequence option vocabulary; the supported specs (INCREMENT/MIN/MAX/CACHE/CYCLE/RESTART) map directly. Oracle's plain `START WITH N` on ALTER is rewritten as PG `RESTART WITH N`.",
			Level:  "info",
		})
	}
}

// translateAlterIndex emits a PG ALTER INDEX pre-action for RENAME TO and
// drops every other Oracle action (REBUILD/COMPILE/ENABLE/DISABLE/UNUSABLE/
// VISIBLE/INVISIBLE/COMPRESS/PARTITION-level) with an info-level
// explanation describing why no PG equivalent is emitted.
func (t *translator) translateAlterIndex(s *ast.AlterIndex) {
	schema := s.Schema
	if schema == "" {
		schema = t.opt.TargetSchema
	}
	if dialects.IsOracle(t.opt.SourceKind) {
		schema = normalizeOracleIdent(schema)
	}
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	qname := fmt.Sprintf("%s.%s", quoteIdent(schema), quoteIdent(name))

	if s.Action == "RENAME" && s.NewName != "" {
		newName := s.NewName
		if dialects.IsOracle(t.opt.SourceKind) {
			newName = normalizeOracleIdent(newName)
		}
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("ALTER INDEX %s RENAME TO %s;", qname, quoteIdent(newName)))
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "index." + name,
			Source: "ALTER INDEX … RENAME TO " + s.NewName,
			Target: "PG ALTER INDEX … RENAME TO …",
			Reason: "Oracle and PostgreSQL share the same RENAME-INDEX syntax — the rewrite is direct.",
			Level:  "info",
		})
		return
	}

	reason := alterIndexExplanation(s.Action)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "index." + name,
		Source: "ALTER INDEX … " + s.Action + " " + s.RawTail,
		Target: "(no PG equivalent — dropped)",
		Reason: reason,
		Level:  "info",
	})
}

func alterIndexExplanation(action string) string {
	switch action {
	case "REBUILD":
		return "Oracle REBUILD recreates the B-tree to defragment / move tablespace / change compression. PostgreSQL has no DDL equivalent — REINDEX is a maintenance command (run at the psql prompt or via a separate cron) and does not need to be encoded in the schema migration."
	case "COMPILE":
		return "Oracle COMPILE re-validates the index against its base table. PostgreSQL revalidates indexes on demand at planner time and has no equivalent DDL — the statement is dropped."
	case "ENABLE", "DISABLE":
		return "Oracle indexes can be ENABLED / DISABLED to skip them at planner time. PostgreSQL indexes are always enabled (the planner uses them when costed favourably); use `SET enable_indexscan = off` per session for the same effect or DROP INDEX for permanent removal."
	case "VISIBLE", "INVISIBLE":
		return "Oracle's VISIBLE/INVISIBLE planner-visibility hint has no PostgreSQL counterpart. If you need the same effect, DROP INDEX leaves the table in the same state."
	case "UNUSABLE":
		return "Oracle UNUSABLE marks the index as unusable until rebuilt. PostgreSQL has no such state — the equivalent is DROP INDEX (then re-CREATE when ready)."
	case "COMPRESS", "NOCOMPRESS":
		return "Oracle key-compression for indexes has no direct PG equivalent — PG's btree storage is uncompressed. Consider lowering FILLFACTOR for less waste, or use a partial index if compression was meant to keep cardinality down."
	case "PARTITION":
		return "Oracle partition-level index DDL (ADD/MODIFY/SPLIT/COALESCE/DROP/MOVE PARTITION/SUBPARTITION) is dropped: PostgreSQL declarative partitioning manages child indexes implicitly via the parent partitioned index."
	default:
		return "Oracle ALTER INDEX action with no direct PostgreSQL equivalent — dropped from the migration plan."
	}
}

// translateAlterTrigger maps Oracle's `ALTER TRIGGER name <action>` to its
// PG counterpart. ENABLE/DISABLE → `ALTER TABLE tbl ENABLE/DISABLE TRIGGER
// name` (PG attaches triggers to tables). RENAME TO new → `ALTER TRIGGER
// name ON tbl RENAME TO new`. COMPILE has no PG equivalent (PG re-parses
// trigger functions on every CREATE — no recompile DDL needed) and is
// dropped with an info-level explanation.
//
// The PG syntax requires the table name. We resolve it from the
// translator's triggerTable map (populated by translateTrigger). If the
// trigger isn't in the migration plan (e.g. ALTER TRIGGER on a trigger
// that lives in a different schema or wasn't dumped), we surface a
// manual-review prereq instead of guessing.
func (t *translator) translateAlterTrigger(s *ast.AlterTrigger) {
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	tbl := ""
	if t.triggerTable != nil {
		tbl = t.triggerTable[strings.ToLower(name)]
	}

	if s.Action == "COMPILE" {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "trigger." + name,
			Source: "ALTER TRIGGER … COMPILE",
			Target: "(no PG equivalent — dropped)",
			Reason: "Oracle COMPILE re-validates the trigger function against its base table. PostgreSQL re-parses trigger functions on every CREATE FUNCTION, so there is no equivalent DDL — the statement is dropped.",
			Level:  "info",
		})
		return
	}

	if tbl == skippedTriggerMarker {
		// The matching CREATE TRIGGER was emitted as a no-op (XDB-internal,
		// nested-table INSTEAD OF, owning relation absent from the plan).
		// The ALTER TRIGGER … ENABLE that DBMS_METADATA emits alongside it
		// has nothing to attach to, but it's also not the user's problem
		// — surface as info instead of as a blocking prereq.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "trigger." + name,
			Source: "ALTER TRIGGER " + s.Name + " " + s.Action,
			Target: "(no PG equivalent — dropped alongside CREATE TRIGGER)",
			Reason: "Matching CREATE TRIGGER was already skipped (Oracle XDB-internal trigger, INSTEAD OF on a nested table, or owning relation outside the migration plan). The ALTER TRIGGER side is dropped for the same reason.",
			Level:  "info",
		})
		return
	}
	if tbl == "" {
		// CREATE TRIGGER is not in this dump (different schema, missed
		// during export, etc.). Rather than block the user, emit a
		// runtime DO block that queries `pg_trigger` at apply time to
		// find the owning relation and execute the ALTER. If the
		// trigger doesn't exist either, it logs a NOTICE and exits
		// cleanly — non-blocking by design.
		stmt := emitAlterTriggerRuntimeFallback(s, name, t.opt.TargetSchema)
		if stmt == "" {
			// COMPILE etc. handled earlier; defensive fallthrough to a
			// soft note rather than a blocking prereq.
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "trigger." + name,
				Source: "ALTER TRIGGER " + s.Name + " " + s.Action,
				Target: "(no PG equivalent — dropped)",
				Reason: "Action has no PG analogue and the trigger's owning table couldn't be resolved from the dump.",
				Level:  "info",
			})
			return
		}
		t.res.Plan.PostActions = append(t.res.Plan.PostActions, stmt)
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "trigger." + name,
			Source: "ALTER TRIGGER " + s.Name + " " + s.Action,
			Target: "Runtime DO block (looks up owning table via pg_trigger)",
			Reason: "Le CREATE TRIGGER associé n'est pas dans ce dump, donc squishy ne connaît pas la table propriétaire au plan-time. Un bloc DO interroge pg_trigger à l'apply pour résoudre la relation et exécuter l'ALTER ; si le trigger n'existe pas non plus côté cible, le bloc émet un NOTICE et sort proprement (non bloquant).",
			Level:  "info",
		})
		return
	}

	// PG triggers on views (INSTEAD OF) are always enabled; ENABLE/DISABLE
	// TRIGGER is only valid for tables. If tbl resolves to a view in this
	// migration, drop the ALTER … ENABLE/DISABLE with an info-level
	// explanation rather than emitting DDL that PG rejects with SQLSTATE
	// 42809 ("ALTER action ENABLE TRIGGER cannot be performed on relation").
	if s.Action == "ENABLE" || s.Action == "DISABLE" {
		tblLower := strings.ToLower(tbl)
		for _, v := range t.res.Plan.Views {
			if strings.ToLower(v.Name) == tblLower {
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: "trigger." + name,
					Source: "ALTER TRIGGER " + s.Name + " " + s.Action,
					Target: "(no PG equivalent — INSTEAD OF triggers on views are always enabled)",
					Reason: "PostgreSQL does not support ALTER … ENABLE/DISABLE TRIGGER on a view (SQLSTATE 42809). INSTEAD OF triggers fire whenever the view is written to; there is no enable/disable toggle. The ALTER is dropped — the trigger stays active.",
					Level:  "info",
				})
				return
			}
		}
	}

	tblQ := fmt.Sprintf("%s.%s", quoteIdent(t.opt.TargetSchema), quoteIdent(tbl))
	// Find the trigger's matching routine entry (added by translateTrigger
	// for the prior CREATE TRIGGER). The PGRoutine.Name field carries the
	// exact identifier used when emitting the CREATE TRIGGER — use it
	// verbatim so the ALTER statement quotes the same case-folded name as
	// the CREATE. Mismatched case (`"SECURE_EMPLOYEES"` vs
	// `"secure_employees"`) makes PG raise "trigger does not exist" because
	// quoted identifiers are case-sensitive.
	emitName := name
	routineIdx := -1
	for i := range t.res.Plan.Routines {
		r := &t.res.Plan.Routines[i]
		if r.Kind != "trigger" {
			continue
		}
		if !strings.EqualFold(r.Name, name) {
			continue
		}
		routineIdx = i
		emitName = r.Name
		break
	}

	var stmt string
	switch s.Action {
	case "ENABLE":
		stmt = fmt.Sprintf("ALTER TABLE %s ENABLE TRIGGER %s;", tblQ, quoteIdent(emitName))
	case "DISABLE":
		stmt = fmt.Sprintf("ALTER TABLE %s DISABLE TRIGGER %s;", tblQ, quoteIdent(emitName))
	case "RENAME":
		newName := s.NewName
		if dialects.IsOracle(t.opt.SourceKind) {
			newName = normalizeOracleIdent(newName)
		}
		stmt = fmt.Sprintf("ALTER TRIGGER %s ON %s RENAME TO %s;",
			quoteIdent(emitName), tblQ, quoteIdent(newName))
	}
	if stmt == "" {
		return
	}
	// Attach the ALTER statement to the matching trigger routine's DDL so
	// it lands in the same `create_routine` step as the CREATE TRIGGER it
	// follows (level 5 of the planner DAG — after CREATE TABLE at level 1
	// and FK validation at level 4). If for some reason the trigger is no
	// longer in t.res.Plan.Routines (e.g. translateTrigger emitted it under
	// a different name normalization), fall back to PreActions so the DDL
	// is at least preserved.
	if routineIdx >= 0 {
		r := &t.res.Plan.Routines[routineIdx]
		r.DDL = strings.TrimRight(r.DDL, " \t\r\n") + "\n" + stmt + "\n"
	} else {
		// No matching routine in this dump — the CREATE TRIGGER lives
		// elsewhere or is created at runtime (e.g. by an application
		// maintenance procedure). Wrap in a runtime DO block that
		// no-ops if the trigger doesn't exist, so we don't sink the
		// migration with `relation does not exist` when the static
		// ALTER tries to run before the trigger is created. Lands in
		// PostActions (create_fk step level — still pre-routine, but
		// the DO block is self-resolving via pg_trigger).
		t.res.Plan.PostActions = append(t.res.Plan.PostActions,
			emitAlterTriggerRuntimeFallback(s, name, t.opt.TargetSchema))
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "trigger." + name,
		Source: "ALTER TRIGGER … " + s.Action,
		Target: "PG ALTER TABLE/TRIGGER (" + s.Action + ")",
		Reason: "Oracle's schema-level ALTER TRIGGER is rewritten to PG's table-aware equivalent (PG attaches triggers to tables). Emitted alongside the matching CREATE TRIGGER so it runs after the owning table exists.",
		Level:  "info",
	})
}

// emitAlterTriggerRuntimeFallback returns a self-contained DO block that
// resolves the trigger's owning table via pg_trigger at apply time and
// runs the ALTER. Used when squishy didn't see the matching CREATE
// TRIGGER during translation — the trigger may still exist on the
// target (e.g. provisioned by a previous migration or by hand). The
// block is harmless if the trigger doesn't exist: it emits a NOTICE
// and returns. Returns "" for actions with no PG mapping (COMPILE).
//
// Generated form (for ENABLE, with `mig` as target schema):
//
//	DO $$
//	DECLARE r record;
//	BEGIN
//	  SELECT n.nspname AS schema, c.relname AS tbl
//	    INTO r
//	  FROM pg_trigger t
//	  JOIN pg_class c ON c.oid = t.tgrelid
//	  JOIN pg_namespace n ON n.oid = c.relnamespace
//	  WHERE t.tgname = 'aiu_art' AND NOT t.tgisinternal
//	  LIMIT 1;
//	  IF r IS NULL THEN
//	    RAISE NOTICE 'Trigger % introuvable — ALTER ignoré', 'aiu_art';
//	    RETURN;
//	  END IF;
//	  EXECUTE format('ALTER TABLE %I.%I ENABLE TRIGGER %I', r.schema, r.tbl, 'aiu_art');
//	END $$;
func emitAlterTriggerRuntimeFallback(s *ast.AlterTrigger, name, _targetSchema string) string {
	if s.Action == "COMPILE" {
		return ""
	}
	lower := strings.ToLower(name)
	var execStmt string
	switch s.Action {
	case "ENABLE":
		execStmt = fmt.Sprintf(
			"EXECUTE format('ALTER TABLE %%I.%%I ENABLE TRIGGER %%I', r.schema, r.tbl, %s);",
			sqlString(lower))
	case "DISABLE":
		execStmt = fmt.Sprintf(
			"EXECUTE format('ALTER TABLE %%I.%%I DISABLE TRIGGER %%I', r.schema, r.tbl, %s);",
			sqlString(lower))
	case "RENAME":
		newName := s.NewName
		// Apply the same Oracle-ident normalisation the static path uses.
		newName = strings.ReplaceAll(strings.ToLower(newName), "#", "_")
		execStmt = fmt.Sprintf(
			"EXECUTE format('ALTER TRIGGER %%I ON %%I.%%I RENAME TO %%I', %s, r.schema, r.tbl, %s);",
			sqlString(lower), sqlString(newName))
	default:
		return ""
	}
	body := "\n" +
		"DECLARE r record;\n" +
		"BEGIN\n" +
		"  SELECT n.nspname AS schema, c.relname AS tbl\n" +
		"    INTO r\n" +
		"  FROM pg_trigger t\n" +
		"  JOIN pg_class c ON c.oid = t.tgrelid\n" +
		"  JOIN pg_namespace n ON n.oid = c.relnamespace\n" +
		"  WHERE t.tgname = " + sqlString(lower) + " AND NOT t.tgisinternal\n" +
		"  LIMIT 1;\n" +
		"  IF r IS NULL THEN\n" +
		"    RAISE NOTICE 'Trigger % not found — ALTER skipped', " + sqlString(lower) + ";\n" +
		"    RETURN;\n" +
		"  END IF;\n" +
		"  " + execStmt + "\n" +
		"END "
	q := pgast.DollarQuote("", body)
	return "DO " + q + body + q + ";\n"
}

// alterTriggerHint produces a PG-syntax template for the manual-review
// prerequisite when the trigger's owning table couldn't be auto-resolved.
func alterTriggerHint(s *ast.AlterTrigger) string {
	switch s.Action {
	case "ENABLE":
		return "ALTER TABLE <schema>.<table> ENABLE TRIGGER " + s.Name + ";"
	case "DISABLE":
		return "ALTER TABLE <schema>.<table> DISABLE TRIGGER " + s.Name + ";"
	case "RENAME":
		return "ALTER TRIGGER " + s.Name + " ON <schema>.<table> RENAME TO " + s.NewName + ";"
	}
	return "-- ALTER TRIGGER " + s.Name + " " + s.Action + " (no direct PG mapping)"
}

// translateAlterView drops Oracle's ALTER VIEW (COMPILE / EDITIONABLE /
// NONEDITIONABLE / ADD/MODIFY/DROP CONSTRAINT) with an info-level
// explanation. PostgreSQL's ALTER VIEW only supports RENAME / OWNER / SET
// SCHEMA / SET OPTIONS — none match Oracle's semantics, so re-running the
// CREATE OR REPLACE VIEW from the dump is the correct path.
func (t *translator) translateAlterView(s *ast.AlterView) {
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	reason := alterViewExplanation(s.Action)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "view." + name,
		Source: "ALTER VIEW … " + s.Action,
		Target: "(no PG equivalent — dropped)",
		Reason: reason,
		Level:  "info",
	})
}

func alterViewExplanation(action string) string {
	switch action {
	case "COMPILE":
		return "Oracle COMPILE re-validates the view body against its base tables. PostgreSQL re-resolves view bodies on every CREATE OR REPLACE VIEW and reports invalid references immediately, so there is no equivalent DDL — the statement is dropped."
	case "EDITIONABLE", "NONEDITIONABLE":
		return "Oracle's edition-based redefinition (EBR) has no PostgreSQL equivalent — editioning is an Oracle-specific feature for online application upgrades. The flag is dropped from the migration plan."
	case "CONSTRAINT":
		return "Oracle ALTER VIEW … {ADD|MODIFY|DROP} CONSTRAINT manages declarative-but-unenforced view constraints. PostgreSQL has no corresponding feature; redefine the view via CREATE OR REPLACE VIEW if the constraint metadata matters to your tooling."
	default:
		return "Oracle ALTER VIEW action with no direct PostgreSQL equivalent — dropped from the migration plan."
	}
}

// translateAlterType handles Oracle's ALTER TYPE. COMPILE drops with an
// explanation. ATTRIBUTE evolution (ADD/MODIFY/DROP) emits a blocking
// manual-review prereq because Oracle's object-with-methods type system
// doesn't round-trip cleanly to PG composite types — even when the bare
// ATTRIBUTE syntax matches, dependent triggers/methods/inheritance
// references break under the rewrite.
func (t *translator) translateAlterType(s *ast.AlterType) {
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	if s.Action == "COMPILE" {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + name,
			Source: "ALTER TYPE … COMPILE",
			Target: "(no PG equivalent — dropped)",
			Reason: "Oracle COMPILE re-validates the type body against its dependents. PostgreSQL re-checks composite-type usage at function-creation time, so there is no equivalent DDL — the statement is dropped.",
			Level:  "info",
		})
		return
	}
	t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
		Severity:    SeverityBlocking,
		Category:    CatManualReview,
		Object:      "type." + name,
		Title:       "Reapply Oracle ALTER TYPE manually",
		Description: "The Oracle dump issues 'ALTER TYPE " + s.Name + " " + s.Action + "'. Oracle's object-type system (with member methods, inheritance, and dependent table columns) doesn't round-trip to PostgreSQL composite types — even ATTRIBUTE-only changes break dependent functions and tables under the PG rewrite. squishy emitted the original CREATE TYPE; the post-CREATE evolution must be reapplied by hand.",
		Remediation: `For each Oracle ALTER TYPE … {ADD|MODIFY|DROP} ATTRIBUTE …:
  - PG composite types: ALTER TYPE name ADD/RENAME/DROP ATTRIBUTE …; CASCADE
  - PG cannot ALTER a composite type that's used as a column type if dependent
    rows exist — drop & recreate the table or migrate column data first.
For OVERRIDING METHOD / MEMBER PROCEDURE alterations: rewrite as standalone
PL/pgSQL functions (no methods on PG composite types).`,
	})
}

// translateAlterRoutine drops Oracle's `ALTER {PROCEDURE|FUNCTION|PACKAGE}
// … COMPILE …` with an info-level explanation. PostgreSQL re-parses
// PL/pgSQL function bodies on every CREATE FUNCTION (they're stored as
// text), so there is nothing to recompile after the fact.
func (t *translator) translateAlterRoutine(s *ast.AlterRoutine) {
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	objKind := strings.ToLower(s.Kind)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: objKind + "." + name,
		Source: "ALTER " + s.Kind + " … COMPILE",
		Target: "(no PG equivalent — dropped)",
		Reason: "Oracle COMPILE re-validates the routine body against its dependents and stores the parse tree. PostgreSQL re-parses PL/pgSQL bodies on every CREATE FUNCTION (bodies are stored as text and reparsed at execution time), so there is no equivalent DDL — the statement is dropped.",
		Level:  "info",
	})
}

// translateCreateType maps Oracle's CREATE [OR REPLACE] TYPE to a PG
// composite type when the source is an OBJECT with only attribute
// declarations (no MEMBER FUNCTION/PROCEDURE/MAP/STATIC). Object types
// with methods, VARRAY, and TABLE OF surface a manual-review prereq:
//
//   - OBJECT (no methods)        → CREATE TYPE name AS (col type, …);
//   - OBJECT (with methods)      → blocking prereq (PG composite types
//     have no methods — promote each method to a standalone function)
//   - VARRAY(N) OF elem          → blocking prereq (PG arrays have no
//     declared maximum cardinality nor a stored "named array type")
//   - TABLE OF elem              → blocking prereq (similar — PG arrays
//     are anonymous; for true variable-length collections use plain
//     `<elem>[]` directly on the column / parameter)
func (t *translator) translateCreateType(s *ast.CreateType) {
	// CREATE TYPE always lands in the target migration schema — the source
	// schema (e.g. "OE") doesn't exist on the PG side. Tables already follow
	// this rule; without doing the same here, the emitted DDL referenced
	// "oe"."actions_t" etc. and failed at apply time with `schema "oe" does
	// not exist`.
	schema := t.opt.TargetSchema
	if dialects.IsOracle(t.opt.SourceKind) {
		schema = normalizeOracleIdent(schema)
	}
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	qname := fmt.Sprintf("%s.%s", quoteIdent(schema), quoteIdent(name))

	switch strings.ToUpper(s.Kind) {
	case "OBJECT":
		// Resolve attributes: parent attrs (if UNDER subtype) + own attrs.
		// Methods are dropped — TYPE BODY translation re-emits them as
		// standalone PG functions, so we don't need to remember them here.
		attrs := t.flattenObjectAttrs(s)
		if len(attrs) == 0 {
			// No data attributes anywhere in the inheritance chain — PG
			// composite types must have at least one column. Surface this
			// as the only legitimate "manual review" case for OBJECT
			// (Oracle marker / abstract types with no data).
			t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
				Severity:    SeverityInfo,
				Category:    CatManualReview,
				Object:      "type." + name,
				Title:       "Oracle OBJECT type " + s.Name + " has no data attributes",
				Description: "The OBJECT type carries only methods (MAP/ORDER/MEMBER FUNCTION/PROCEDURE), no attributes. PG composite types must declare at least one column, so no CREATE TYPE was emitted — methods translated by TYPE BODY land as standalone functions.",
			})
			return
		}
		// emitTypesInTopoOrder already pushed the CREATE TYPE DDL into
		// Plan.PreActions in dependency order (a composite that
		// references another composite as an attribute lands after its
		// dependency). Re-emitting here would create the type twice and
		// inflate the migration plan; only fall back to inline emission
		// if topo emission was skipped (defensive — emittedTypes is
		// always populated in the normal path).
		if !t.emittedTypes[userTypeKey(s.Name)] {
			parts := make([]string, 0, len(attrs))
			for _, attr := range attrs {
				attrName := attr.Name
				if dialects.IsOracle(t.opt.SourceKind) {
					attrName = normalizeOracleIdent(attrName)
				}
				typeRes := MapType(t.opt.SourceKind, attr.Type, attr.Name, t.caps())
				parts = append(parts, fmt.Sprintf("%s %s", quoteIdent(attrName), typeRes.PG))
			}
			ddl := fmt.Sprintf("CREATE TYPE %s AS (%s);", qname, strings.Join(parts, ", "))
			t.res.Plan.PreActions = append(t.res.Plan.PreActions, ddl)
			if t.emittedTypes != nil {
				t.emittedTypes[userTypeKey(s.Name)] = true
			}
		}
		t.registerUserType(s.Name, UserTypeRef{
			Kind:   "composite",
			Schema: schema,
			Name:   name,
		})
		reason := "Oracle attribute-only OBJECT types map directly to PG composite types — same field-list shape, distinct type identity."
		switch {
		case s.ParentType != "" && s.HasMethods:
			reason = "Oracle OBJECT subtype `UNDER " + s.ParentType + "` flattened into a PG composite (parent attributes inherited, methods dropped — TYPE BODY translation emits them as standalone functions)."
		case s.ParentType != "":
			reason = "Oracle OBJECT subtype `UNDER " + s.ParentType + "` flattened into a PG composite — PG composites have no inheritance, so the parent attributes are inlined."
		case s.HasMethods:
			reason = "Oracle OBJECT type with methods → PG composite (data-only, methods dropped here and re-emitted as standalone PG functions by TYPE BODY translation)."
		}
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + name,
			Source: "CREATE TYPE … AS OBJECT",
			Target: "CREATE TYPE … AS (composite)",
			Reason: reason,
			Level:  "info",
		})
	case "VARRAY", "TABLE":
		// PG has no named-collection type, but every column / parameter
		// declared as INVENTORY_LIST_TYP / PHONE_LIST_TYP / … is rewritten
		// to an anonymous `<elem>[]` at the use site by the type-mapper
		// (see Caps.UserTypes wiring). Register the mapping for downstream
		// resolution, then surface this as info (not blocking) since the
		// translation is already automatic.
		elemPG, kind := t.renderCollectionElement(s.ElementType)
		severity := SeverityInfo
		if elemPG != "" {
			t.registerUserType(s.Name, UserTypeRef{
				Kind:   kind, // "array_scalar" | "array_composite"
				ElemPG: elemPG,
			})
		} else {
			// Couldn't classify the element (REF chains we don't model,
			// nested object-of-object, …) — keep blocking so the user
			// rewrites the use sites by hand.
			severity = SeverityBlocking
		}
		// Two flavours of prereq, depending on whether squishy could
		// resolve the element type to a concrete PG array form:
		//   - severity=info  : auto-replaced everywhere (use-site
		//                      rewriting via Caps.UserTypes). The user
		//                      doesn't have to do anything; the prereq
		//                      is purely informational so they know
		//                      where the rewrite landed.
		//   - severity=blocking: element couldn't be classified (REF
		//                      chains we don't model, nested object-of-
		//                      object, …). The user must rewrite the
		//                      use sites by hand.
		// Auto-resolved cases (severity=info, elemPG resolved) are emitted
		// as Explanations — there is no user action, so they should not
		// appear in the prerequisites checklist. Only the unclassifiable
		// (blocking) variant stays in Prerequisites.
		if severity == SeverityInfo && elemPG != "" {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "type." + name,
				Source: "CREATE TYPE " + s.Name + " AS " + s.Kind + " OF " + s.ElementType,
				Target: elemPG + "[] (rewritten at every use site)",
				Reason: "Oracle " + s.Kind + " OF " + s.ElementType + " est un type collection nommé sans équivalent direct en PostgreSQL (les tableaux PG sont anonymes). squishy a déjà réécrit chaque colonne/paramètre déclaré '" + name + "' en `" + elemPG + "[]` au site d'utilisation — aucune action manuelle requise.",
				Level:  "info",
			})
		} else {
			t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
				Severity:    severity,
				Category:    CatManualReview,
				Object:      "type." + name,
				Title:       "Remplacer manuellement le type Oracle " + s.Kind + " " + s.Name,
				Description: "Oracle " + s.Kind + " OF " + s.ElementType + " est un type collection nommé. squishy n'a pas su classer l'élément (REF chaîné, objet-d'objet imbriqué, …) — la réécriture automatique en `<elem>[]` n'a pas pu s'appliquer ; les sites d'utilisation de '" + name + "' sont à corriger à la main.",
				Remediation: `Supprimer la déclaration de type standalone. À chaque site d'utilisation, remplacer
  ` + name + `
par la forme tableau PG
  <type_élément>[]

Pour le type ELEMENT Oracle ` + s.ElementType + ` :
  - Scalaire (NUMBER/VARCHAR2/DATE) → numeric[] / text[] / date[]
  - Type objet → <type_objet>[] (composite-of-array PG)

Les bornes de cardinalité (le N du VARRAY) ne sont pas appliquées en PG ;
ajouter manuellement un CHECK si tu veux limiter la longueur.`,
			})
		}
	default:
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + name,
			Source: "CREATE TYPE",
			Target: "(unrecognised TYPE kind — dropped)",
			Reason: "The CREATE TYPE didn't match any known kind (OBJECT/VARRAY/TABLE) — likely an Oracle 23c construct (subtype, ANYTYPE…) we don't model yet.",
			Level:  "warn",
		})
	}
}

// translateCreateTypeBody splits Oracle's TYPE BODY (member-function
// implementations) into one standalone PG function per member and emits each
// as a routine the migration plan creates after the composite type. The
// rewrite:
//
//   - Method  → CREATE FUNCTION <type>_<method>(self <type>, …)
//   - Body    → translated PL/SQL → PL/pgSQL via TranslateRoutineBody
//   - SELF    → preserved as the first parameter; PG composite-attribute
//               access (`self.attr`) works the same as Oracle's qualified
//               SELF reference.
//
// Methods that don't parse cleanly fall through to an info explanation
// carrying the original raw block, so a user can still finish the rewrite
// by hand without losing the source.
func (t *translator) translateCreateTypeBody(s *ast.CreateTypeBody) {
	name := s.Name
	if dialects.IsOracle(t.opt.SourceKind) {
		name = normalizeOracleIdent(name)
	}
	schema := t.opt.TargetSchema
	if dialects.IsOracle(t.opt.SourceKind) {
		schema = normalizeOracleIdent(schema)
	}
	composite := pgQualified(schema, name)

	methods := splitTypeBodyMethods(s.Body)
	if len(methods) == 0 {
		// Empty / non-method body — surface as info (PG has nothing to
		// emit) instead of a blocker.
		t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
			Severity:    SeverityInfo,
			Category:    CatManualReview,
			Object:      "type_body." + name,
			Title:       "TYPE BODY " + s.Name + " contained no extractable methods",
			Description: "squishy couldn't isolate any MEMBER FUNCTION / MEMBER PROCEDURE blocks inside this TYPE BODY — the body may use a construct (MAP, ORDER, CONSTRUCTOR with overloaded signatures, …) we don't yet split. The full body is preserved on the prerequisite so it can be reviewed by hand.",
		})
		return
	}
	for _, m := range methods {
		fnName := strings.ToLower(name + "_" + m.Name)
		var paramParts []string
		paramParts = append(paramParts, "self "+composite)
		for _, p := range m.Params {
			pgType := mapInlineOracleType(p.RawType)
			dir := strings.ToUpper(strings.TrimSpace(p.Direction))
			pname := p.Name
			if dialects.IsOracle(t.opt.SourceKind) {
				pname = normalizeOracleIdent(pname)
			}
			if dir == "" || dir == "IN" {
				paramParts = append(paramParts, quoteIdent(pname)+" "+pgType)
			} else {
				paramParts = append(paramParts, dir+" "+quoteIdent(pname)+" "+pgType)
			}
		}
		returns := ""
		if m.Kind == "FUNCTION" {
			rt := strings.TrimSpace(m.Return)
			if rt == "" {
				returns = "text"
			} else {
				returns = mapInlineOracleType(rt)
			}
		}
		pgBody, untranslated, notes, usedAdmin := TranslateRoutineBodyExt(m.Body, t.opt.SourceKind)
		pgBody = rewritePackageVarRefs(pgBody, t.packageVars)
	if usedAdmin {
		t.usedAdminpack = true
	}
		body := wrapProcedureBody(pgBody)
		q := pgast.DollarQuote("", "\n"+body+"\n")

		var ddl string
		if returns != "" {
			ddl = fmt.Sprintf(
				"CREATE OR REPLACE FUNCTION %s.%s(%s) RETURNS %s LANGUAGE plpgsql AS %s\n%s\n%s;",
				quoteIdent(schema), quoteIdent(fnName),
				strings.Join(paramParts, ", "), returns, q, body, q,
			)
		} else {
			ddl = fmt.Sprintf(
				"CREATE OR REPLACE PROCEDURE %s.%s(%s) LANGUAGE plpgsql AS %s\n%s\n%s;",
				quoteIdent(schema), quoteIdent(fnName),
				strings.Join(paramParts, ", "), q, body, q,
			)
		}
		t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
			Kind:    strings.ToLower(m.Kind),
			Schema:  schema,
			Name:    fnName,
			RawBody: m.Body,
			DDL:     ddl,
		})
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type_body." + name + "." + m.Name,
			Source: m.Kind + " " + m.Name + " (Oracle TYPE BODY member)",
			Target: "CREATE FUNCTION " + fnName + "(self " + composite + ", …)",
			Reason: "Oracle TYPE BODY methods promoted to standalone PG functions: PG composite types have no method storage, so the receiver becomes the first explicit argument and the body is translated to PL/pgSQL.",
			Level:  "info",
		})
		for _, u := range untranslated {
			t.warn("type_body."+name+"."+m.Name, "routine.untranslated_construct", u)
		}
		for _, n := range notes {
			t.warnSev("type_body."+name+"."+m.Name, "routine.translated_with_remarks", n, SeverityInfo)
		}
	}
	// One info-level Explanation per body so the user sees what was done
	// without it polluting the prerequisites checklist (these are
	// auto-resolved — there is nothing for the user to do).
	plural := ""
	if len(methods) > 1 {
		plural = "s"
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "type_body." + name,
		Source: fmt.Sprintf("TYPE BODY %s (%d MEMBER FUNCTION/PROCEDURE)", s.Name, len(methods)),
		Target: fmt.Sprintf("%d standalone PG function%s (`<type>_<method>(self <type>, …)`)", len(methods), plural),
		Reason: "Chaque MEMBER FUNCTION / MEMBER PROCEDURE a été émise comme `<type>_<méthode>(self <type>, …)` dans le plan. Aucune action obligatoire — relire les routines générées pour vérifier les références qualifiées par SELF et les éventuels constructs PL/SQL Oracle marqués comme non traduits dans les explanations.",
		Level:  "info",
	})
}

// extractedMethod is one MEMBER FUNCTION / PROCEDURE pulled out of an
// Oracle TYPE BODY by splitTypeBodyMethods.
type extractedMethod struct {
	Kind   string         // "FUNCTION" | "PROCEDURE"
	Name   string
	Params []extractedParam // best-effort; empty on parse failure
	Return string         // raw return-type text for FUNCTION; empty for PROCEDURE
	Body   string         // PL/SQL body between IS|AS … END[;]
}

// extractedParam is the lightweight (name, direction, raw-type-text) shape
// we lift out of TYPE BODY method headers. Avoids round-tripping through a
// proper ast.DataType — TYPE BODY signatures only need to land verbatim
// in the emitted CREATE FUNCTION header.
type extractedParam struct {
	Name      string
	Direction string // "" | "IN" | "OUT" | "IN OUT"
	RawType   string
}

// splitTypeBodyMethods scans the raw text of a TYPE BODY and returns one
// `extractedMethod` per MEMBER FUNCTION / PROCEDURE / MAP / ORDER / STATIC
// implementation found. Best-effort regex-style scanner: it tracks BEGIN/END
// nesting to find each method's terminating END, but doesn't attempt to
// parse complex PL/SQL constructs the surrounding pipeline already handles.
func splitTypeBodyMethods(body string) []extractedMethod {
	if body == "" {
		return nil
	}
	src := body
	upper := strings.ToUpper(src)
	var out []extractedMethod
	i := 0
	for i < len(src) {
		// Scan for the next method header keyword. Method specs may be
		// preceded by OVERRIDING / FINAL / NOT / INSTANTIABLE / STATIC /
		// MEMBER / MAP / ORDER / CONSTRUCTOR. We look for FUNCTION /
		// PROCEDURE and walk back to confirm a method-like prefix.
		idxFn := indexKeyword(upper, "FUNCTION", i)
		idxPr := indexKeyword(upper, "PROCEDURE", i)
		idx := -1
		kind := ""
		switch {
		case idxFn >= 0 && (idxPr < 0 || idxFn < idxPr):
			idx, kind = idxFn, "FUNCTION"
		case idxPr >= 0:
			idx, kind = idxPr, "PROCEDURE"
		default:
			break
		}
		if idx < 0 {
			break
		}
		// Skip past the keyword to read the method name.
		nameStart := idx + len(kind)
		for nameStart < len(src) && isSpaceByte(src[nameStart]) {
			nameStart++
		}
		nameEnd := nameStart
		for nameEnd < len(src) && (isIdentByte(src[nameEnd]) || src[nameEnd] == '"') {
			nameEnd++
		}
		if nameStart == nameEnd {
			i = idx + len(kind)
			continue
		}
		methodName := strings.Trim(src[nameStart:nameEnd], `"`)
		// Optional parameter list.
		j := nameEnd
		for j < len(src) && isSpaceByte(src[j]) {
			j++
		}
		var rawParams string
		if j < len(src) && src[j] == '(' {
			depth := 1
			k := j + 1
			for k < len(src) && depth > 0 {
				switch src[k] {
				case '(':
					depth++
				case ')':
					depth--
				}
				k++
			}
			rawParams = src[j+1 : k-1]
			j = k
		}
		for j < len(src) && isSpaceByte(src[j]) {
			j++
		}
		// Optional `RETURN <type>` for FUNCTION.
		var retRaw string
		if kind == "FUNCTION" {
			if matchKeywordAt(upper, "RETURN", j) {
				j += len("RETURN")
				for j < len(src) && isSpaceByte(src[j]) {
					j++
				}
				rs := j
				for j < len(src) && !isSpaceByte(src[j]) && src[j] != ';' {
					j++
				}
				retRaw = src[rs:j]
				for j < len(src) && isSpaceByte(src[j]) {
					j++
				}
			}
		}
		// `IS` or `AS`.
		if matchKeywordAt(upper, "IS", j) {
			j += 2
		} else if matchKeywordAt(upper, "AS", j) {
			j += 2
		} else {
			// No body — declaration only (shouldn't happen in TYPE BODY,
			// but be defensive). Skip.
			i = j
			continue
		}
		// Body: walk to matching END at depth 0 (counting BEGIN/END).
		bodyStart := j
		depth := 0
		k := j
		for k < len(src) {
			if matchKeywordAt(upper, "BEGIN", k) {
				depth++
				k += len("BEGIN")
				continue
			}
			if matchKeywordAt(upper, "END", k) {
				if depth == 0 {
					// outer END for this method — eat name, ;
					end := k + len("END")
					for end < len(src) && isSpaceByte(src[end]) {
						end++
					}
					// optional method name after END
					for end < len(src) && (isIdentByte(src[end]) || src[end] == '"') {
						end++
					}
					if end < len(src) && src[end] == ';' {
						end++
					}
					out = append(out, extractedMethod{
						Kind:   kind,
						Name:   methodName,
						Params: parseSimpleParams(rawParams),
						Return: retRaw,
						Body:   strings.TrimSpace(src[bodyStart:k]),
					})
					i = end
					goto next
				}
				depth--
				k += len("END")
				// optional label/name then `;`
				for k < len(src) && isSpaceByte(src[k]) {
					k++
				}
				for k < len(src) && (isIdentByte(src[k]) || src[k] == '"') {
					k++
				}
				if k < len(src) && src[k] == ';' {
					k++
				}
				continue
			}
			// Skip strings to avoid mistaking 'BEGIN' inside a literal.
			if src[k] == '\'' {
				k++
				for k < len(src) && src[k] != '\'' {
					k++
				}
				if k < len(src) {
					k++
				}
				continue
			}
			k++
		}
		// Reached EOF without closing END — bail.
		break
	next:
	}
	return out
}

// parseSimpleParams parses an Oracle MEMBER-method parameter list of the
// shape `(p1 [IN|OUT|IN OUT] type1, p2 type2, …)`. Returns the lightweight
// extractedParam shape — the type text is preserved verbatim so the
// caller's mapInlineOracleType() can render the PG counterpart.
func parseSimpleParams(raw string) []extractedParam {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []extractedParam
	parts, err := splitTopLevel(raw, ',')
	if err != nil {
		// Unbalanced parens — fall back to a naive comma split rather than
		// dropping the param list entirely.
		parts = strings.Split(raw, ",")
	}
	for _, part := range parts {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		p := extractedParam{Name: fields[0]}
		i := 1
		var dirTokens []string
		for i < len(fields) {
			up := strings.ToUpper(fields[i])
			if up == "IN" || up == "OUT" || up == "INOUT" {
				dirTokens = append(dirTokens, up)
				i++
				continue
			}
			break
		}
		if len(dirTokens) > 0 {
			p.Direction = strings.Join(dirTokens, " ")
		}
		p.RawType = strings.TrimSpace(strings.Join(fields[i:], " "))
		out = append(out, p)
	}
	return out
}


// mapInlineOracleType is a small stringly-typed mapper used when the parser
// gives us raw type text (e.g. RETURN clause of a TYPE BODY method) rather
// than a structured ast.DataType. Covers the cases the OE schema exercises;
// anything unknown falls through to "text".
func mapInlineOracleType(raw string) string {
	r := strings.ToUpper(strings.TrimSpace(raw))
	r = strings.TrimSuffix(r, ";")
	switch {
	case strings.HasPrefix(r, "VARCHAR2") || strings.HasPrefix(r, "VARCHAR") || strings.HasPrefix(r, "NVARCHAR2") || strings.HasPrefix(r, "NVARCHAR"):
		return "text"
	case strings.HasPrefix(r, "CHAR"), strings.HasPrefix(r, "NCHAR"):
		return "text"
	case strings.HasPrefix(r, "NUMBER"), strings.HasPrefix(r, "NUMERIC"), strings.HasPrefix(r, "DECIMAL"):
		return "numeric"
	case r == "INTEGER" || r == "INT" || r == "PLS_INTEGER" || r == "BINARY_INTEGER":
		return "integer"
	case r == "DATE":
		return "timestamp(0)"
	case strings.HasPrefix(r, "TIMESTAMP"):
		return "timestamp"
	case r == "BOOLEAN":
		return "boolean"
	case r == "CLOB" || r == "NCLOB" || r == "LONG":
		return "text"
	case r == "BLOB" || r == "RAW":
		return "bytea"
	case r == "FLOAT" || r == "REAL" || r == "BINARY_FLOAT" || r == "BINARY_DOUBLE":
		return "double precision"
	}
	return "text"
}

// indexKeyword returns the byte offset of a whole-word keyword match in
// upper-cased haystack starting from off, or -1 if not found.
func indexKeyword(upper, kw string, off int) int {
	if off < 0 {
		off = 0
	}
	for i := off; ; {
		j := strings.Index(upper[i:], kw)
		if j < 0 {
			return -1
		}
		k := i + j
		left := k == 0 || !isIdentByte(upper[k-1])
		right := k+len(kw) == len(upper) || !isIdentByte(upper[k+len(kw)])
		if left && right {
			return k
		}
		i = k + len(kw)
	}
}

// matchKeywordAt is true when the (already upper-cased) haystack contains
// kw as a whole word starting at offset off.
func matchKeywordAt(upper, kw string, off int) bool {
	if off < 0 || off+len(kw) > len(upper) {
		return false
	}
	if upper[off:off+len(kw)] != kw {
		return false
	}
	right := off+len(kw) == len(upper) || !isIdentByte(upper[off+len(kw)])
	left := off == 0 || !isIdentByte(upper[off-1])
	return left && right
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// translateNoop surfaces statements that the parser captured but that have no
// PG counterpart. Most NoopStmts (GRANT, FLUSH, START SLAVE, …) are intentional
// drops — silent is fine. A handful (CREATE PACKAGE / PACKAGE BODY) carry
// real semantic content the user almost certainly cares about; for those we
// emit a structured warning so the prerequisites checklist surfaces them.
func (t *translator) translateNoop(s *ast.NoopStmt) {
	switch strings.ToUpper(s.Kind) {
	case "CREATE PACKAGE", "CREATE PACKAGE BODY":
		// Extract the package name from the captured text (parseCreatePackageNoop
		// places it as the third whitespace-separated token: e.g. "CREATE PACKAGE
		// foo AS …" or "CREATE PACKAGE BODY foo AS …").
		name := extractPackageName(s.Text, s.Kind)
		object := "package"
		if name != "" {
			object = "package." + name
		}
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: object,
			Source: s.Kind,
			Target: "(dropped — Oracle-compat MariaDB package)",
			Reason: "MariaDB Oracle-compatibility CREATE PACKAGE / PACKAGE BODY (sql_mode=ORACLE) has no PG equivalent. Each routine in the package must be split into a top-level PG function/procedure manually.",
			Level:  "warn",
		})
		t.warn(object, "package.unsupported",
			"MariaDB CREATE PACKAGE/PACKAGE BODY has no PG equivalent — split into individual PG routines manually")
	case "CREATE MATERIALIZED VIEW LOG":
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "mview_log",
			Source: "CREATE MATERIALIZED VIEW LOG",
			Target: "(no PG equivalent — dropped)",
			Reason: "Oracle MATERIALIZED VIEW LOG is a per-base-table change journal that powers FAST refresh of materialized views. PostgreSQL materialized views only support full REFRESH (REFRESH MATERIALIZED VIEW [CONCURRENTLY]) — there is no incremental refresh, so the per-base log has nothing to feed. Drop or schedule the refresh appropriately for your workload.",
			Level:  "info",
		})
	case "ALTER MATERIALIZED VIEW", "ALTER MATERIALIZED":
		// ALTER MATERIALIZED VIEW <name> {COMPILE|REFRESH ...} — refresh
		// policy changes have no PG counterpart (REFRESH is a separate
		// command, not stored on the MV). COMPILE → same story as views.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "mview",
			Source: s.Kind,
			Target: "(no PG equivalent — dropped)",
			Reason: "Oracle ALTER MATERIALIZED VIEW manages per-MV refresh policies (REFRESH FAST/COMPLETE/FORCE ON COMMIT/DEMAND), build options, and COMPILE. PostgreSQL has no stored refresh policy on the MV — refresh is invoked explicitly via `REFRESH MATERIALIZED VIEW [CONCURRENTLY]`. The statement is dropped; schedule refreshes via cron / pg_cron / your application's job runner instead.",
			Level:  "info",
		})
	case "ALTER MATERIALIZED VIEW LOG":
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "mview_log",
			Source: s.Kind,
			Target: "(no PG equivalent — dropped)",
			Reason: "PostgreSQL materialized views have no per-base-table change-log sidecar — see the matching CREATE MATERIALIZED VIEW LOG explanation. The ALTER is dropped.",
			Level:  "info",
		})
	case "CREATE CLUSTER":
		t.noopExplain("cluster", s.Kind,
			"Oracle CLUSTERs co-locate rows from multiple tables sharing a key. PostgreSQL has no equivalent storage-level construct — the same locality can be approximated with `CLUSTER tbl USING <pk_index>` (one-shot reordering) per table.")
	case "CREATE CONTEXT":
		t.noopExplain("context", s.Kind,
			"Oracle CONTEXT (sys_context namespace) has no PG counterpart. Use `current_setting('squishy.<key>', true)` per session, or a custom GUC class registered via `ALTER DATABASE … SET …`.")
	case "CREATE DIRECTORY":
		t.noopExplain("directory", s.Kind,
			"Oracle DIRECTORYs name OS paths for external table / UTL_FILE access. PG has no DDL equivalent — server-side path access goes through the postgres user's filesystem permissions plus extensions like file_fdw or pg_read_server_files.")
	case "CREATE LIBRARY":
		t.noopExplain("library", s.Kind,
			"Oracle LIBRARYs alias OS shared libraries for external procedures. PostgreSQL loads C extensions via `CREATE EXTENSION` from preinstalled .so files; the dynamic-load DDL doesn't translate.")
	case "CREATE JAVA":
		t.noopExplain("java", s.Kind,
			"Oracle JVM-stored Java has no PG counterpart. Reimplement the Java procedure as a PL/pgSQL or PL/Python function, or expose it via `CREATE EXTENSION pljava` (third-party).")
	case "CREATE DATABASE LINK":
		t.noopExplain("dblink", s.Kind,
			"Oracle DATABASE LINK ↔ PG postgres_fdw / dblink. Auto-translation is out of scope (different connection-string format, auth model). Install postgres_fdw + CREATE SERVER + CREATE USER MAPPING + CREATE FOREIGN TABLE manually for cross-database access.")
	case "CREATE DATABASE", "CREATE PLUGGABLE DATABASE":
		t.noopExplain("database", s.Kind,
			"Oracle's CREATE DATABASE / CREATE PLUGGABLE DATABASE provisions a multi-tenant container. PG databases are created out-of-band (`createdb` / `CREATE DATABASE` at the cluster level) — the dump's CREATE DATABASE statement is dropped; create the target DB before running the migration.")
	case "CREATE PROFILE", "CREATE LOCKDOWN PROFILE":
		t.noopExplain("profile", s.Kind,
			"Oracle PROFILE / LOCKDOWN PROFILE manages per-user resource limits and feature lockdown. PostgreSQL exposes resource limits via `ALTER ROLE` (CONNECTION LIMIT, statement_timeout, etc.); reimplement the relevant limits role-by-role.")
	case "CREATE EDITION":
		t.noopExplain("edition", s.Kind,
			"Oracle Edition-Based Redefinition (EBR) is an Oracle-specific online-upgrade feature. PG has no equivalent — production upgrades use logical replication, pg_repack, or planned downtime.")
	case "CREATE ATTRIBUTE DIMENSION", "CREATE HIERARCHY", "CREATE ANALYTIC VIEW":
		t.noopExplain("olap", s.Kind,
			"Oracle OLAP catalogue objects (ATTRIBUTE DIMENSION / HIERARCHY / ANALYTIC VIEW) have no PG counterpart. PG OLAP needs a separate engine — Citus / TimescaleDB hyperfunctions / Apache AGE — or a star-schema rewrite in app code.")
	case "CREATE FLASHBACK ARCHIVE", "FLASHBACK":
		t.noopExplain("flashback", s.Kind,
			"Oracle FLASHBACK (ARCHIVE / TABLE / AS OF TIMESTAMP|SCN) reads or restores past versions of data. PG has no built-in temporal tables — install the temporal_tables extension or roll your own history-table pattern with audit triggers.")
	case "CREATE AUDIT POLICY", "AUDIT":
		t.noopExplain("audit", s.Kind,
			"Oracle AUDIT / NOAUDIT / CREATE AUDIT POLICY emit per-event audit records. PG has no built-in DDL — use pg_audit (extension), event triggers, or row-level audit triggers, all configured outside the schema migration.")
	case "CREATE TABLESPACE":
		t.noopExplain("tablespace", s.Kind,
			"Oracle TABLESPACE bundles datafiles + storage attributes. PG TABLESPACE just maps a name to a directory — semantics are too different for an auto-translation. Create the PG tablespace manually via `CREATE TABLESPACE name LOCATION '/path'` if you want to keep the per-segment placement.")
	case "CREATE ROLE", "CREATE USER", "CREATE SCHEMA":
		t.noopExplain("auth", s.Kind,
			"Oracle ROLE / USER / SCHEMA are linked (a USER owns a SCHEMA of the same name). PG separates roles, users (a role with LOGIN), and schemas — auth migration is out of scope. Reimplement via `CREATE ROLE / CREATE SCHEMA` after the data migration.")
	case "CREATE INDEXTYPE", "CREATE OPERATOR":
		t.noopExplain("operator", s.Kind,
			"Oracle Data Cartridge constructs (INDEXTYPE / OPERATOR / domain index) extend the optimiser with custom indexes. PG supports custom operators and operator classes (`CREATE OPERATOR` / `CREATE OPERATOR CLASS`) — reimplement at the C-extension or pure-SQL level if needed.")
	case "PURGE":
		t.noopExplain("recyclebin", s.Kind,
			"Oracle PURGE empties the recycle bin. PG has no recycle bin — DROP TABLE is permanent — so the statement is dropped silently.")
	case "LOCK", "ASSOCIATE", "DISASSOCIATE":
		t.noopExplain("misc", s.Kind,
			"Oracle "+s.Kind+" has no PG counterpart in the schema-migration scope; relevant DDL/DCL is handled out-of-band on the PG side.")
	case "CREATE RESTORE POINT":
		t.noopExplain("restore_point", s.Kind,
			"Oracle RESTORE POINT marks an SCN for FLASHBACK. PG has no equivalent — use base backups + WAL archive points instead.")
	}
}

// noopExplain is a translateNoop helper that emits a uniform info-level
// Explanation for a noop'd Oracle/MySQL DDL kind without a PG equivalent.
func (t *translator) noopExplain(object, source, reason string) {
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: object,
		Source: source,
		Target: "(no PG equivalent — dropped)",
		Reason: reason,
		Level:  "info",
	})
}

// extractPackageName returns the package name following "CREATE PACKAGE" or
// "CREATE PACKAGE BODY" inside text. Returns "" when the parser failed to
// capture a name.
func extractPackageName(text, kind string) string {
	prefix := strings.ToUpper(kind) + " "
	upper := strings.ToUpper(text)
	idx := strings.Index(upper, prefix)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(text[idx+len(prefix):])
	// Take the first whitespace-separated token, stripping a trailing IS/AS keyword
	// or punctuation if any.
	for i, r := range rest {
		if r == ' ' || r == '\t' || r == '\n' || r == ';' || r == '(' {
			rest = rest[:i]
			break
		}
	}
	return strings.TrimSpace(rest)
}

// ---------------------------------------------------------------------------
// DDL emission
// ---------------------------------------------------------------------------

// buildDDL assembles the PG DDL by populating a PostgreSQL AST
// (dialects/postgres) and rendering it through postgres.Write. This is the
// symmetric counterpart of dialects/mysql's Parse: the MySQL grammar drives
// the input AST, the PostgreSQL grammar drives the output AST — both anchored
// to vendored .g4 references.
func (t *translator) buildDDL() {
	var pre []pgast.Stmt

	// Include `public` in search_path so extension-provided types (geometry
	// from PostGIS, hstore, citext, …) resolve without qualification when
	// the target schema is something other than public.
	if t.opt.PreserveSourceSchemas {
		// One PG schema per source schema (SQL Server): create them all,
		// and resolve unqualified names through every one of them, the
		// default schema (dbo) first.
		schemas := t.emittedSchemaList()
		for _, s := range schemas {
			pre = append(pre, &pgast.CreateSchema{Name: s, IfNotExists: true})
		}
		pre = append(pre, &pgast.SetSearchPath{Schema: schemas[0], Additional: append(append([]string{}, schemas[1:]...), "public")})
	} else {
		pre = append(pre,
			&pgast.CreateSchema{Name: t.opt.TargetSchema, IfNotExists: true},
			&pgast.SetSearchPath{Schema: t.opt.TargetSchema, Additional: []string{"public"}},
		)
	}
	// Pre-actions (e.g. sequences feeding DEFAULT nextval in table columns).
	for _, a := range t.res.Plan.PreActions {
		pre = append(pre, &pgast.Raw{Text: a})
	}

	for _, tbl := range t.res.Plan.Tables {
		ct := &pgast.CreateTable{
			Schema: tbl.Schema, Name: tbl.Name,
			PrimaryKey: tbl.PK, Checks: tbl.Checks, CheckNames: tbl.CheckNames,
			PrimaryKeyName: tbl.PKName,
		}
		for _, c := range tbl.Columns {
			col := pgast.ColumnDef{
				Name:      c.Name,
				Type:      c.Type,
				NotNull:   c.NotNull,
				Default:   c.Default,
				Check:     c.Check,
				Collation: c.Collation,
			}
			if c.Identity {
				col.Identity = pgast.IdentityByDefault
				if o := c.IdentityOptions; o != nil {
					col.HasIdentityOptions = true
					col.IdentityStart, col.IdentityIncrement = o.Start, o.Increment
					if o.MinValue != nil {
						col.HasIdentityMin, col.IdentityMin = true, *o.MinValue
					}
					if o.MaxValue != nil {
						col.HasIdentityMax, col.IdentityMax = true, *o.MaxValue
					}
				}
			}
			if c.Generated != nil {
				col.Generated = &pgast.GeneratedCol{Expr: c.Generated.Expr}
			}
			ct.Columns = append(ct.Columns, col)
		}
		if tbl.Partitioning != nil {
			ct.PartitionBy = &pgast.PartitionSpec{
				Method:  tbl.Partitioning.Method,
				Columns: tbl.Partitioning.Columns,
			}
		}
		pre = append(pre, ct)
		// Emit child partitions, chaining bounds: partition N starts at the
		// upper bound of partition N-1 (or MINVALUE for the first), and ends
		// at its own upper bound.
		if tbl.Partitioning != nil {
			method := tbl.Partitioning.Method
			switch method {
			case "RANGE":
				prev := ""
				for _, part := range tbl.Partitioning.Partitions {
					upper := part.UpperBound
					if upper == "" {
						upper = "MAXVALUE"
					}
					pre = append(pre, &pgast.CreatePartition{
						Schema:      tbl.Schema,
						Name:        part.Name,
						ParentTable: tbl.Name,
						Method:      "RANGE",
						From:        prev, // empty → MINVALUE in writer
						To:          upper,
					})
					prev = upper
				}
			case "LIST":
				for _, part := range tbl.Partitioning.Partitions {
					pre = append(pre, &pgast.CreatePartition{
						Schema:      tbl.Schema,
						Name:        part.Name,
						ParentTable: tbl.Name,
						Method:      "LIST",
						Values:      part.Values,
						IsDefault:   part.IsDefault,
					})
				}
			case "HASH":
				for _, part := range tbl.Partitioning.Partitions {
					pre = append(pre, &pgast.CreatePartition{
						Schema:      tbl.Schema,
						Name:        part.Name,
						ParentTable: tbl.Name,
						Method:      "HASH",
						Modulus:     part.Modulus,
						Remainder:   part.Remainder,
					})
				}
			}
		}

		if tbl.Comment != "" {
			pre = append(pre, &pgast.CommentOn{
				Object: "TABLE",
				Target: fmt.Sprintf("%s.%s", pgQuote(tbl.Schema), pgQuote(tbl.Name)),
				Body:   tbl.Comment,
			})
		}
		for _, c := range tbl.Columns {
			if c.Comment == "" {
				continue
			}
			pre = append(pre, &pgast.CommentOn{
				Object: "COLUMN",
				Target: fmt.Sprintf("%s.%s.%s",
					pgQuote(tbl.Schema), pgQuote(tbl.Name), pgQuote(c.Name)),
				Body: c.Comment,
			})
		}
	}

	// Post-copy AST: indexes, FKs, then post-actions.
	// MySQL scopes index names per-table but PG scopes them per-schema, so
	// rewrite any duplicate names by prefixing the owning table.
	dedupeIndexNames(t.res.Plan.Indexes, t.planRelationKeys())
	var post []pgast.Stmt
	for _, idx := range t.res.Plan.Indexes {
		post = append(post, &pgast.CreateIndex{
			Schema: idx.Schema, Table: idx.Table, Name: idx.Name,
			Unique: idx.Unique, Columns: idx.Columns, Method: idx.Using,
			ColumnDirs: idx.ColumnDirs, ColumnIsExpr: idx.ColumnIsExpr,
			Include: idx.Include, Where: idx.Where,
		})
	}
	// PG rejects `ADD CONSTRAINT … NOT VALID FOREIGN KEY` when the table is
	// partitioned (SQLSTATE 42809). For partitioned-source tables we emit a
	// single validating ADD CONSTRAINT instead of the NOT VALID + VALIDATE
	// pair the unpartitioned path uses to skip a full table scan.
	partitioned := make(map[string]bool)
	for _, tbl := range t.res.Plan.Tables {
		if tbl.Partitioning != nil {
			partitioned[strings.ToLower(tbl.Name)] = true
		}
	}
	// Build a set of tables this migration is creating, so we can skip FKs
	// pointing at tables that aren't in scope (e.g. cross-schema refs to a
	// schema that isn't being migrated alongside this one — Oracle OE has
	// FKs referencing HR.employees, but we only migrated OE, so the
	// post-copy ADD CONSTRAINT would fail with "relation … does not exist").
	// We surface a manual-review prereq so the user knows the FK was
	// dropped and can recreate it after migrating the parent schema.
	migratedTables := make(map[string]bool, len(t.res.Plan.Tables))
	for _, tbl := range t.res.Plan.Tables {
		migratedTables[t.tableKey(tbl.Schema, tbl.Name)] = true
	}
	for _, fk := range t.res.Plan.ForeignKeys {
		if !migratedTables[t.tableKey(fk.RefSchema, fk.RefTable)] {
			// Resolve the source-side schema and table name that own the
			// missing reference. fk.RefSchema/fk.RefTable may have been
			// rewritten to the PG target schema (lowercased); fall back to
			// fk.RefSchema only if it differs from the target schema we are
			// migrating into.
			refSchema := ""
			refTable := fk.RefTable
			if fk.RefSchema != "" &&
				!strings.EqualFold(fk.RefSchema, t.opt.TargetSchema) {
				refSchema = strings.ToUpper(fk.RefSchema)
			}
			qualified := refTable
			schemaHint := "the schema that owns " + refTable
			migrateHint := "Migrate the source schema that owns " + refTable
			if refSchema != "" {
				qualified = refSchema + "." + refTable
				schemaHint = "schema " + refSchema
				migrateHint = "Migrate source schema " + refSchema + " (which owns " + refTable + ")"
			}
			t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
				Severity:    SeverityBlocking,
				Category:    CatManualReview,
				Object:      "fk." + fk.Table + "." + fk.Name,
				Title:       "Cross-schema FK references missing table: " + qualified,
				Description: "Foreign key " + fk.Name + " on " + fk.Table + " references " + qualified + ", which is not in this migration's scope. The referenced table must already exist in the target schema before this migration can run, otherwise `ADD CONSTRAINT … REFERENCES " + fk.RefTable + "` fails with `relation does not exist` in PG.",
				Remediation: migrateHint + " into the same target PG schema first, then re-run this migration. Alternative: drop the FK from the source dump (or remove the column from scope) if you do not want " + schemaHint + " enforced in PG.",
			})
			continue
		}
		// PG performance optimisation: ADD … NOT VALID skips the full-table
		// validation that would otherwise hold AccessExclusiveLock on the
		// child for the duration of the ADD. We then VALIDATE in a separate
		// step (RowShare lock instead). Partitioned tables don't support
		// NOT VALID on FK at all (SQLSTATE 42809), so we always pay the
		// upfront validation there — even when Oracle had NOVALIDATE, since
		// PG offers no way to express "trust the existing rows" on a
		// partitioned FK.
		oracleNoValidate := fk.NotValid
		isPartitioned := partitioned[strings.ToLower(fk.Table)]
		notValid := !isPartitioned
		if oracleNoValidate && isPartitioned {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + fk.Table + ".constraint." + fk.Name,
				Source: "FOREIGN KEY … NOVALIDATE",
				Target: "(validates at ADD time — PG cannot NOT VALID FK on partitioned table)",
				Reason: "Oracle NOVALIDATE asked PG to skip checking existing rows, but PostgreSQL rejects `ADD CONSTRAINT … NOT VALID FOREIGN KEY` on partitioned tables (SQLSTATE 42809). The constraint will validate every existing row at creation time; if any row violates the FK the migration fails at this step.",
				Level:  "warn",
			})
		}
		post = append(post,
			&pgast.AlterTableAddFK{
				Schema: fk.Schema, Table: fk.Table, Name: fk.Name,
				Columns: fk.Columns, RefSchema: fk.RefSchema,
				RefTable: fk.RefTable, RefColumns: fk.RefColumns,
				OnDelete: fk.OnDelete, OnUpdate: fk.OnUpdate,
				NotValid:          notValid,
				Deferrable:        fk.Deferrable,
				InitiallyDeferred: fk.InitiallyDeferred,
			},
		)
		if notValid && !oracleNoValidate {
			post = append(post, &pgast.AlterTableValidateFK{
				Schema: fk.Schema, Table: fk.Table, Name: fk.Name,
			})
		}
		// Partitioned tables: the ADD already validated, no extra step needed.
		// Oracle NOVALIDATE: caller explicitly opted out of validation.
	}
	// Post-actions (sequence setval, ON UPDATE CURRENT_TIMESTAMP triggers,
	// informational comments). Routines and views are handled as their own
	// create_routine:<name> steps so that a broken body doesn't sink the
	// whole FK-creation block.
	for _, a := range t.res.Plan.PostActions {
		post = append(post, &pgast.Raw{Text: a})
	}

	t.res.DDLScript = "-- Generated by squishy.\n" + pgast.Write(pre)
	t.res.DDLPostCopy = pgast.Write(post)
	for i := range t.res.Plan.DeferredChecks {
		dc := &t.res.Plan.DeferredChecks[i]
		dc.DDL = pgast.Write([]pgast.Stmt{&pgast.AlterTableAddCheck{
			Schema: dc.Schema, Table: dc.Table, Name: dc.Name, Expr: dc.Expr, NotValid: dc.NotValid,
		}})
	}
}

// emitIdentityRestarts appends, for every AUTO_INCREMENT column of s that
// became a PG identity column in tbl, a post-copy statement moving the
// identity sequence past both the copied data and the source's
// AUTO_INCREMENT counter (the table option, the next value MySQL would
// have handed out — it can exceed max(col)+1 after deletes or a
// rolled-back insert):
//
//	SELECT setval(pg_get_serial_sequence('"s"."t"', 'c'),
//	  GREATEST(<AUTO_INCREMENT>, COALESCE((SELECT max("c")::bigint FROM "s"."t"), 0) + 1), false);
//
// is_called=false makes the next nextval() return exactly that value.
// pg_get_serial_sequence parses its first argument as a (quoted)
// relation name and takes the second as a literal column name, so both
// keep their case. Post-actions run in the create_fk step, i.e. after
// every copy_table step. The NUMERIC(20,0) + explicit-sequence path of
// translateColumn emits its own setval and is not an identity column.
func (t *translator) emitIdentityRestarts(s *ast.CreateTable, tbl PGTable) {
	autoInc := map[string]bool{}
	for _, c := range s.Columns {
		if c.AutoInc {
			autoInc[c.Name] = true
		}
	}
	if len(autoInc) == 0 {
		return
	}
	floor := int64(1)
	if s.Options.HasAutoInc && int64(s.Options.AutoIncrement) > floor {
		floor = int64(s.Options.AutoIncrement)
	}
	rel := quoteIdent(tbl.Schema) + "." + quoteIdent(tbl.Name)
	for _, c := range tbl.Columns {
		if !c.Identity || !autoInc[c.Name] {
			continue
		}
		t.res.Plan.PostActions = append(t.res.Plan.PostActions,
			fmt.Sprintf("SELECT setval(pg_get_serial_sequence(%s, %s), GREATEST(%d, COALESCE((SELECT max(%s)::bigint FROM %s), 0) + 1), false);",
				sqlStringLit(rel), sqlStringLit(c.Name), floor, quoteIdent(c.Name), rel))
	}
}

// sqlStringLit renders a single scalar value (an identifier or a quoted
// relation name built by quoteIdent) as a PG string literal, doubling
// every single quote.
func sqlStringLit(v string) string {
	out := make([]rune, 0, len(v)+2)
	out = append(out, '\'')
	for _, r := range v {
		if r == '\'' {
			out = append(out, '\'')
		}
		out = append(out, r)
	}
	out = append(out, '\'')
	return string(out)
}

// castMySQLDDLExpr applies the call-argument casts of mysql_call_casts.go
// to a MySQL / MariaDB table-level expression (CHECK, DEFAULT, generated
// column) before it is rendered. MySQL and MariaDB reject stored
// functions in these expressions, so a dump accepted by the source
// should never carry one; the pass keeps the conversion uniform with the
// other paths and reports a call it cannot convert instead of passing it
// silently. No-op for other source kinds (mysqlSigs is nil).
func (t *translator) castMySQLDDLExpr(obj string, e ast.Expr) ast.Expr {
	if t.mysqlSigs == nil || e == nil {
		return e
	}
	out, diags := castMySQLCallArgsInExpr(e, t.mysqlSigs)
	for _, d := range diags {
		t.warn(obj, "table.call_args", d)
	}
	return out
}

// triggerDMLEvents returns the typed DML event list of a trigger
// (ast.CreateTrigger.Events, filled by the MySQL / MariaDB parser). A
// trigger built without it (the other dialect parsers, or a hand-made
// AST) falls back to its single Event keyword; a joined multi-event
// display string is never split.
func triggerDMLEvents(s *ast.CreateTrigger) []string {
	if s == nil {
		return nil
	}
	if len(s.Events) > 0 {
		return s.Events
	}
	if s.Event != "" {
		return []string{s.Event}
	}
	return nil
}

// triggerReturnRow returns the trigger record ("NEW" or "OLD") the PG
// trigger function of s returns, for a trigger (or compound-trigger
// section) firing at timing.
//
// MySQL / MariaDB (mysqlTriggerReturnRow): decided by the event only.
//
// Oracle / DB2: the historical rule is kept unchanged in this change —
// OLD only for an AFTER trigger whose event is DELETE, NEW otherwise
// (display Event keyword, as before). Known gap, left to the Oracle /
// DB2 work: a BEFORE DELETE … FOR EACH ROW trigger (or compound BEFORE
// EACH ROW section) returns NEW, which is NULL on DELETE, so PG skips
// every deleted row.
func (t *translator) triggerReturnRow(s *ast.CreateTrigger, timing string) string {
	if dialects.IsMySQLFamily(t.opt.SourceKind) {
		return mysqlTriggerReturnRow(triggerDMLEvents(s))
	}
	if strings.EqualFold(timing, "AFTER") && strings.EqualFold(s.Event, "DELETE") {
		return "OLD"
	}
	return "NEW"
}

// mysqlTriggerReturnRow returns the trigger record a MySQL / MariaDB
// trigger returns, from its typed DML event list (ast.CreateTrigger.Events
// — a MySQL / MariaDB trigger has exactly one event).
//
// In a DELETE trigger NEW is NULL, and a BEFORE ROW trigger function that
// returns NULL makes PG silently skip the operation for that row: a
// `BEFORE DELETE … FOR EACH ROW` translated with `RETURN NEW;` would turn
// every DELETE on the table into a no-op. So a trigger whose only event
// is DELETE returns OLD, every other one returns NEW. PG ignores the
// value returned by AFTER and statement-level triggers, so the same rule
// is safe whatever the timing.
func mysqlTriggerReturnRow(events []string) string {
	if len(events) == 1 && strings.EqualFold(events[0], "DELETE") {
		return "OLD"
	}
	return "NEW"
}

// triggerReturnNode returns `RETURN <row>;` (row is "NEW" or "OLD", see
// triggerReturnRow) as a typed PL AST node positioned at p. Every call
// builds a fresh node, so a substituted statement never aliases another
// one.
func triggerReturnNode(row string, p ast.Position) ast.PLStmt {
	return &ast.ReturnStmt{Expr: &ast.Ident{Parts: []string{row}, P: p}, P: p}
}

// triggerReturnStmt renders triggerReturnNode through the PG PL writer:
// the statement the trigger wrapper appends after the translated body.
func triggerReturnStmt(row string) string {
	return strings.TrimSpace(pgast.WritePLStmt(triggerReturnNode(row, ast.Position{})))
}

// makeTriggerBareReturnVisitor returns the ast.Rewriter that turns every
// bare early-exit `RETURN;` (ReturnStmt with no expression) of a parsed
// trigger body into the trigger's own return statement
// (triggerReturnNode with the same row as the closing RETURN). Oracle
// accepts a bare RETURN in a trigger body as "leave the trigger now";
// PL/pgSQL rejects it in a function returning `trigger`. The
// substitution happens on the typed AST before the PG writer runs, so
// the rendered body is never re-scanned.
func makeTriggerBareReturnVisitor(row string) ast.Rewriter {
	return func(n ast.Node) ast.Node {
		r, ok := n.(*ast.ReturnStmt)
		if !ok || r.Expr != nil {
			return n
		}
		return triggerReturnNode(row, r.P)
	}
}

// pgQuote quotes an identifier exactly like dialects/postgres writer does.
// Kept locally to avoid exposing it from the postgres package.
func pgQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// dropDisabledConstraint surfaces an Oracle DISABLE'd constraint as an
// info-level explanation and returns true to tell the caller to skip
// emitting the constraint. PostgreSQL has no DISABLE state — the
// constraint either exists and is enforced, or it doesn't exist.
func (t *translator) dropDisabledConstraint(table, kind, name string, st ast.ConstraintState) bool {
	if !st.Disabled {
		return false
	}
	objName := name
	if objName == "" {
		objName = "<unnamed>"
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "table." + table + ".constraint." + objName,
		Source: kind + " … DISABLE",
		Target: "(constraint not emitted)",
		Reason: "Oracle DISABLE keeps the constraint metadata around but does not enforce it. PostgreSQL has no equivalent state — the constraint is dropped from the migration plan. Enable it explicitly later by re-adding the constraint with `ALTER TABLE … ADD CONSTRAINT`.",
		Level:  "info",
	})
	return true
}

// warnUnsupportedConstraintState surfaces NOVALIDATE / RELY / DEFERRABLE on
// PK / UQ / CHECK constraints that PostgreSQL can't fully express. (FK is
// handled directly via PGForeignKey fields and skipped here.)
func (t *translator) warnUnsupportedConstraintState(table, kind, name string, st ast.ConstraintState) {
	objName := name
	if objName == "" {
		objName = "<unnamed>"
	}
	if st.NoValidate {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "table." + table + ".constraint." + objName,
			Source: kind + " … NOVALIDATE",
			Target: "(constraint always validates new rows in PG)",
			Reason: "Oracle NOVALIDATE skips checking existing rows when the constraint is added. PostgreSQL's PG cannot mark a PRIMARY KEY / UNIQUE / CHECK as NOT VALID — the constraint will validate every existing row at creation time. If your data violates the constraint, the migration will fail at the COPY/CREATE step.",
			Level:  "warn",
		})
	}
	if st.Rely {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "table." + table + ".constraint." + objName,
			Source: kind + " … RELY",
			Target: "(no PG equivalent)",
			Reason: "Oracle RELY tells the cost-based optimiser to trust an unenforced or unvalidated constraint when rewriting queries. PostgreSQL's planner has no equivalent hint.",
			Level:  "info",
		})
	}
	if st.Deferrable {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "table." + table + ".constraint." + objName,
			Source: kind + " … DEFERRABLE",
			Target: "(deferrable not propagated to inline PK/UQ)",
			Reason: "PostgreSQL supports DEFERRABLE on PRIMARY KEY / UNIQUE constraints (with `INITIALLY DEFERRED`), but the inline-CREATE-TABLE writer does not yet emit it. Add `DEFERRABLE INITIALLY DEFERRED` manually to the constraint definition if cross-row deferred-check semantics matter.",
			Level:  "warn",
		})
	}
	if st.HasUsingIndex {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "table." + table + ".constraint." + objName,
			Source: kind + " … USING INDEX (…)",
			Target: "(spec dropped — PG synthesises the index implicitly)",
			Reason: "Oracle USING INDEX lets you point the constraint at an existing index or specify per-index storage (TABLESPACE, COMPRESS, INITRANS, …). PostgreSQL always synthesises a fresh B-tree index for a PRIMARY KEY / UNIQUE constraint and exposes no spec hooks at constraint-creation time. The Oracle index spec was dropped; the PG default index is functionally equivalent for query planning.",
			Level:  "info",
		})
	}
}

func (t *translator) warn(object, kind, msg string) {
	t.res.Warnings = append(t.res.Warnings, Warning{Object: object, Kind: kind, Message: msg})
}

// warnSev is warn + explicit severity. Use for intrinsic target-engine
// limitations where the user has nothing actionable to do (mapping is
// best-effort and documented). Empty severity falls back to warn's default.
func (t *translator) warnSev(object, kind, msg string, sev Severity) {
	t.res.Warnings = append(t.res.Warnings, Warning{
		Object:   object,
		Kind:     kind,
		Message:  msg,
		Severity: string(sev),
	})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func pgProcSignature(params []ast.Param, function bool, caps Caps, kind dialects.Kind) string {
	// PG enforces "every parameter after one with a default value must
	// also have a default" — Oracle is laxer (defaults can sit anywhere
	// in the list because Oracle supports named-notation calls). When we
	// see a defaulted param followed by an undefaulted IN/INOUT, pad the
	// trailing ones with `DEFAULT NULL` so the routine compiles. This
	// preserves the "callable with fewer args" behaviour that Oracle
	// callers rely on, at the cost of accepting NULL where Oracle would
	// have raised PLS-00306. OUT parameters can't take a default in PG,
	// so they don't get padded.
	seenDefault := false
	if dialects.IsOracle(kind) {
		for _, p := range params {
			if p.Default != nil {
				seenDefault = true
				break
			}
		}
	}
	parts := make([]string, 0, len(params))
	for _, p := range params {
		typ := MapType(kind, p.Type, p.Name, caps).PG
		// Oracle stores unquoted identifiers in uppercase; quoting them in the
		// PG signature would force callers and body references to use the
		// quoted form ("C") or they'd get "not a known variable". Apply the
		// same normalization the rest of the Oracle pipeline uses (all-caps
		// → lowercase, mixed-case preserved via quoting) so param names in
		// the signature match what the body references.
		name := p.Name
		if dialects.IsOracle(kind) {
			name = normalizeOracleIdent(name)
		}
		rendered := quoteIdent(name)
		defClause := ""
		if p.Default != nil {
			expr := translateDefault(p.Default)
			if dialects.IsOracle(kind) {
				expr = rewriteOracleExpr(expr)
			}
			if expr != "" {
				defClause = " DEFAULT " + expr
			}
		}
		dir := p.Direction
		if dir == "" {
			dir = "IN"
		}
		// Pad missing defaults on Oracle IN/INOUT params once any
		// param in the list carries one.
		if seenDefault && defClause == "" && (dir == "IN" || dir == "INOUT") {
			defClause = " DEFAULT NULL"
		}
		if function {
			parts = append(parts, fmt.Sprintf("%s %s%s", rendered, typ, defClause))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %s %s%s", dir, rendered, typ, defClause))
	}
	return strings.Join(parts, ", ")
}

func mysqlTypeRepr(t ast.DataType) string {
	return t.TypeName()
}

// dedupeIndexNames renames indexes whose names collide within the target
// schema. Only duplicates are touched; the first occurrence of each name
// keeps its original label. A colliding name becomes "<table>_<name>"; if
// that still collides (pathological case) we append a numeric suffix.
// reserved holds the "<schema>.<name>" keys of the other relations of the
// plan (tables, views, primary-key indexes, sequences), which share the
// index namespace on PostgreSQL: an index named like one of them is
// renamed the same way (Northwind indexes customers(region) as "Region",
// next to the table Region).
func dedupeIndexNames(idxs []PGIndex, reserved map[string]bool) {
	seen := make(map[string]bool, len(idxs)+len(reserved))
	for k := range reserved {
		seen[k] = true
	}
	key := func(schema, name string) string { return schema + "." + name }
	for i := range idxs {
		k := key(idxs[i].Schema, idxs[i].Name)
		if !seen[k] {
			seen[k] = true
			continue
		}
		candidate := idxs[i].Table + "_" + idxs[i].Name
		k2 := key(idxs[i].Schema, candidate)
		for n := 2; seen[k2]; n++ {
			candidate = fmt.Sprintf("%s_%s_%d", idxs[i].Table, idxs[i].Name, n)
			k2 = key(idxs[i].Schema, candidate)
		}
		idxs[i].Name = candidate
		seen[k2] = true
	}
}

// planRelationKeys returns the "<schema>.<name>" keys of the relations
// other than secondary indexes the plan creates: tables, views, the
// indexes of named primary keys, sequences (their PG schema: the target
// schema, or every preserved schema for SQL Server, whose sequence names
// are not tracked per schema).
func (t *translator) planRelationKeys() map[string]bool {
	keys := map[string]bool{}
	schemas := map[string]bool{t.opt.TargetSchema: true}
	for _, tbl := range t.res.Plan.Tables {
		keys[tbl.Schema+"."+tbl.Name] = true
		if tbl.PKName != "" {
			keys[tbl.Schema+"."+tbl.PKName] = true
		}
		schemas[tbl.Schema] = true
	}
	for _, v := range t.res.Plan.Views {
		keys[v.Schema+"."+v.Name] = true
	}
	for _, name := range t.sequenceNames {
		for s := range schemas {
			keys[s+"."+name] = true
		}
	}
	return keys
}

func columnsNames(cs []ast.IndexedCol) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		if c.IsExpr {
			out = append(out, c.Expr)
			continue
		}
		out = append(out, c.Name)
	}
	return out
}

// indexColumnPayload turns a slice of IndexedCol into the parallel slices
// (Columns, Dirs, IsExpr) that PGIndex/pgast.CreateIndex expect, returning
// `false` for `dirsHaveAny` when no per-column direction was set so callers
// can keep the slice nil and avoid noisy DDL output.
func indexColumnPayload(cs []ast.IndexedCol) (cols []string, dirs []string, isExpr []bool, dirsHaveAny bool, exprHaveAny bool) {
	cols = make([]string, len(cs))
	dirs = make([]string, len(cs))
	isExpr = make([]bool, len(cs))
	for i, c := range cs {
		if c.IsExpr {
			cols[i] = c.Expr
			isExpr[i] = true
			exprHaveAny = true
		} else {
			cols[i] = c.Name
		}
		if c.Order != "" {
			dirs[i] = c.Order
			dirsHaveAny = true
		}
	}
	return cols, dirs, isExpr, dirsHaveAny, exprHaveAny
}

func joinCols(cs []ast.IndexedCol) string {
	return strings.Join(columnsNames(cs), "_")
}

// translateDefault translates a MySQL DEFAULT expression into a PG one.
// Handles the common idioms: CURRENT_TIMESTAMP[(n)] → now(), UUID() → gen_random_uuid(),
// literal passthrough, parenthesized expression passthrough.
func translateDefault(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Literal:
		switch x.Kind {
		case "null":
			return "NULL"
		case "string":
			return sqlString(x.Text)
		case "bool":
			return x.Text
		default:
			return x.Text
		}
	case *ast.FuncCall:
		name := strings.ToUpper(x.Name)
		switch name {
		case "CURRENT_TIMESTAMP", "NOW", "LOCALTIMESTAMP":
			return "now()"
		case "UUID":
			return "gen_random_uuid()"
		default:
			return rawExpr(e)
		}
	case *ast.ParenExpr:
		inner := translateDefault(x.Inner)
		return "(" + inner + ")"
	}
	return rawExpr(e)
}

// rawExpr renders an expression as SQL text, best-effort. Covers every Expr
// node defined in internal/sqlparse/ast — including the typed DML nodes
// (CaseExpr, BetweenExpr, InExpr, ExistsExpr, SubqueryExpr, WindowedAgg,
// OuterJoinHint, IntervalLit, CastExpr) emitted by the parser DML pipeline.
//
// Identifier handling for unquoted Oracle uppercase names is left to the
// post-translation rewriteOraclePLpgSQL pass, so this function stays
// dialect-neutral. A literal `*` Ident is rendered as a bare star (used in
// COUNT(*) and `t.*` projections).
func rawExpr(e ast.Expr) string {
	if e == nil {
		return ""
	}
	switch x := e.(type) {
	case *ast.Literal:
		if x.Kind == "string" {
			return sqlString(x.Text)
		}
		return x.Text
	case *ast.Ident:
		parts := make([]string, 0, len(x.Parts))
		for i, p := range x.Parts {
			if p == "*" {
				parts = append(parts, "*")
				continue
			}
			if i == 0 && !x.Backtick && isPGTriggerVarName(p) {
				// PL/pgSQL trigger variable built by a translation pass
				// (see triggerReturnNode): quoting it would turn the
				// NEW / OLD record or TG_OP into a column lookup.
				parts = append(parts, p)
				continue
			}
			parts = append(parts, quoteIdent(p))
		}
		return strings.Join(parts, ".")
	case *ast.CursorAttr:
		// PG plpgsql equivalents for Oracle cursor attributes. The legacy
		// text pass `rewriteOracleCursorAttributes` performed the same
		// substitution by scanning `%` in the rendered body; once the
		// parser produces *CursorAttr the typed path takes precedence
		// and the text pass becomes a no-op for this pattern.
		switch strings.ToUpper(x.Attr) {
		case "FOUND":
			return "FOUND"
		case "NOTFOUND":
			return "NOT FOUND"
		case "ISOPEN":
			// PG refcursors don't expose a generic "is open" boolean; the
			// closest portable check is whether the cursor exists in the
			// session-wide pg_cursors view.
			return "EXISTS (SELECT 1 FROM pg_cursors WHERE name = " + x.Cursor + "::text)"
		case "ROWCOUNT":
			// PG exposes the last DML's row count via GET DIAGNOSTICS,
			// not as an inline expression — surface a TODO so the
			// reviewer rewrites this site by hand.
			return "0 /* TODO: replace with `GET DIAGNOSTICS x = ROW_COUNT` after the FETCH/EXECUTE referencing " + x.Cursor + " */"
		}
		// Unknown attribute name: emit the source form to surface as a
		// PG syntax error rather than a silent miss.
		return x.Cursor + "%" + x.Attr
	case *ast.SequenceRef:
		// PG: nextval / currval take the sequence name as a string lit
		// resolvable through search_path. Schema-qualified Oracle refs
		// (`schema.seq.NEXTVAL`) round-trip with the schema embedded
		// in the literal: `nextval('schema.seq')`.
		name := x.Name
		if x.Schema != "" {
			name = x.Schema + "." + name
		}
		fn := "nextval"
		if strings.EqualFold(x.Op, "CURRVAL") {
			fn = "currval"
		}
		return fn + "(" + sqlString(name) + ")"
	case *ast.BinaryExpr:
		op := x.Op
		if strings.EqualFold(op, "DIV") {
			op = "/"
		}
		return rawExpr(x.Lhs) + " " + op + " " + rawExpr(x.Rhs)
	case *ast.UnaryExpr:
		// Word-shaped operators (NOT, PRIOR, CONNECT_BY_ROOT) need a separating
		// space; punctuation operators (+, -, !, ~) do not.
		if isWordOp(x.Op) {
			return x.Op + " " + rawExpr(x.Rhs)
		}
		return x.Op + rawExpr(x.Rhs)
	case *ast.ParenExpr:
		return "(" + rawExpr(x.Inner) + ")"
	case *ast.FuncCall:
		if strings.EqualFold(x.Name, "GROUP_CONCAT") {
			return rawGroupConcat(x)
		}
		args := make([]string, 0, len(x.Args))
		for _, a := range x.Args {
			args = append(args, rawExpr(a))
		}
		name := mapFunction(x.Name)
		if x.Distinct || len(x.AggOrderBy) > 0 || x.AggSeparator != nil {
			// Aggregate modifiers (MySQL aggregateWindowedFunction):
			// `NAME(DISTINCT a ORDER BY x)` is also valid PG. A SEPARATOR
			// outside GROUP_CONCAT has no PG meaning; it is kept verbatim
			// so PG rejects it loudly instead of it being dropped.
			return name + "(" + rawAggArgs(x.Distinct, strings.Join(args, ", "), x.AggOrderBy, x.AggSeparator, true) + ")"
		}
		// Oracle niladic pseudocolumns: render WITHOUT trailing parens.
		// `rewriteOracleExpr` later rewrites SYSDATE → CURRENT_TIMESTAMP::
		// timestamp(0); appending `()` would leave `…(0)()` (a syntax error
		// in PG). The parser produces a FuncCall with 0 args for these
		// pseudocolumns regardless of whether the source had `SYSDATE` or
		// `SYSDATE()` (Oracle accepts both forms but the function shape
		// has no arguments either way).
		if len(args) == 0 {
			switch strings.ToUpper(x.Name) {
			case "SYSDATE", "SYSTIMESTAMP", "CURRENT_TIMESTAMP", "CURRENT_DATE",
				"CURRENT_TIME", "LOCALTIMESTAMP", "UID", "ROWNUM", "LEVEL":
				return name
			}
		}
		return name + "(" + strings.Join(args, ", ") + ")"
	case *ast.CaseExpr:
		var b strings.Builder
		b.WriteString("CASE")
		if x.Operand != nil {
			b.WriteByte(' ')
			b.WriteString(rawExpr(x.Operand))
		}
		for _, w := range x.Whens {
			b.WriteString(" WHEN ")
			b.WriteString(rawExpr(w.Match))
			b.WriteString(" THEN ")
			b.WriteString(rawExpr(w.Then))
		}
		if x.Else != nil {
			b.WriteString(" ELSE ")
			b.WriteString(rawExpr(x.Else))
		}
		b.WriteString(" END")
		return b.String()
	case *ast.BetweenExpr:
		op := "BETWEEN"
		if x.Not {
			op = "NOT BETWEEN"
		}
		return rawExpr(x.Expr) + " " + op + " " + rawExpr(x.Low) + " AND " + rawExpr(x.High)
	case *ast.InExpr:
		op := "IN"
		if x.Not {
			op = "NOT IN"
		}
		var rhs string
		if x.Subquery != nil {
			rhs = "(" + emitSelectStmt(x.Subquery) + ")"
		} else {
			parts := make([]string, len(x.List))
			for i, e := range x.List {
				parts[i] = rawExpr(e)
			}
			rhs = "(" + strings.Join(parts, ", ") + ")"
		}
		return rawExpr(x.Expr) + " " + op + " " + rhs
	case *ast.ExistsExpr:
		op := "EXISTS"
		if x.Not {
			op = "NOT EXISTS"
		}
		return op + " (" + emitSelectStmt(x.Subquery) + ")"
	case *ast.SubqueryExpr:
		return "(" + emitSelectStmt(x.Stmt) + ")"
	case *ast.WindowedAgg:
		var b strings.Builder
		b.WriteString(rawExpr(x.Func))
		if len(x.Within) > 0 {
			b.WriteString(" WITHIN GROUP (ORDER BY ")
			items := make([]string, len(x.Within))
			for i, oi := range x.Within {
				items[i] = renderOrderItem(oi)
			}
			b.WriteString(strings.Join(items, ", "))
			b.WriteString(")")
		}
		if x.Over != nil {
			b.WriteString(" OVER ")
			b.WriteString(renderWindowSpec(x.Over))
		}
		return b.String()
	case *ast.OuterJoinHint:
		// `(+)` is Oracle-only; in the canonical PG output it is removed by
		// the outer-join rewriter (rewriteOraclePlusOuterJoins). When this
		// node still reaches the writer we drop the hint and emit only the
		// inner expression — the translator will have already surfaced a
		// warning at parse time.
		return rawExpr(x.Inner)
	case *ast.IntervalLit:
		if x.Expr != nil && x.Value == "" {
			return rawIntervalExpr(x)
		}
		val := x.Value
		if !strings.HasPrefix(val, "'") {
			val = "'" + val + "'"
		}
		if x.Unit == "" {
			return "INTERVAL " + val
		}
		return "INTERVAL " + val + " " + x.Unit
	case *ast.CastExpr:
		typ := ""
		if x.Type != nil {
			// A cast target synthesised by a translation pass is an
			// *ast.PGType, which MapType returns verbatim; a source
			// type (including a UserDefinedType named like a PG
			// built-in) is mapped.
			typ = MapType(dialectKindFromCtx(), x.Type, "", Caps{}).PG
		}
		if typ == "" {
			typ = "text"
		}
		return "CAST(" + rawExpr(x.Expr) + " AS " + typ + ")"
	case *ast.RawExpr:
		return x.Text
	}
	return ""
}

// isPGTriggerVarName reports whether p is one of the PL/pgSQL trigger
// special variables spelled in its canonical upper case. Only nodes
// synthesised by translation passes carry that exact spelling in an
// unquoted Ident: the Oracle case-fold pass lowercases every unquoted
// source identifier, and a quoted source identifier sets Backtick.
func isPGTriggerVarName(p string) bool {
	switch p {
	case "NEW", "OLD", "TG_OP", "TG_NAME", "TG_WHEN", "TG_LEVEL",
		"TG_RELID", "TG_TABLE_NAME", "TG_TABLE_SCHEMA", "TG_NARGS", "TG_ARGV":
		return true
	}
	return false
}

// isWordOp reports whether op is a word-shaped unary operator that needs a
// trailing space in front of its operand.
func isWordOp(op string) bool {
	switch strings.ToUpper(op) {
	case "NOT", "PRIOR", "CONNECT_BY_ROOT":
		return true
	}
	return false
}

// dialectKindFromCtx returns a placeholder dialect.Kind for CastExpr type
// rendering. The CastExpr writer does not have access to the translator's
// kind field; PG types pass through unchanged regardless of source dialect,
// which is the only case CAST is currently emitted on.
func dialectKindFromCtx() dialects.Kind {
	return dialects.KindPostgres
}

// rawIntervalExpr renders a MySQL `INTERVAL <expr> <unit>` whose value is
// a computed expression (grammar: intervalExpr — INTERVAL expression
// intervalType), e.g. `INTERVAL (n + 1) DAY`. PG interval literals only
// take a constant string, so a single-field unit becomes a scaled unit
// interval: `((n + 1) * INTERVAL '1 day')`. Compound units (HOUR_MINUTE,
// YEAR_MONTH, …) take a formatted string in MySQL and have no scalar PG
// form: they are emitted as `INTERVAL (<expr>) <UNIT>`, which PG rejects
// loudly instead of silently producing a wrong interval.
func rawIntervalExpr(x *ast.IntervalLit) string {
	val := rawExpr(x.Expr)
	unit := ""
	switch strings.ToUpper(x.Unit) {
	case "MICROSECOND", "MICROSECONDS":
		unit = "1 microsecond"
	case "SECOND", "SECONDS":
		unit = "1 second"
	case "MINUTE", "MINUTES":
		unit = "1 minute"
	case "HOUR", "HOURS":
		unit = "1 hour"
	case "DAY", "DAYS":
		unit = "1 day"
	case "WEEK", "WEEKS":
		unit = "1 week"
	case "MONTH", "MONTHS":
		unit = "1 month"
	case "QUARTER", "QUARTERS":
		unit = "3 months"
	case "YEAR", "YEARS":
		unit = "1 year"
	}
	if unit == "" {
		return "INTERVAL (" + val + ") " + x.Unit
	}
	return "((" + val + ") * INTERVAL '" + unit + "')"
}

// rawGroupConcat renders MySQL GROUP_CONCAT from its typed FuncCall fields
// (grammar: aggregateWindowedFunction — GROUP_CONCAT '(' [DISTINCT]
// functionArgs [ORDER BY …] [SEPARATOR 'x'] ')') as PG string_agg:
//
//	GROUP_CONCAT([DISTINCT] a [, b…] [ORDER BY o] [SEPARATOR 's'])
//	→ string_agg([DISTINCT] (a)::text [|| (b)::text…], 's' [ORDER BY o])
//
// The separator defaults to ',' (MySQL's default). Several arguments are
// concatenated with `||`, which yields NULL when any part is NULL — the
// row is then skipped by string_agg, exactly like MySQL skips rows where
// any GROUP_CONCAT argument is NULL. DISTINCT combined with an ORDER BY
// on something other than the aggregated text is rejected by PG ("ORDER
// BY expressions must appear in argument list"): that surfaces loudly
// rather than silently reordering.
func rawGroupConcat(x *ast.FuncCall) string {
	parts := make([]string, 0, len(x.Args))
	for _, a := range x.Args {
		parts = append(parts, "("+rawExpr(a)+")::text")
	}
	value := strings.Join(parts, " || ")
	sep := sqlString(",")
	if x.AggSeparator != nil {
		sep = rawExpr(x.AggSeparator)
	}
	return "string_agg(" + rawAggArgs(x.Distinct, value+", "+sep, x.AggOrderBy, nil, false) + ")"
}

// rawAggArgs renders the inside of an aggregate call's parens: an optional
// DISTINCT, the argument list, an optional ORDER BY and (when keepSep is
// set) a verbatim SEPARATOR clause.
func rawAggArgs(distinct bool, args string, orderBy []ast.OrderItem, sep ast.Expr, keepSep bool) string {
	var b strings.Builder
	if distinct {
		b.WriteString("DISTINCT ")
	}
	b.WriteString(args)
	if len(orderBy) > 0 {
		items := make([]string, len(orderBy))
		for i, oi := range orderBy {
			items[i] = renderOrderItem(oi)
		}
		b.WriteString(" ORDER BY ")
		b.WriteString(strings.Join(items, ", "))
	}
	if keepSep && sep != nil {
		b.WriteString(" SEPARATOR ")
		b.WriteString(rawExpr(sep))
	}
	return b.String()
}

// renderOrderItem renders one ast.OrderItem as PG-flavoured ORDER BY text.
func renderOrderItem(oi ast.OrderItem) string {
	out := rawExpr(oi.Expr)
	if oi.Desc {
		out += " DESC"
	}
	if oi.NullsLast != nil {
		if *oi.NullsLast {
			out += " NULLS LAST"
		} else {
			out += " NULLS FIRST"
		}
	}
	return out
}

// renderWindowSpec renders the body of an OVER (...) clause.
func renderWindowSpec(w *ast.WindowSpec) string {
	if w.RawSpec != "" && len(w.PartitionBy) == 0 && len(w.OrderBy) == 0 && w.Frame == "" {
		// Already a complete `(spec)` — don't double-wrap.
		s := strings.TrimSpace(w.RawSpec)
		if !strings.HasPrefix(s, "(") {
			s = "(" + s + ")"
		}
		return s
	}
	var parts []string
	if len(w.PartitionBy) > 0 {
		exprs := make([]string, len(w.PartitionBy))
		for i, e := range w.PartitionBy {
			exprs[i] = rawExpr(e)
		}
		parts = append(parts, "PARTITION BY "+strings.Join(exprs, ", "))
	}
	if len(w.OrderBy) > 0 {
		items := make([]string, len(w.OrderBy))
		for i, oi := range w.OrderBy {
			items[i] = renderOrderItem(oi)
		}
		parts = append(parts, "ORDER BY "+strings.Join(items, ", "))
	}
	if w.Frame != "" {
		parts = append(parts, w.Frame)
	}
	return "(" + strings.Join(parts, " ") + ")"
}

// mapFunction rewrites the most common MySQL function names to their PG
// counterparts (used from rawExpr when emitting DDL). Unknown functions are
// kept as-is with a warning surfaced elsewhere.
func mapFunction(name string) string {
	switch strings.ToUpper(name) {
	case "IFNULL":
		return "COALESCE"
	case "CHAR_LENGTH", "CHARACTER_LENGTH":
		return "length"
	case "NOW", "CURRENT_TIMESTAMP", "LOCALTIMESTAMP":
		return "now"
	case "UUID":
		return "gen_random_uuid"
	case "CONCAT":
		return "concat"
	case "JSON_EXTRACT":
		return "jsonb_extract_path"
	case "JSON_UNQUOTE":
		return "jsonb_extract_path_text"
	}
	return name
}

func sqlString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// isJSONValidCheck reports whether the typed CHECK expression is the
// MariaDB/MySQL idiom `JSON_VALID(col)`: function name case-insensitive,
// redundant parentheses and backtick/double-quote quoting accepted (the
// parser already resolved both into ParenExpr / Ident nodes). Used to
// detect the legacy LONGTEXT-backed JSON column pattern and promote it to
// native PG JSONB. Pure AST match: no expression text is inspected.
func isJSONValidCheck(e ast.Expr, col string) bool {
	e = unwrapParens(e)
	fc, ok := e.(*ast.FuncCall)
	if !ok || !strings.EqualFold(fc.Name, "JSON_VALID") || len(fc.Args) != 1 {
		return false
	}
	id, ok := unwrapParens(fc.Args[0]).(*ast.Ident)
	if !ok || len(id.Parts) != 1 {
		return false
	}
	return strings.EqualFold(id.Parts[0], col)
}

// unwrapParens strips any number of redundant ParenExpr layers.
func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok || p.Inner == nil {
			return e
		}
		e = p.Inner
	}
}

func indent(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

// renderCollectionElement maps an Oracle VARRAY/TABLE-OF element-type string
// to its PG equivalent and classifies the result for UserTypeRef.Kind.
//
//   "VARCHAR2(25)"       → "varchar(25)", "array_scalar"
//   "NUMBER(6)"          → "integer",      "array_scalar"
//   "NUMBER(20,4)"       → "numeric(20,4)","array_scalar"
//   "DATE"               → "timestamp(0)", "array_scalar"
//   "inventory_typ"      → "\"mig\".\"inventory_typ\"", "array_composite"
//                          (looked up in t.userTypes if present, otherwise
//                          emitted as a forward reference to the migrated
//                          composite — the table-creation order ensures the
//                          composite exists by the time the table is built)
//   "REF category_typ"   → "\"mig\".\"category_typ\"", "array_composite"
//
// Returns ("", "") when the element type can't be classified — the caller
// then leaves the user-type unmapped (column falls back to TEXT and the
// existing "user-defined type … not translated" warning fires).
func (t *translator) renderCollectionElement(raw string) (string, string) {
	el := strings.TrimSpace(raw)
	if el == "" {
		return "", ""
	}
	upper := strings.ToUpper(el)
	if strings.HasPrefix(upper, "REF ") {
		el = strings.TrimSpace(el[4:])
		upper = strings.ToUpper(el)
	}
	// Composite element: identifier-only (optionally schema-qualified, no
	// parens). Matches "inventory_typ", `"OE"."INVENTORY_TYP"`, … but NOT
	// bare scalar Oracle keywords like NUMBER/DATE/INTEGER which also
	// have no parens — those drop down to the scalar switch below.
	if !strings.ContainsAny(el, "() ") {
		bare := strings.Trim(el, `"`)
		if i := strings.LastIndex(bare, "."); i >= 0 {
			bare = strings.Trim(bare[i+1:], `"`)
		}
		switch strings.ToUpper(bare) {
		case "NUMBER", "NUMERIC", "DECIMAL",
			"INTEGER", "INT", "SMALLINT", "BIGINT", "PLS_INTEGER", "BINARY_INTEGER",
			"DATE", "TIMESTAMP",
			"FLOAT", "REAL", "BINARY_FLOAT", "BINARY_DOUBLE", "DOUBLE",
			"CLOB", "NCLOB", "LONG", "TEXT",
			"BLOB", "RAW", "BFILE", "BYTEA",
			"BOOLEAN",
			"VARCHAR", "VARCHAR2", "NVARCHAR", "NVARCHAR2", "CHAR", "NCHAR":
			// fall through to the scalar switch
		default:
			bare = strings.ToLower(bare)
			schema := t.opt.TargetSchema
			if dialects.IsOracle(t.opt.SourceKind) {
				schema = normalizeOracleIdent(schema)
			}
			return pgQualified(schema, bare), "array_composite"
		}
	}
	// Scalar element: dispatch on the leading keyword and reuse PG-native
	// equivalents for the well-known Oracle types we already cover in the
	// type mapper. Only the cases the OE schema actually exercises are
	// listed; anything else returns "" and falls through to the warning.
	head := upper
	if i := strings.IndexAny(head, "(, "); i >= 0 {
		head = head[:i]
	}
	switch head {
	case "VARCHAR", "VARCHAR2", "NVARCHAR", "NVARCHAR2", "CHAR", "NCHAR":
		// Preserve the (N) length suffix verbatim, lowercase the head.
		rest := el[len(head):]
		pg := strings.ToLower(head)
		if pg == "varchar2" || pg == "nvarchar2" {
			pg = "varchar"
		}
		return pg + rest, "array_scalar"
	case "NUMBER", "NUMERIC", "DECIMAL":
		// NUMBER(p) → integer family; NUMBER(p,s) → numeric(p,s); NUMBER → numeric.
		rest := strings.TrimSpace(el[len(head):])
		if rest == "" {
			return "numeric", "array_scalar"
		}
		inside := strings.Trim(rest, "()")
		parts := strings.Split(inside, ",")
		if len(parts) == 1 {
			// scale defaulted to 0 → integer family by precision
			p := strings.TrimSpace(parts[0])
			switch p {
			case "1", "2", "3", "4":
				return "smallint", "array_scalar"
			case "5", "6", "7", "8", "9":
				return "integer", "array_scalar"
			default:
				return "bigint", "array_scalar"
			}
		}
		return "numeric(" + strings.TrimSpace(parts[0]) + "," + strings.TrimSpace(parts[1]) + ")", "array_scalar"
	case "DATE":
		return "timestamp(0)", "array_scalar"
	case "TIMESTAMP":
		// keep optional precision verbatim
		return "timestamp" + el[len(head):], "array_scalar"
	case "FLOAT", "REAL", "BINARY_FLOAT", "BINARY_DOUBLE":
		return "double precision", "array_scalar"
	case "CLOB", "NCLOB", "LONG":
		return "text", "array_scalar"
	case "BLOB", "RAW", "BFILE":
		return "bytea", "array_scalar"
	case "BOOLEAN":
		return "boolean", "array_scalar"
	}
	return "", ""
}

// flattenOfTypeAttrs resolves an Oracle object-view's `OF <type_name>`
// clause to the underlying composite's flattened attribute list (parent
// chain inlined). Returns nil when the type name doesn't match anything
// in the registry — caller should fall back to the SELECT-implied
// column names.
func (t *translator) flattenOfTypeAttrs(typeName string) []ast.ColumnDef {
	if t.objectAttrs == nil {
		return nil
	}
	key := userTypeKey(typeName)
	info, ok := t.objectAttrs[key]
	if !ok {
		return nil
	}
	stub := &ast.CreateType{
		Name:       typeName,
		Kind:       "OBJECT",
		Attributes: info.Attributes,
		ParentType: info.ParentType,
	}
	return t.flattenObjectAttrs(stub)
}

// compositeColumnNames returns the set of lowercase column names that the
// migration emitted with a composite type — used to decide where Oracle's
// dotted composite-attribute access (`alias.col.attr`) needs PG parens
// (`(alias.col).attr`). Walks Plan.Tables and matches column types whose
// PG rendering is a `"mig"."<typename>"` qualified composite reference.
func (t *translator) compositeColumnNames() map[string]bool {
	out := map[string]bool{}
	for _, tbl := range t.res.Plan.Tables {
		for _, c := range tbl.Columns {
			if _, ok := compositeKeyFromPG(strings.TrimSuffix(c.Type, "[]")); ok {
				out[strings.ToLower(c.Name)] = true
			}
		}
	}
	return out
}

// rewriteOracleMakeRef replaces every `MAKE_REF(<table_or_view>, <key>)`
// invocation in `body` with just the second argument. Oracle's MAKE_REF
// constructs a typed REF to an object identity; PostgreSQL has no REF
// type, so we surface the underlying key value instead — call sites that
// previously did `DEREF(MAKE_REF(...)).attr` then degrade to `key.attr`,
// which is fine when callers just want the value.
//
// The scan is identifier-aware (must be preceded by a non-identifier
// byte) and skips matches inside single-quoted string literals so we
// don't rewrite `MAKE_REF` inside a comment or constant.
func rewriteOracleMakeRef(body string) string {
	return rewriteIdentityFunc2(body, "MAKE_REF", 2 /* keep arg index */ -1)
}

// rewriteOracleDeref replaces every `DEREF(<expr>)` with just `<expr>` —
// PG has nothing to dereference, the value is already in hand.
func rewriteOracleDeref(body string) string {
	return rewriteIdentityFunc1(body, "DEREF")
}

// rewriteIdentityFunc1 collapses `<funcname>(<expr>)` to `<expr>`.
func rewriteIdentityFunc1(body, fnName string) string {
	return rewriteFuncCall(body, fnName, func(args string) string {
		return strings.TrimSpace(args)
	})
}

// rewriteIdentityFunc2 collapses a 2-arg call by returning the
// 1-indexed `keepArg`th argument verbatim. `keepArg` is 1-based; pass
// 2 - 1 = 1-indexed of which arg to keep. (Helper kept simple — both
// callers want arg 2.)
func rewriteIdentityFunc2(body, fnName string, _ int) string {
	return rewriteFuncCall(body, fnName, func(args string) string {
		parts, err := splitTopLevel(args, ',')
		if err != nil || len(parts) < 2 {
			return strings.TrimSpace(args)
		}
		return strings.TrimSpace(parts[1])
	})
}

// rewriteFuncCall finds whole-word `fnName(...)` calls in `body` and
// replaces each with `transform(args)` where `args` is the raw text
// between the matching parens (single-quoted literals respected). Used
// to retract Oracle-specific helpers like MAKE_REF / DEREF that have no
// PG counterpart and should collapse to one of their arguments.
func rewriteFuncCall(body, fnName string, transform func(args string) string) string {
	if body == "" || fnName == "" {
		return body
	}
	upper := strings.ToUpper(body)
	upperFn := strings.ToUpper(fnName)
	var out strings.Builder
	out.Grow(len(body))
	i := 0
	for i < len(body) {
		// Pass single-quoted literals through verbatim.
		if body[i] == '\'' {
			out.WriteByte(body[i])
			i++
			for i < len(body) {
				out.WriteByte(body[i])
				if body[i] == '\'' {
					if i+1 < len(body) && body[i+1] == '\'' {
						out.WriteByte(body[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		end := i + len(upperFn)
		if end > len(upper) || upper[i:end] != upperFn {
			out.WriteByte(body[i])
			i++
			continue
		}
		left := i == 0 || !isIdentByte(body[i-1])
		if !left {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Skip optional whitespace then require '('.
		j := end
		for j < len(body) && (body[j] == ' ' || body[j] == '\t' || body[j] == '\r' || body[j] == '\n') {
			j++
		}
		if j >= len(body) || body[j] != '(' {
			// Not a function call — treat as identifier, emit verbatim.
			out.WriteString(body[i:end])
			i = end
			continue
		}
		// Find matching ')'.
		depth := 1
		k := j + 1
		inStr := false
		for k < len(body) && depth > 0 {
			c := body[k]
			if inStr {
				if c == '\'' {
					if k+1 < len(body) && body[k+1] == '\'' {
						k += 2
						continue
					}
					inStr = false
				}
				k++
				continue
			}
			switch c {
			case '\'':
				inStr = true
			case '(':
				depth++
			case ')':
				depth--
			}
			k++
		}
		args := body[j+1 : k-1]
		out.WriteString(transform(args))
		i = k
	}
	return out.String()
}

// rewriteOracleMultisetCast finds `CAST(MULTISET(<inner_select>) AS
// <list_typ>)` invocations and rewrites each into PG's `ARRAY(...)`
// form. The element shape comes from the userTypes registry:
//
//   - array_scalar  → ARRAY(<inner_select>)        (single-column SELECT)
//   - array_composite → ARRAY(SELECT ROW(__row.*)::"mig"."<elem>"
//                              FROM (<inner_select>) __row)
//
// Unknown list-type names (not in userTypes) leave the original CAST
// alone so a later pass / manual review can spot them.
func rewriteOracleMultisetCast(body string, types map[string]UserTypeRef) string {
	if body == "" || len(types) == 0 {
		return body
	}
	upper := strings.ToUpper(body)
	var out strings.Builder
	out.Grow(len(body))
	i := 0
	for i < len(body) {
		if body[i] == '\'' {
			// Pass literals through.
			out.WriteByte(body[i])
			i++
			for i < len(body) {
				out.WriteByte(body[i])
				if body[i] == '\'' {
					if i+1 < len(body) && body[i+1] == '\'' {
						out.WriteByte(body[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Look for whole-word CAST.
		const castKW = "CAST"
		if i+len(castKW) > len(upper) || upper[i:i+len(castKW)] != castKW ||
			(i > 0 && isIdentByte(body[i-1])) || (i+len(castKW) < len(body) && isIdentByte(body[i+len(castKW)])) {
			out.WriteByte(body[i])
			i++
			continue
		}
		// CAST must be followed (after ws) by '('.
		j := i + len(castKW)
		for j < len(body) && (body[j] == ' ' || body[j] == '\t' || body[j] == '\r' || body[j] == '\n') {
			j++
		}
		if j >= len(body) || body[j] != '(' {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Find the matching ')' for the CAST's outer parens.
		castOpen := j
		castClose := matchParenAt(body, castOpen)
		if castClose < 0 {
			out.WriteByte(body[i])
			i++
			continue
		}
		inner := body[castOpen+1 : castClose]
		// inner should be `MULTISET(...) AS <list_typ>`.
		multUpper := strings.ToUpper(inner)
		const mkw = "MULTISET"
		mPos := strings.Index(multUpper, mkw)
		if mPos < 0 {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Whole-word + followed by '('.
		if (mPos > 0 && isIdentByte(inner[mPos-1])) ||
			(mPos+len(mkw) < len(inner) && isIdentByte(inner[mPos+len(mkw)])) {
			out.WriteByte(body[i])
			i++
			continue
		}
		mAfter := mPos + len(mkw)
		for mAfter < len(inner) && (inner[mAfter] == ' ' || inner[mAfter] == '\t' || inner[mAfter] == '\r' || inner[mAfter] == '\n') {
			mAfter++
		}
		if mAfter >= len(inner) || inner[mAfter] != '(' {
			out.WriteByte(body[i])
			i++
			continue
		}
		mClose := matchParenAt(inner, mAfter)
		if mClose < 0 {
			out.WriteByte(body[i])
			i++
			continue
		}
		innerSelect := strings.TrimSpace(inner[mAfter+1 : mClose])
		// Recursively rewrite nested CAST(MULTISET(…)) inside the SELECT
		// — Oracle frequently nests collections two levels deep
		// (CUSTOMER_TYP.cust_orders ⇒ ORDER_LIST_TYP, each element being
		// ORDER_TYP.order_item_list ⇒ ORDER_ITEM_LIST_TYP). Without the
		// recursion the inner CAST would land verbatim in the emitted
		// PG body and trigger a syntax error at apply time.
		innerSelect = rewriteOracleMultisetCast(innerSelect, types)
		// After the MULTISET(...), expect `AS <list_typ>`.
		tail := strings.TrimSpace(inner[mClose+1:])
		if !strings.HasPrefix(strings.ToUpper(tail), "AS ") && strings.ToUpper(tail) != "AS" {
			out.WriteByte(body[i])
			i++
			continue
		}
		typName := strings.TrimSpace(tail[2:])
		typName = strings.Trim(typName, `"`)
		if k := strings.LastIndex(typName, "."); k >= 0 {
			typName = strings.Trim(typName[k+1:], `"`)
		}
		ref, ok := types[strings.ToLower(typName)]
		if !ok {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Emit the PG ARRAY form.
		switch ref.Kind {
		case "array_scalar":
			out.WriteString("ARRAY(")
			out.WriteString(innerSelect)
			out.WriteString(")")
		case "array_composite":
			out.WriteString("ARRAY(SELECT ROW(__row.*)::")
			out.WriteString(ref.ElemPG)
			out.WriteString(" FROM (")
			out.WriteString(innerSelect)
			out.WriteString(") __row)")
		default:
			// Unknown collection kind — leave original CAST verbatim.
			out.WriteString(body[i : castClose+1])
		}
		i = castClose + 1
	}
	return out.String()
}

// matchParenAt returns the offset of the ')' that closes the '(' at
// position `open` in `s`, honoring nested parens and skipping single-
// quoted string literals. Returns -1 when there is no matching ')'.
func matchParenAt(s string, open int) int {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return -1
	}
	depth := 1
	inStr := false
	for k := open + 1; k < len(s); k++ {
		c := s[k]
		if inStr {
			if c == '\'' {
				if k+1 < len(s) && s[k+1] == '\'' {
					k++
					continue
				}
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return -1
}

// rewriteOracleCompositeAttrAccess wraps the receiver in parens for every
// `<x>.<col>.<attr>` pattern where `<col>` matches one of the migration's
// known composite columns. Oracle accepts dotted composite-attribute
// access without parens; PG parses `c.cust_address.country_id` as a
// 3-part qualified column reference (schema.table.col), so the body must
// be rewritten to `(c.cust_address).country_id`.
func rewriteOracleCompositeAttrAccess(body string, compositeCols map[string]bool) string {
	if body == "" || len(compositeCols) == 0 {
		return body
	}
	var out strings.Builder
	out.Grow(len(body))
	i := 0
	for i < len(body) {
		// Pass literals through.
		if body[i] == '\'' {
			out.WriteByte(body[i])
			i++
			for i < len(body) {
				out.WriteByte(body[i])
				if body[i] == '\'' {
					if i+1 < len(body) && body[i+1] == '\'' {
						out.WriteByte(body[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Look for an identifier start.
		if !isIdentByte(body[i]) || (i > 0 && isIdentByte(body[i-1])) {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Read first segment.
		j := i
		for j < len(body) && isIdentByte(body[j]) {
			j++
		}
		first := body[i:j]
		if j >= len(body) || body[j] != '.' {
			out.WriteString(first)
			i = j
			continue
		}
		// Read second segment.
		k := j + 1
		for k < len(body) && isIdentByte(body[k]) {
			k++
		}
		if k == j+1 {
			out.WriteString(first)
			i = j
			continue
		}
		second := body[j+1 : k]
		// Need a third dotted segment to actually need parens.
		if k >= len(body) || body[k] != '.' {
			out.WriteString(first)
			out.WriteByte('.')
			out.WriteString(second)
			i = k
			continue
		}
		l := k + 1
		for l < len(body) && isIdentByte(body[l]) {
			l++
		}
		if l == k+1 {
			out.WriteString(first)
			out.WriteByte('.')
			out.WriteString(second)
			i = k
			continue
		}
		third := body[k+1 : l]
		// Rewrite only when the middle segment names a composite column.
		if compositeCols[strings.ToLower(second)] {
			out.WriteByte('(')
			out.WriteString(first)
			out.WriteByte('.')
			out.WriteString(second)
			out.WriteByte(')')
			out.WriteByte('.')
			out.WriteString(third)
		} else {
			out.WriteString(first)
			out.WriteByte('.')
			out.WriteString(second)
			out.WriteByte('.')
			out.WriteString(third)
		}
		i = l
	}
	return out.String()
}

// findOracleObjectRelationalMarker returns the first Oracle-specific
// object-relational keyword found in the view body (whole-word, ignoring
// content inside string literals), or "" if none is present. Used to skip
// view emission for bodies whose semantics can't translate to PG without
// a structured rewrite of the SELECT.
func findOracleObjectRelationalMarker(body string) string {
	if body == "" {
		return ""
	}
	upper := strings.ToUpper(body)
	for _, kw := range []string{"MULTISET", "MAKE_REF", "DEREF"} {
		i := 0
		for i < len(upper) {
			k := strings.Index(upper[i:], kw)
			if k < 0 {
				break
			}
			k += i
			leftOK := k == 0 || !isIdentByte(upper[k-1])
			rightOK := k+len(kw) == len(upper) || !isIdentByte(upper[k+len(kw)])
			if leftOK && rightOK && !insideStringLiteral(body, k) {
				return kw
			}
			i = k + len(kw)
		}
	}
	return ""
}

// insideStringLiteral returns true when offset `at` falls inside a
// single-quoted SQL literal in `s`. Doubled-up single quotes (PG-escaped
// `''`) toggle in/out symmetrically, matching SQL semantics.
func insideStringLiteral(s string, at int) bool {
	in := false
	for i := 0; i < at && i < len(s); i++ {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			in = !in
		}
	}
	return in
}

// rewriteOracleCompositeConstructors replaces Oracle composite-type
// constructor invocations like `warehouse_typ(w.warehouse_id,
// w.warehouse_name, w.location_id)` with the PG equivalent
// `ROW(w.warehouse_id, w.warehouse_name, w.location_id)::"mig"."warehouse_typ"`.
// Only types that the same migration emitted as composites
// (`UserTypeRef.Kind == "composite"`) are rewritten; everything else
// (genuine function calls, casts, …) is left alone.
//
// The scan is identifier-aware: matches must be preceded by a non-ident
// byte (so `my_warehouse_typ(` doesn't trigger), and must be followed by
// a `(` (so `warehouse_typ.col` doesn't trigger). Single-quoted literals
// are skipped — `'warehouse_typ('` in a comment or constant won't fire.
func rewriteOracleCompositeConstructors(body string, types map[string]UserTypeRef, targetSchema string) string {
	if body == "" || len(types) == 0 {
		return body
	}
	// Build a sorted list of composite type names for deterministic
	// matching (longer first to avoid `cat` matching inside `catalog_typ`).
	var names []string
	for k, ref := range types {
		if ref.Kind == "composite" {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return body
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })

	upper := strings.ToUpper(body)
	var out strings.Builder
	out.Grow(len(body))
	i := 0
	for i < len(body) {
		// Skip single-quoted string literals verbatim.
		if body[i] == '\'' {
			out.WriteByte(body[i])
			i++
			for i < len(body) {
				out.WriteByte(body[i])
				if body[i] == '\'' {
					if i+1 < len(body) && body[i+1] == '\'' {
						out.WriteByte(body[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Identifier boundary: previous byte must be non-ident.
		left := i == 0 || !isIdentByte(body[i-1])
		matched := ""
		if left {
			for _, n := range names {
				up := strings.ToUpper(n)
				end := i + len(up)
				if end > len(upper) {
					continue
				}
				if upper[i:end] != up {
					continue
				}
				// Right boundary: must be followed (after optional ws) by `(`.
				j := end
				for j < len(body) && (body[j] == ' ' || body[j] == '\t' || body[j] == '\r' || body[j] == '\n') {
					j++
				}
				if j >= len(body) || body[j] != '(' {
					continue
				}
				// Right boundary part 2: ident byte right after the name
				// kills the match — e.g. `warehouse_typX(` shouldn't match
				// `warehouse_typ`.
				if isIdentByte(body[end]) {
					continue
				}
				matched = n
				break
			}
		}
		if matched == "" {
			out.WriteByte(body[i])
			i++
			continue
		}
		// Skip past the type name + optional whitespace to the `(`.
		end := i + len(matched)
		j := end
		for body[j] != '(' {
			j++
		}
		// Find the matching `)` for the constructor's argument list.
		depth := 1
		k := j + 1
		inStr := false
		for k < len(body) && depth > 0 {
			c := body[k]
			if inStr {
				if c == '\'' {
					if k+1 < len(body) && body[k+1] == '\'' {
						k += 2
						continue
					}
					inStr = false
				}
				k++
				continue
			}
			switch c {
			case '\'':
				inStr = true
			case '(':
				depth++
			case ')':
				depth--
			}
			k++
		}
		// k now points just past the matching ')'. Emit the rewritten form.
		args := body[j+1 : k-1]
		out.WriteString("ROW(")
		out.WriteString(args)
		out.WriteString(")::")
		out.WriteString(pgQualified(targetSchema, matched))
		i = k
	}
	return out.String()
}

// ---------------------------------------------------------------------------
// SQL Server (T-SQL)
//
// translateTSQLScript is the statement loop of the SQL Server source. It
// shares the plan structures (PGTable, PGIndex, …), the DDL builder
// (buildDDL), the copy-list and prerequisite passes with the other
// dialects, and plugs the dialect knowledge in through dialect_hooks.go:
// expressions, view queries and routine bodies go through the hooks
// registered for dialects.KindSQLServer (tsql_visitors.go,
// tsql_routines.go); the object shapes are handled here.
//
// Conventions:
//   - every identifier reaching PG is folded to lower case
//     (normalizeTSQLIdent, the fold dataxfer and the worker use too);
//   - every object keeps its T-SQL schema, mapped by schemaFor when
//     Options.PreserveSourceSchemas is set (httpapi does for kind
//     sqlserver);
//   - source DDL is the inspector's canonical script (one batch per
//     object, constraints inline) or a real T-SQL script (constraints
//     added by ALTER TABLE, comments by sp_addextendedproperty): both
//     shapes are handled.
// ---------------------------------------------------------------------------

// normalizeTSQLIdent folds ONE T-SQL identifier to its PG name: lower
// case. SQL Server's default collations compare identifiers
// case-insensitively, so `[SalesOrderHeader]`, `SalesOrderHeader` and
// `salesorderheader` name the same object; folding keeps PG names
// unquoted-friendly. It must stay identical to dataxfer.FoldSQLServerIdent
// and worker.pgNormalizeIdent (the copy targets the same names).
//
// The folded name is cut to PostgreSQL's 63 bytes on a rune boundary,
// which is what PG does to a longer identifier in DDL (SQL Server allows
// 128 characters, and non-ASCII names pass 63 bytes sooner in UTF-8):
// every name the plan, the copy and the worker use is then the one PG
// stored. Two names that only differ past that point collide; the
// translator reports it (name.fold_collision).
//
// A name that is a PostgreSQL system column (xmin, ctid, …) gets a
// trailing `_` (tsqlAvoidSystemName): every column, reference and copy
// target goes through this one fold, so they all agree on the new name.
func normalizeTSQLIdent(s string) string {
	return tsqlAvoidSystemName(clipUTF8(strings.ToLower(s), pgMaxIdentLen))
}

// pgSystemColumns are the PostgreSQL system column names: a user column
// cannot have one ("column name … conflicts with a system column name"),
// and in a query the bare name reads the system column of the table.
var pgSystemColumns = map[string]bool{
	"tableoid": true, "xmin": true, "cmin": true, "xmax": true, "cmax": true, "ctid": true,
}

// tsqlAvoidSystemName appends `_` to a folded name that is a PostgreSQL
// system column name. T-SQL has no such names, so a source `Xmin` is
// always a user object: the rename applies to every kind of identifier
// alike (a column, its references in views and routines, an alias, a
// variable), which keeps them consistent. Must stay identical to the
// copier's (dataxfer.FoldSQLServerIdent).
func tsqlAvoidSystemName(folded string) string {
	if pgSystemColumns[folded] {
		return folded + "_"
	}
	return folded
}

// tsqlParamName is the PG name of a T-SQL parameter or local variable:
// `@CustomerID` → `customerid`.
func tsqlParamName(s string) string {
	return normalizeTSQLIdent(strings.TrimPrefix(s, "@"))
}

// tsqlState is the per-run state of translateTSQLScript.
type tsqlState struct {
	run *HookRun
	// tables maps tableKey(PG schema, PG name) → Plan.Tables index.
	tables map[string]int
	// srcCols maps a Plan.Tables index to its PG column → source
	// column names (the copy reads the source spelling).
	srcCols map[int]map[string]string
	// colClass maps a Plan.Tables index to its PG column → value class
	// (computed-column proofs).
	colClass map[int]map[string]tsqlClass
	// dayCountCols maps a Plan.Tables index to its datetime /
	// smalldatetime PG columns, whose integer DEFAULT is a day count.
	dayCountCols map[int]map[string]bool
	// lobCols maps a Plan.Tables index to its (max) / text / xml PG
	// columns, which an index INCLUDE list cannot carry on PG.
	lobCols map[int]map[string]bool
	// explicitCopy marks the tables whose copy needs an explicit column
	// list (rowversion / spatial columns, which the copier's catalog
	// default leaves out).
	explicitCopy map[int]bool
	// aliasTypes records every alias type (tsqlUserTypeKey).
	aliasTypes map[string]*ast.CreateType
	// domainBase maps the PG type text of an alias-type domain
	// (`"dbo"."name"`, as column types spell it) to its base PG type,
	// so hooks can classify domain-typed columns (HookRun.TableColumns).
	domainBase map[string]string
	// funcReturns records the return type of every scalar function of
	// the script (sourceObjectKey), for computed-column type inference.
	funcReturns map[string]ast.DataType
	// funcDefs are the functions of the script (sourceObjectKey), and
	// deterministic caches tsqlDeterministicFunc.
	funcDefs      map[string]*ast.CreateFunction
	deterministic map[string]bool
	// procDefs are the procedures of the script (sourceObjectKey), for
	// the INOUT arguments of their callers (tsql_call_args.go).
	procDefs map[string]*ast.CreateProcedure
	// computedTriggers are the computed columns emulated by a trigger
	// (tsql_computed_trigger.go).
	computedTriggers []tsqlComputedTrigger
	// schemas lists the PG schemas objects were emitted in, in first-use
	// order (buildDDL creates them).
	schemas    []string
	schemaSeen map[string]bool
	comments   []*ast.CommentStmt
	triggers   []*ast.CreateTrigger
	// views maps tableKey(PG schema, PG name) → Plan.Views index.
	views map[string]int
	// routines maps "<kind>|" + tableKey(PG schema, PG name) → routine
	// (functions, procedures) for comments.
	routines map[string]tsqlRoutineRef
	// triggerRoutines maps tableKey(PG schema, trigger name) →
	// Plan.Routines indexes (a multi-event AFTER trigger emits one PG
	// trigger per event).
	triggerRoutines map[string][]int
	// triggerNames maps a Plan.Routines index of a trigger to the PG
	// trigger names its DDL creates.
	triggerNames map[int][]string
	// overrideUsed runs parallel to Options.GeneratedOverrides.
	overrideUsed []bool
}

// tsqlRoutineRef locates an emitted function / procedure.
type tsqlRoutineRef struct {
	idx int
	// target is the COMMENT ON target: `"s"."f"(integer, text)`.
	target string
	object string // "FUNCTION" | "PROCEDURE"
}

// schemaFor returns the PG schema of the source schema src (see
// Options.PreserveSourceSchemas): opt.TargetSchema when schemas are not
// preserved, else SchemaPrefix + lower(src), dbo for "".
func (t *translator) schemaFor(src string) string {
	if !t.opt.PreserveSourceSchemas {
		return t.opt.TargetSchema
	}
	if src == "" {
		src = "dbo"
	}
	return t.opt.SchemaPrefix + normalizeTSQLIdent(src)
}

// useSchema is schemaFor for an object the translator emits: the PG
// schema is recorded so buildDDL creates it.
func (t *translator) useSchema(src string) string {
	s := t.schemaFor(src)
	if st := t.tsql; st != nil && !st.schemaSeen[s] {
		st.schemaSeen[s] = true
		st.schemas = append(st.schemas, s)
	}
	return s
}

// emittedSchemaList returns the PG schemas buildDDL creates when schemas
// are preserved: the default schema (dbo's) first when it is used, then
// the others in first-use order; opt.TargetSchema when none was used.
func (t *translator) emittedSchemaList() []string {
	if t.tsql == nil || len(t.tsql.schemas) == 0 {
		return []string{t.schemaFor("")}
	}
	def := t.schemaFor("")
	out := make([]string, 0, len(t.tsql.schemas))
	if t.tsql.schemaSeen[def] {
		out = append(out, def)
	}
	for _, s := range t.tsql.schemas {
		if s != def {
			out = append(out, s)
		}
	}
	return out
}

func (t *translator) translateTSQLScript(stmts []ast.Stmt) {
	st := &tsqlState{
		tables:          map[string]int{},
		srcCols:         map[int]map[string]string{},
		colClass:        map[int]map[string]tsqlClass{},
		dayCountCols:    map[int]map[string]bool{},
		lobCols:         map[int]map[string]bool{},
		explicitCopy:    map[int]bool{},
		aliasTypes:      map[string]*ast.CreateType{},
		domainBase:      map[string]string{},
		funcReturns:     map[string]ast.DataType{},
		funcDefs:        map[string]*ast.CreateFunction{},
		procDefs:        map[string]*ast.CreateProcedure{},
		deterministic:   map[string]bool{},
		schemaSeen:      map[string]bool{},
		views:           map[string]int{},
		routines:        map[string]tsqlRoutineRef{},
		triggerRoutines: map[string][]int{},
		triggerNames:    map[int][]string{},
		overrideUsed:    make([]bool, len(t.opt.GeneratedOverrides)),
	}
	t.tsql = st
	st.run = &HookRun{Kind: t.opt.SourceKind, Schema: t.schemaFor, t: t}
	t.collectTSQLSourceObjects(stmts)
	t.emitTSQLUserTypes(stmts)
	st.run.Caps = t.caps()
	for _, s := range stmts {
		switch x := s.(type) {
		case *ast.CreateSchema:
			t.useSchema(x.Name)
		case *ast.CreateTable:
			t.translateTSQLTable(x)
		case *ast.AlterTable:
			t.translateTSQLAlterTable(x)
		case *ast.CreateIndex:
			t.translateTSQLIndex(x)
		case *ast.CreateView:
			t.translateTSQLView(x)
		case *ast.CreateTrigger:
			// After every table and view: a trigger may precede the
			// view it is created on in a hand-written script.
			st.triggers = append(st.triggers, x)
		case *ast.CreateProcedure:
			t.translateTSQLProcedure(x)
		case *ast.CreateFunction:
			t.translateTSQLFunction(x)
		case *ast.CreateSequence:
			t.translateTSQLSequence(x)
		case *ast.CommentStmt:
			st.comments = append(st.comments, x)
		case *ast.NoopStmt:
			t.translateTSQLNoop(x)
		}
	}
	for _, tr := range st.triggers {
		t.translateTSQLTrigger(tr)
	}
	// After the triggers: the versioning trigger names are kept clear
	// of theirs.
	t.emitTSQLTemporal()
	t.emitTSQLComputedTriggers()
	t.fillTSQLFKRefColumns()
	t.applyTSQLComments()
	t.reportUnusedGeneratedOverrides(st.overrideUsed)
	if pre := hookedPreActions(t.opt.SourceKind, st.run); len(pre) > 0 {
		t.res.Plan.PreActions = append(append([]string{}, pre...), t.res.Plan.PreActions...)
	}
}

// collectTSQLSourceObjects records every object the script creates
// (HookRun.ResolveRelation) and the return type of its scalar functions.
func (t *translator) collectTSQLSourceObjects(stmts []ast.Stmt) {
	t.sourceObjects = map[string]bool{}
	add := func(schema, name string) {
		if name != "" {
			t.sourceObjects[sourceObjectKey(schema, name)] = true
		}
	}
	for _, s := range stmts {
		switch x := s.(type) {
		case *ast.CreateTable:
			add(x.Schema, x.Name)
		case *ast.CreateView:
			add(x.View.Schema, x.View.Name)
		case *ast.CreateProcedure:
			add(x.Schema, x.Name)
			t.tsql.procDefs[sourceObjectKey(x.Schema, x.Name)] = x
		case *ast.CreateFunction:
			add(x.Schema, x.Name)
			t.tsql.funcDefs[sourceObjectKey(x.Schema, x.Name)] = x
			if x.Returns != nil && x.ReturnsTableVar == "" && !x.ReturnsInlineTable {
				t.tsql.funcReturns[sourceObjectKey(x.Schema, x.Name)] = x.Returns
			}
		case *ast.CreateSequence:
			add(x.Schema, x.Name)
		case *ast.CreateType:
			add(x.Schema, x.Name)
		}
	}
}

// registerTSQLUserType records a T-SQL alias / table type under its
// schema-qualified key, and under its bare name when no other schema
// uses that name (unqualified references from another schema).
func (t *translator) registerTSQLUserType(schema, name string, ref UserTypeRef) {
	if t.userTypes == nil {
		t.userTypes = map[string]UserTypeRef{}
	}
	t.userTypes[tsqlUserTypeKey(schema, name)] = ref
	bare := normalizeTSQLIdent(name)
	if prev, ok := t.userTypes[bare]; ok && (prev.Schema != ref.Schema || prev.Name != ref.Name) {
		prev.Kind = "ambiguous"
		t.userTypes[bare] = prev
		return
	}
	t.userTypes[bare] = ref
}

// emitTSQLUserTypes emits every T-SQL user type before anything else:
// alias types as PG domains, then table types as composite types (their
// columns may use the domains). The inspector lists types after the
// tables that use them, so they are registered before any column is
// mapped.
func (t *translator) emitTSQLUserTypes(stmts []ast.Stmt) {
	st := t.tsql
	for _, s := range stmts {
		x, ok := s.(*ast.CreateType)
		if !ok || x.Kind != "alias" || x.BaseType == nil {
			continue
		}
		schema := t.useSchema(x.Schema)
		name := normalizeTSQLIdent(x.Name)
		tr := MapType(t.opt.SourceKind, x.BaseType, name, t.caps())
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			strings.TrimSuffix(pgast.Write([]pgast.Stmt{&pgast.CreateDomain{Schema: schema, Name: name, Type: tr.PG}}), "\n"))
		st.aliasTypes[tsqlUserTypeKey(x.Schema, x.Name)] = x
		st.domainBase[quoteIdent(schema)+"."+quoteIdent(name)] = tr.PG
		t.registerTSQLUserType(x.Schema, x.Name, UserTypeRef{Kind: "domain", Schema: schema, Name: name})
		nullability := "NULL"
		if x.NotNull {
			nullability = "NOT NULL"
		}
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + schema + "." + name,
			Source: "CREATE TYPE " + x.Name + " FROM " + tsqlTypeLabel(x.BaseType) + " " + nullability,
			Target: "CREATE DOMAIN " + pgQuote(schema) + "." + pgQuote(name) + " AS " + tr.PG,
			Reason: "A T-SQL alias type becomes a PostgreSQL domain over the mapped base type. Its NULL / NOT NULL is only the default of the columns that do not state theirs (a column can override it in T-SQL, which a NOT NULL domain would forbid), so it is applied to those columns, not to the domain. Range CHECKs of the base type (tinyint, binary(n)) are put on the columns too.",
			Level:  "info",
		})
		if tr.Warning != "" {
			t.warnSev("type."+schema+"."+name, tsqlWarningKind(tr), tr.Warning, tr.WarningSeverity)
		}
	}
	for _, s := range stmts {
		x, ok := s.(*ast.CreateType)
		if !ok || x.Kind != "table" {
			continue
		}
		schema := t.useSchema(x.Schema)
		name := normalizeTSQLIdent(x.Name)
		parts := make([]string, 0, len(x.TableCols))
		for _, c := range x.TableCols {
			if c.Type == nil {
				continue // computed column of the table type: no stored value
			}
			col := normalizeTSQLIdent(c.Name)
			parts = append(parts, quoteIdent(col)+" "+MapType(t.opt.SourceKind, c.Type, col, t.caps()).PG)
		}
		if len(parts) == 0 {
			continue
		}
		t.res.Plan.PreActions = append(t.res.Plan.PreActions,
			fmt.Sprintf("CREATE TYPE %s.%s AS (%s);", quoteIdent(schema), quoteIdent(name), strings.Join(parts, ", ")))
		t.registerTSQLUserType(x.Schema, x.Name, UserTypeRef{Kind: "composite", Schema: schema, Name: name})
		msg := "T-SQL table type " + x.Name + " emitted as the composite type " + pgQuote(schema) + "." + pgQuote(name) + ": its constraints, keys and defaults are dropped, and a table-valued parameter of this type becomes an array of the composite (unnest() it in the routine body)"
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "type." + schema + "." + name,
			Source: "CREATE TYPE " + x.Name + " AS TABLE (…)",
			Target: "CREATE TYPE " + pgQuote(schema) + "." + pgQuote(name) + " AS (…)",
			Reason: msg,
			Level:  "warn",
		})
		t.warnSev("type."+schema+"."+name, tsqlWarnTableType, msg, SeverityInfo)
	}
}

// tsqlWarningKind is the warning kind of a type mapping (the mapper's
// own kind, "type" by default).
func tsqlWarningKind(tr typeResult) string {
	if tr.WarningKind != "" {
		return tr.WarningKind
	}
	return "type"
}

// tsqlTypeLabel renders a T-SQL data type for explanations and the type
// mapping table.
func tsqlTypeLabel(dt ast.DataType) string {
	switch x := dt.(type) {
	case nil:
		return "(computed)"
	case *ast.CharType:
		name := strings.ToLower(x.Name)
		switch {
		case x.Max:
			return name + "(max)"
		case x.HasLength:
			return fmt.Sprintf("%s(%d)", name, x.Length)
		}
		return name
	case *ast.BinaryType:
		name := strings.ToLower(x.Name)
		if x.Max {
			return name + "(max)"
		}
		return fmt.Sprintf("%s(%d)", name, x.Length)
	case *ast.DecimalType:
		return fmt.Sprintf("%s(%d,%d)", strings.ToLower(x.Name), x.Precision, x.Scale)
	case *ast.FloatType:
		if x.HasPS {
			return fmt.Sprintf("float(%d)", x.Precision)
		}
		return strings.ToLower(x.Name)
	case *ast.TimeType:
		return fmt.Sprintf("time(%d)", x.Fsp)
	case *ast.TSQLType:
		name := strings.ToLower(x.Name)
		if x.HasPrecision {
			return fmt.Sprintf("%s(%d)", name, x.Precision)
		}
		return name
	case *ast.UserDefinedType:
		if x.Schema != "" {
			return x.Schema + "." + x.Name
		}
		return x.Name
	}
	return strings.ToLower(dt.TypeName())
}

// ---------------------------------------------------------------------------
// T-SQL tables
// ---------------------------------------------------------------------------

func (t *translator) translateTSQLTable(s *ast.CreateTable) {
	st := t.tsql
	if s.Temporary {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "table." + s.Name,
			Source: "CREATE TABLE " + s.Name,
			Target: "(skipped)",
			Reason: "A T-SQL #temporary table is session data, not part of the migrated schema.",
			Level:  "info",
		})
		return
	}
	srcSchema := s.Schema
	if srcSchema == "" {
		srcSchema = "dbo"
	}
	schema := t.useSchema(srcSchema)
	name := normalizeTSQLIdent(s.Name)
	key := t.tableKey(schema, name)
	if prev, dup := st.tables[key]; dup {
		first := t.res.Plan.Tables[prev]
		if first.SourceSchema != srcSchema || first.SourceName != s.Name {
			// Two source tables fold to one PG name: they differ by case
			// (a case-sensitive _CS_ / _BIN2 database) or only past the
			// 63 bytes PG keeps. Migrating one silently would drop the
			// other, and both copies would target the same PG table.
			t.tsqlFoldCollision("table."+schema+"."+name,
				"source tables "+first.SourceSchema+"."+first.SourceName+" and "+srcSchema+"."+s.Name+" both become the PostgreSQL table "+schema+"."+name+
					" (identifiers are folded to lower case and cut to 63 bytes): only the first is created. Rename one of them on the source (or migrate it separately) before the migration")
			return
		}
		t.warnSev("table."+schema+"."+name, "table.duplicate",
			"table "+schema+"."+name+" is created twice by the source script; only the first definition is migrated", SeverityInfo)
		return
	}
	idx := len(t.res.Plan.Tables)
	tbl := PGTable{Schema: schema, Name: name, SourceSchema: srcSchema, SourceName: s.Name}
	srcCols := map[string]string{}
	classes := map[string]tsqlClass{}
	dayCount := map[string]bool{}
	lob := map[string]bool{}

	// Pass 1: column shapes (types, nullability, identity).
	s = t.tsqlDropFoldedColumnDups(idx, s, schema, name, srcSchema)
	for _, c := range s.Columns {
		col := t.tsqlColumnShape(idx, &tbl, c)
		srcCols[col.Name] = c.Name
		if c.Type != nil {
			classes[col.Name] = t.tsqlClassOf(c.Type)
			dayCount[col.Name] = t.tsqlDayCountType(c.Type)
			lob[col.Name] = t.tsqlLOBType(c.Type)
		}
		tbl.Columns = append(tbl.Columns, col)
	}
	// Pass 1.5: computed column types, inferred from their expression
	// (T-SQL computed columns declare none) once every plain column is
	// typed.
	for i, c := range s.Columns {
		if c.Generated == nil {
			continue
		}
		pgType, class := t.inferTSQLExprType(c.Generated.Expr, &tbl, classes)
		if pgType == "" {
			pgType, class = "text", tsqlClassText
			msg := "the type of computed column " + schema + "." + name + "." + tbl.Columns[i].Name +
				" could not be inferred from its expression (T-SQL computed columns declare no type): created as text, its values are copied from the source"
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + schema + "." + name + "." + tbl.Columns[i].Name,
				Source: "AS (" + pgast.WriteExpr(c.Generated.Expr) + ")",
				Target: "text",
				Reason: msg,
				Level:  "warn",
			})
			t.warnSev(schema+"."+name+"."+tbl.Columns[i].Name, "table.computed_type_unknown", msg, SeverityInfo)
		}
		tbl.Columns[i].Type = pgType
		classes[tbl.Columns[i].Name] = class
	}
	st.colClass[idx] = classes
	st.dayCountCols[idx] = dayCount
	st.lobCols[idx] = lob

	// Pass 2: expressions (DEFAULT, computed), which may reference any
	// column.
	ctx := &ExprCtx{Run: st.run, Object: "table." + schema + "." + name, DefaultSchema: srcSchema, Columns: pgColumnTypes(&tbl)}
	for i, c := range s.Columns {
		col := &tbl.Columns[i]
		if c.HasDefault && c.Default != nil {
			col.Default = t.tsqlDefault(c.Default, classes[col.Name] == tsqlClassBool, dayCount[col.Name], ctx)
			if c.DefaultName != "" {
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: "table." + schema + "." + name + "." + col.Name,
					Source: "CONSTRAINT " + c.DefaultName + " DEFAULT",
					Target: "DEFAULT " + col.Default,
					Reason: "PostgreSQL column defaults are not named constraints: the default is kept, its constraint name " + c.DefaultName + " is not.",
					Level:  "info",
				})
			}
		}
		if c.Generated != nil {
			t.tsqlComputedColumn(&tbl, i, s, c, ctx, classes)
		}
	}

	if s.SystemVersioned || len(s.Periods) > 0 {
		if tv := t.tsqlTemporalEmulation(s, srcSchema); tv != nil {
			tbl.TSQLTemporal = tv
			t.tsqlTemporalHidden(s, schema+"."+name)
		} else {
			t.tsqlTemporalTable(s, schema, name)
		}
	}

	t.res.Plan.Tables = append(t.res.Plan.Tables, tbl)
	st.tables[key] = idx
	st.srcCols[idx] = srcCols
	for _, cons := range s.Constraints {
		t.tsqlAddConstraint(idx, srcSchema, cons)
	}
	for _, ix := range s.Indexes {
		t.tsqlAddIndex(idx, ix.Name, ix.Unique, ix.Columns, nil, nil, "", srcSchema)
	}
	t.emitTSQLIdentityRestarts(idx)
}

// tsqlColumnShape translates a column definition's type, nullability,
// identity and attributes (not its expressions) for the table at
// Plan.Tables index idx (tbl, not appended yet).
func (t *translator) tsqlColumnShape(idx int, tbl *PGTable, c *ast.ColumnDef) PGColumn {
	st := t.tsql
	pgName := normalizeTSQLIdent(c.Name)
	obj := tbl.Schema + "." + tbl.Name + "." + pgName
	if folded := clipUTF8(strings.ToLower(c.Name), pgMaxIdentLen); pgSystemColumns[folded] {
		t.tsqlSystemColumnRenamed("table."+obj, tbl.SourceSchema+"."+tbl.SourceName+"."+c.Name+" → "+pgName)
	}
	col := PGColumn{Name: pgName, NotNull: c.NotNull}
	if c.Type != nil {
		tr := MapType(t.opt.SourceKind, c.Type, pgName, t.caps())
		col.Type = tr.PG
		col.Check = tr.Check
		if ud, ok := c.Type.(*ast.UserDefinedType); ok {
			if alias := st.aliasTypes[tsqlUserTypeKey(ud.Schema, ud.Name)]; alias != nil {
				// The alias' nullability is the column default; its base
				// type's range CHECK goes on the column (a domain CHECK
				// would need VALUE, the mapper writes column checks).
				if !c.HasNullable && alias.NotNull {
					col.NotNull = true
				}
				col.Check = MapType(t.opt.SourceKind, alias.BaseType, pgName, t.caps()).Check
			}
		}
		if tr.Note != "" {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: tsqlTypeLabel(c.Type), Target: tr.PG, Reason: tr.Note, Level: "info",
			})
		}
		if tr.Warning != "" {
			t.warnSev(obj, tsqlWarningKind(tr), tr.Warning, tr.WarningSeverity)
		}
		t.res.TypeMappings = append(t.res.TypeMappings, TypeMapping{
			Object: obj, MySQL: tsqlTypeLabel(c.Type), PG: tr.PG, Note: tr.Note,
		})
		switch x := c.Type.(type) {
		case *ast.TSQLType:
			switch x.Name {
			case "ROWVERSION", "TIMESTAMP", "GEOGRAPHY", "GEOMETRY":
				// The copier's catalog default leaves these out: the
				// table needs an explicit copy list.
				st.explicitCopy[idx] = true
			}
		}
	}
	if c.AutoInc {
		t.tsqlIdentity(&col, c, obj)
	}
	if c.RowGUIDCol {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "ROWGUIDCOL", Target: "(attribute dropped)",
			Reason: "ROWGUIDCOL only designates the column $ROWGUID refers to (merge replication, FILESTREAM). The uuid column and its default are migrated.",
			Level:  "info",
		})
	}
	if c.Sparse {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "SPARSE", Target: "(attribute dropped)",
			Reason: "SPARSE is a T-SQL storage optimisation for mostly-NULL columns; PostgreSQL stores NULLs in the row's null bitmap at no cost.",
			Level:  "info",
		})
	}
	if c.FileStream {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "FILESTREAM", Target: "bytea",
			Reason: "FILESTREAM stores varbinary(max) data in the file system; PostgreSQL stores the bytes in the table (TOAST).",
			Level:  "info",
		})
	}
	if c.Collation != "" {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "COLLATE " + c.Collation, Target: "(database collation)",
			Reason: "T-SQL collations have no PostgreSQL counterpart by name; the column uses the target database collation. A case- or accent-insensitive collation (_CI_, _AI_) compares differently: use citext or a nondeterministic ICU collation where the application relies on it.",
			Level:  "info",
		})
	}
	if c.Invisible {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "HIDDEN", Target: "(visible column)",
			Reason: "PostgreSQL has no hidden columns: the period column appears in SELECT *.",
			Level:  "info",
		})
	}
	return col
}

// tsqlIdentity turns an IDENTITY column into a PG identity column
// (GENERATED BY DEFAULT: the copy inserts the source values) with the
// source seed and increment.
func (t *translator) tsqlIdentity(col *PGColumn, c *ast.ColumnDef, obj string) {
	col.NotNull = true
	col.Identity = true
	switch col.Type {
	case "smallint", "integer", "bigint":
	default:
		// IDENTITY on decimal(p,0) / numeric(p,0): PG identity columns
		// are integer-typed.
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: tsqlTypeLabel(c.Type) + " IDENTITY", Target: "bigint GENERATED BY DEFAULT AS IDENTITY",
			Reason: "PostgreSQL identity columns must be smallint, integer or bigint: the decimal identity column becomes bigint.",
			Level:  "info",
		})
		col.Type = "bigint"
	}
	seed, inc := c.IdentitySeed, c.IdentityIncrement
	if !c.HasIdentityArgs || inc == 0 {
		seed, inc = 1, 1
	}
	opts := &PGIdentityOptions{Start: seed, Increment: inc}
	// PG's default bounds are MINVALUE 1 (ascending) / MAXVALUE -1
	// (descending): a seed outside them needs the bound moved.
	if inc > 0 && seed < 1 {
		v := seed
		opts.MinValue = &v
	}
	if inc < 0 && seed > -1 {
		v := seed
		opts.MaxValue = &v
	}
	if c.HasIdentityArgs && (seed != 1 || inc != 1) {
		col.IdentityOptions = opts
	} else if opts.MinValue != nil || opts.MaxValue != nil {
		col.IdentityOptions = opts
	}
	reason := fmt.Sprintf("T-SQL IDENTITY(%d,%d) → PG identity column. GENERATED BY DEFAULT lets the copy insert the source values; the sequence is moved past them after the copy.", seed, inc)
	if c.NotForReplication {
		reason += " NOT FOR REPLICATION has no PG counterpart."
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: obj, Source: fmt.Sprintf("IDENTITY(%d,%d)", seed, inc),
		Target: "GENERATED BY DEFAULT AS IDENTITY", Reason: reason, Level: "info",
	})
}

// emitTSQLIdentityRestarts appends, for every identity column of the
// table at Plan.Tables index idx, the post-copy statement moving its
// sequence past the copied values (T-SQL: the next identity is the
// largest value plus the increment, or the seed of an empty table; the
// smallest value for a descending identity):
//
//	SELECT setval(pg_get_serial_sequence('"s"."t"', 'c'),
//	  GREATEST(<seed>, COALESCE((SELECT max("c")::bigint FROM "s"."t") + <inc>, <seed>)), false);
func (t *translator) emitTSQLIdentityRestarts(idx int) {
	tbl := &t.res.Plan.Tables[idx]
	rel := quoteIdent(tbl.Schema) + "." + quoteIdent(tbl.Name)
	for _, c := range tbl.Columns {
		if !c.Identity {
			continue
		}
		seed, inc := int64(1), int64(1)
		if c.IdentityOptions != nil {
			seed, inc = c.IdentityOptions.Start, c.IdentityOptions.Increment
		}
		agg, bound := "max", "GREATEST"
		if inc < 0 {
			agg, bound = "min", "LEAST"
		}
		t.res.Plan.PostActions = append(t.res.Plan.PostActions,
			fmt.Sprintf("SELECT setval(pg_get_serial_sequence(%s, %s), %s(%d, COALESCE((SELECT %s(%s)::bigint FROM %s) + (%d), %d)), false);",
				sqlStringLit(rel), sqlStringLit(c.Name), bound, seed, agg, quoteIdent(c.Name), rel, inc, seed))
	}
}

// tsqlTemporalTable reports a system-versioned (temporal) table: the
// current rows and the period columns are migrated as a plain table, the
// history is not emulated in this version.
func (t *translator) tsqlTemporalTable(s *ast.CreateTable, schema, name string) {
	obj := schema + "." + name
	period := ""
	for _, p := range s.Periods {
		period = " PERIOD FOR SYSTEM_TIME (" + p.StartCol + ", " + p.EndCol + ")"
	}
	history := "its history table"
	if s.HistoryTable != nil {
		h := s.HistoryTable.Name
		if s.HistoryTable.Schema != "" {
			h = s.HistoryTable.Schema + "." + h
		}
		history = "its history table " + h
	}
	msg := "system-versioned temporal table " + obj + ": the current rows and the period columns are migrated as a plain table, but " + history +
		" (the closed row versions) is not migrated, the period columns are no longer maintained, and FOR SYSTEM_TIME queries have no PostgreSQL equivalent (temporal tables are not emulated in this version)"
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "table." + obj,
		Source: "WITH (SYSTEM_VERSIONING = ON)" + period,
		Target: "plain table (history not migrated)",
		Reason: msg,
		Level:  "warn",
	})
	t.warnSev("table."+obj, "table.temporal_not_emulated", msg, SeverityBlocking)
}

// tsqlTable returns the Plan.Tables index of the table a source
// reference names (resolved like SQL Server does from defaultSchema), or
// -1.
func (t *translator) tsqlTable(srcSchema, srcName, defaultSchema string) int {
	schema, name := t.tsql.run.ResolveRelation(srcSchema, srcName, defaultSchema)
	if idx, ok := t.tsql.tables[t.tableKey(schema, name)]; ok {
		return idx
	}
	return -1
}

func (t *translator) translateTSQLAlterTable(s *ast.AlterTable) {
	idx := t.tsqlTable(s.Table.Schema, s.Table.Name, "dbo")
	if idx < 0 {
		return
	}
	srcSchema := t.res.Plan.Tables[idx].SourceSchema
	for _, act := range s.Actions {
		switch act.Kind {
		case "ADD_CONSTRAINT":
			if act.Constraint != nil {
				t.tsqlAddConstraint(idx, srcSchema, act.Constraint)
			}
		case "SET_DEFAULT":
			tbl := &t.res.Plan.Tables[idx]
			ci := columnIndex(tbl.Columns, normalizeTSQLIdent(act.DropName))
			if ci < 0 || act.Default == nil {
				continue
			}
			ctx := &ExprCtx{Run: t.tsql.run, Object: "table." + tbl.Schema + "." + tbl.Name, DefaultSchema: srcSchema, Columns: pgColumnTypes(tbl)}
			cn := tbl.Columns[ci].Name
			tbl.Columns[ci].Default = t.tsqlDefault(act.Default, t.tsql.colClass[idx][cn] == tsqlClassBool, t.tsql.dayCountCols[idx][cn], ctx)
		case "ADD_COLUMN":
			if act.Column == nil || act.Column.Generated != nil {
				continue
			}
			tbl := &t.res.Plan.Tables[idx]
			col := t.tsqlColumnShape(idx, tbl, act.Column)
			if act.Column.HasDefault && act.Column.Default != nil {
				ctx := &ExprCtx{Run: t.tsql.run, Object: "table." + tbl.Schema + "." + tbl.Name, DefaultSchema: srcSchema, Columns: pgColumnTypes(tbl)}
				col.Default = t.tsqlDefault(act.Column.Default, t.tsqlClassOf(act.Column.Type) == tsqlClassBool, t.tsqlDayCountType(act.Column.Type), ctx)
			}
			tbl.Columns = append(tbl.Columns, col)
			t.tsql.srcCols[idx][col.Name] = act.Column.Name
			t.tsql.colClass[idx][col.Name] = t.tsqlClassOf(act.Column.Type)
			t.tsql.dayCountCols[idx][col.Name] = t.tsqlDayCountType(act.Column.Type)
			t.tsql.lobCols[idx][col.Name] = t.tsqlLOBType(act.Column.Type)
		}
	}
}

// tsqlAddConstraint adds a table constraint (inline or ALTER TABLE …
// ADD CONSTRAINT) to the table at Plan.Tables index idx. srcSchema is
// the table's source schema (unqualified FK references resolve from it).
func (t *translator) tsqlAddConstraint(idx int, srcSchema string, cons ast.TableConstraint) {
	st := t.tsql
	tbl := &t.res.Plan.Tables[idx]
	obj := tbl.Schema + "." + tbl.Name
	switch c := cons.(type) {
	case *ast.PKConstraint:
		if len(tbl.PK) > 0 {
			return
		}
		for _, col := range c.Columns {
			tbl.PK = append(tbl.PK, normalizeTSQLIdent(col.Name))
		}
		tbl.PKName = normalizeTSQLIdent(c.Name)
	case *ast.UQConstraint:
		t.tsqlAddIndex(idx, c.Name, true, c.Columns, nil, nil, "", srcSchema)
	case *ast.FKConstraint:
		refSchema, refTable := st.run.ResolveRelation(c.RefSchema, c.RefTable, srcSchema)
		cols := make([]string, len(c.Columns))
		for i, col := range c.Columns {
			cols[i] = normalizeTSQLIdent(col)
		}
		refCols := make([]string, len(c.RefColumns))
		for i, col := range c.RefColumns {
			refCols[i] = normalizeTSQLIdent(col)
		}
		name := normalizeTSQLIdent(c.Name)
		if name == "" {
			name = "fk_" + tbl.Name + "_" + strings.Join(cols, "_")
		}
		t.res.Plan.ForeignKeys = append(t.res.Plan.ForeignKeys, PGForeignKey{
			Schema: tbl.Schema, Table: tbl.Name, Name: name,
			Columns: cols, RefSchema: refSchema, RefTable: refTable, RefColumns: refCols,
			OnDelete: c.OnDelete, OnUpdate: c.OnUpdate,
			NotValid: c.State.NoValidate,
		})
		if c.State.NoValidate {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + obj + ".constraint." + name, Source: "WITH NOCHECK … FOREIGN KEY (not trusted)",
				Target: "FOREIGN KEY … NOT VALID (not validated)",
				Reason: "SQL Server does not guarantee the existing rows of an untrusted foreign key: PostgreSQL adds it NOT VALID, enforced for new and updated rows only, and does not VALIDATE it (the copied rows may violate it). Clean the orphans and run ALTER TABLE … VALIDATE CONSTRAINT to make it trusted.",
				Level:  "info",
			})
		}
		if c.NotForReplication {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + obj + ".constraint." + name, Source: "FOREIGN KEY … NOT FOR REPLICATION",
				Target: "FOREIGN KEY (always enforced)",
				Reason: "NOT FOR REPLICATION exempts replication agents from the constraint; PostgreSQL enforces it for every session (logical replication applies changes as a replica session where triggers but not constraints can be skipped).",
				Level:  "info",
			})
		}
	case *ast.CheckConstraint:
		// Read before the rewrite, which works in place on the source tree.
		fns := t.tsqlUserFunctionsCalled(c.Expr)
		ctx := &ExprCtx{Run: st.run, Object: "table." + obj, DefaultSchema: srcSchema, Columns: pgColumnTypes(tbl)}
		e := tsqlStripParens(t.tsqlDDLExpr(tsqlStripParens(c.Expr), ctx))
		if len(fns) > 0 {
			name := normalizeTSQLIdent(c.Name)
			t.res.Plan.DeferredChecks = append(t.res.Plan.DeferredChecks, PGDeferredCheck{
				Schema: tbl.Schema, Table: tbl.Name, Name: name, Expr: pgast.WriteExpr(e),
				NotValid: c.State.NoValidate, Functions: fns,
			})
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + obj + ".constraint." + name, Source: "CHECK (… " + strings.Join(fns, ", ") + "(…) …)",
				Target: "ALTER TABLE … ADD CONSTRAINT … CHECK (after the routines)",
				Reason: "The CHECK calls user function(s) " + strings.Join(fns, ", ") + ", which are created after the tables (create_routine steps): it is added by ALTER TABLE once they exist, and checks the copied rows then.",
				Level:  "info",
			})
		} else {
			tbl.Checks = append(tbl.Checks, pgast.WriteExpr(e))
			tbl.CheckNames = append(tbl.CheckNames, normalizeTSQLIdent(c.Name))
		}
		if c.NotForReplication {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "table." + obj + ".constraint." + normalizeTSQLIdent(c.Name), Source: "CHECK … NOT FOR REPLICATION",
				Target: "CHECK (always enforced)",
				Reason: "NOT FOR REPLICATION exempts replication agents from the CHECK; PostgreSQL enforces it for every session.",
				Level:  "info",
			})
		}
	}
}

// tsqlUserFunctionsCalled returns the PG "schema.name" of the user
// functions of the source script that e calls, in order of first call,
// read on the T-SQL AST (a scalar UDF call is schema-qualified).
func (t *translator) tsqlUserFunctionsCalled(e ast.Expr) []string {
	var out []string
	seen := map[string]bool{}
	ast.Walk(tsqlVisitFunc(func(n ast.Node) bool {
		f, ok := n.(*ast.FuncCall)
		if !ok {
			return true
		}
		if def := t.tsql.funcDefs[tsqlFuncKey(f.Name)]; def != nil {
			ref := t.schemaFor(def.Schema) + "." + normalizeTSQLIdent(def.Name)
			if !seen[ref] {
				seen[ref] = true
				out = append(out, ref)
			}
		}
		return true
	}), e)
	return out
}

// tsqlAddIndex adds an index (UNIQUE constraint, inline INDEX, CREATE
// INDEX) on the table at Plan.Tables index idx. include are the INCLUDE
// columns, where the filter predicate (nil for a full index), clustered
// the CLUSTERED / NONCLUSTERED keyword.
func (t *translator) tsqlAddIndex(idx int, srcName string, unique bool, keys []ast.IndexedCol, include []string, where ast.Expr, clustered, srcSchema string) {
	tbl := &t.res.Plan.Tables[idx]
	cols := make([]string, len(keys))
	dirs := make([]string, len(keys))
	hasDir := false
	for i, k := range keys {
		cols[i] = normalizeTSQLIdent(k.Name)
		if strings.EqualFold(k.Order, "DESC") {
			dirs[i] = "DESC"
			hasDir = true
		}
	}
	name := normalizeTSQLIdent(srcName)
	if name == "" {
		prefix := "idx_"
		if unique {
			prefix = "uq_"
		}
		name = prefix + tbl.Name + "_" + strings.Join(cols, "_")
	}
	pgIdx := PGIndex{Schema: tbl.Schema, Table: tbl.Name, Name: name, Unique: unique, Columns: cols}
	if hasDir {
		pgIdx.ColumnDirs = dirs
	}
	obj := tbl.Schema + "." + tbl.Name + "." + name
	for _, c := range include {
		pc := normalizeTSQLIdent(c)
		if t.tsql.lobCols[idx][pc] {
			// SQL Server keeps a (max) INCLUDE column off-row; PG
			// stores INCLUDE columns in the index entry, which holds
			// at most 2704 bytes: one long value fails CREATE INDEX.
			// The index keeps its keys and filter, without that column.
			t.warnSev("index."+obj, tsqlWarnIncludeLOB,
				"INCLUDE column "+pc+" of index "+obj+" dropped: a (max) / text / xml column does not fit in a PostgreSQL index entry (2704 bytes); the index no longer covers it", SeverityInfo)
			continue
		}
		pgIdx.Include = append(pgIdx.Include, pc)
	}
	if where != nil {
		ctx := &ExprCtx{Run: t.tsql.run, Object: "index." + obj, DefaultSchema: srcSchema, Columns: pgColumnTypes(tbl)}
		pgIdx.Where = pgast.WriteExpr(tsqlStripParens(t.tsqlDDLExpr(tsqlStripParens(where), ctx)))
	}
	if strings.EqualFold(clustered, "CLUSTERED") {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "index." + obj, Source: "CLUSTERED INDEX", Target: "B-tree index",
			Reason: "A T-SQL clustered index stores the table in index order. PostgreSQL tables are heaps: the index is created as a regular B-tree; `CLUSTER " + quoteIdent(tbl.Schema) + "." + quoteIdent(tbl.Name) + " USING " + quoteIdent(name) + "` reorders the rows once if locality matters.",
			Level:  "info",
		})
	}
	if unique {
		for _, c := range cols {
			if ci := columnIndex(tbl.Columns, c); ci >= 0 && !tbl.Columns[ci].NotNull && where == nil {
				t.res.Explanations = append(t.res.Explanations, Explanation{
					Object: "index." + obj, Source: "UNIQUE on nullable column " + c, Target: "UNIQUE (NULLs distinct)",
					Reason: "SQL Server lets a unique key hold one NULL only; PostgreSQL treats NULLs as distinct and accepts several. Add NULLS NOT DISTINCT (PostgreSQL 15+) to the index if the application relies on the T-SQL behaviour.",
					Level:  "info",
				})
				break
			}
		}
	}
	t.res.Plan.Indexes = append(t.res.Plan.Indexes, pgIdx)
}

func (t *translator) translateTSQLIndex(s *ast.CreateIndex) {
	idx := t.tsqlTable(s.Table.Schema, s.Table.Name, "dbo")
	if idx < 0 {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "index." + normalizeTSQLIdent(s.Name),
			Source: "CREATE INDEX " + s.Name + " ON " + s.Table.Name,
			Target: "(skipped)",
			Reason: "The indexed relation is not a migrated table (an indexed view, or a table outside the script). PostgreSQL has no indexed views: use a materialized view with its own indexes if the precomputation matters.",
			Level:  "info",
		})
		return
	}
	t.tsqlAddIndex(idx, s.Name, s.Unique, s.Columns, s.Include, s.Where, s.Clustered, t.res.Plan.Tables[idx].SourceSchema)
}

// fillTSQLFKRefColumns completes the FKs written `REFERENCES t` without a
// column list: they reference the primary key of t, which the PG DDL
// must name explicitly.
func (t *translator) fillTSQLFKRefColumns() {
	for i := range t.res.Plan.ForeignKeys {
		fk := &t.res.Plan.ForeignKeys[i]
		if len(fk.RefColumns) > 0 {
			continue
		}
		if idx, ok := t.tsql.tables[t.tableKey(fk.RefSchema, fk.RefTable)]; ok {
			fk.RefColumns = append([]string{}, t.res.Plan.Tables[idx].PK...)
		}
	}
}

// computeTSQLCopyColumns sets PGTable.CopyColumns on the SQL Server
// tables whose copy cannot use the copier's catalog default (computed,
// rowversion and spatial columns excluded): tables with computed columns
// created plain (CopiedGenerated) and tables with rowversion / spatial
// columns. The list holds the SOURCE column names (the copier selects
// them from SQL Server and folds them for PG), generated PG columns
// excluded.
func (t *translator) computeTSQLCopyColumns() {
	if t.tsql == nil {
		return
	}
	for i := range t.res.Plan.Tables {
		tbl := &t.res.Plan.Tables[i]
		if !t.tsql.explicitCopy[i] && len(tbl.CopiedGenerated) == 0 {
			continue
		}
		src := t.tsql.srcCols[i]
		cols := make([]string, 0, len(tbl.Columns))
		for _, c := range tbl.Columns {
			if c.Generated != nil {
				continue
			}
			name := c.Name
			if s, ok := src[c.Name]; ok {
				name = s
			}
			cols = append(cols, name)
		}
		tbl.CopyColumns = cols
	}
	// The history table emitTSQLTemporal appended for an emulated
	// system-versioned table copies every column of the current table
	// by its source name: the source history table stores them all as
	// plain columns (computed ones included), and the copier's catalog
	// default would leave rowversion / spatial columns out while the PG
	// history table declares them.
	for i := range t.res.Plan.Tables {
		cur := &t.res.Plan.Tables[i]
		tv := cur.TSQLTemporal
		if tv == nil || !tv.CopyHistory {
			continue
		}
		hi, ok := t.tsql.tables[t.tableKey(tv.HistorySchema, tv.HistoryTable)]
		if !ok {
			continue
		}
		src := t.tsql.srcCols[i]
		cols := make([]string, 0, len(cur.Columns))
		for _, c := range cur.Columns {
			name := c.Name
			if s, ok := src[c.Name]; ok {
				name = s
			}
			cols = append(cols, name)
		}
		t.res.Plan.Tables[hi].CopyColumns = cols
	}
}

// ---------------------------------------------------------------------------
// T-SQL DDL expressions (DEFAULT, CHECK, computed columns, index filters)
// ---------------------------------------------------------------------------

// tsqlDDLExpr runs the registered SQL Server expression rewriter over a
// DDL expression, then turns the sequence references it left
// (`NEXT VALUE FOR s.seq`) into nextval() on the PG sequence. The T-SQL
// visitors already rewrite them the same way; this pass keeps the core
// correct when no hook is registered.
func (t *translator) tsqlDDLExpr(e ast.Expr, ctx *ExprCtx) ast.Expr {
	if e == nil {
		return nil
	}
	e = rewriteHookedExpr(t.opt.SourceKind, e, ctx)
	out, _ := ast.Rewrite(e, func(n ast.Node) ast.Node {
		sr, ok := n.(*ast.SequenceRef)
		if !ok || !strings.EqualFold(sr.Op, "NEXTVAL") {
			return n
		}
		schema, name := t.tsql.run.ResolveRelation(sr.Schema, sr.Name, ctx.DefaultSchema)
		return &ast.FuncCall{Name: "nextval", Args: []ast.Expr{
			&ast.Literal{Kind: "string", Text: quoteIdent(schema) + "." + quoteIdent(name), P: sr.P},
		}, P: sr.P}
	}).(ast.Expr)
	if out == nil {
		return e
	}
	return out
}

// tsqlStripParens removes the parentheses SQL Server's catalog wraps
// around stored expressions (`((0))`, `(getdate())`, `([qty]>(0))`):
// every outer pair, and the pairs around a literal operand anywhere.
// Operator precedence never depends on them: a pair around a literal
// or a lone call is redundant, and an outer pair is supplied again by
// the DDL clause (CHECK (…), WHERE (…), GENERATED ALWAYS AS (…)) or is
// not needed by DEFAULT.
func tsqlStripParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok || p.Inner == nil {
			break
		}
		e = p.Inner
	}
	if e == nil {
		return nil
	}
	out, ok := ast.Rewrite(e, func(n ast.Node) ast.Node {
		p, ok := n.(*ast.ParenExpr)
		if !ok {
			return n
		}
		switch p.Inner.(type) {
		case *ast.Literal, *ast.Ident, *ast.FuncCall, *ast.ParenExpr:
			return p.Inner
		case *ast.UnaryExpr:
			if _, lit := p.Inner.(*ast.UnaryExpr).Rhs.(*ast.Literal); lit {
				return p.Inner
			}
		}
		return n
	}).(ast.Expr)
	if !ok {
		return e
	}
	return out
}

// tsqlDefault renders a column (or parameter) DEFAULT; boolean is set for
// a bit column / parameter (boolean on PG, directly or through a domain),
// dayCount for a datetime / smalldatetime one (tsqlDayCountType).
func (t *translator) tsqlDefault(e ast.Expr, boolean, dayCount bool, ctx *ExprCtx) string {
	e = tsqlStripParens(t.tsqlDDLExpr(tsqlStripParens(e), ctx))
	if dayCount && tsqlIntegerConst(e) {
		// SQL Server converts an integer to datetime / smalldatetime as
		// a number of days from 1900-01-01 (DEFAULT 0 is 1900-01-01
		// 00:00); PG has no integer → timestamp conversion and refuses
		// the DEFAULT. Same day, written as a date sum.
		return pgast.WriteExpr(tsqlDayCountDate(e))
	}
	if boolean {
		// bit DEFAULT (0) / (1): PG has no implicit integer → boolean
		// conversion in a DEFAULT.
		if lit, ok := e.(*ast.Literal); ok && lit.Kind == "number" {
			switch lit.Text {
			case "0":
				return "false"
			case "1":
				return "true"
			}
		}
	}
	return pgast.WriteExpr(e)
}

// tsqlDayCountType reports whether dt is datetime or smalldatetime
// (directly or through an alias type): the only T-SQL types an integer
// converts to implicitly, as a day count from 1900-01-01 (datetime2, date
// and datetimeoffset refuse the conversion).
func (t *translator) tsqlDayCountType(dt ast.DataType) bool {
	switch x := dt.(type) {
	case *ast.TSQLType:
		return x.Name == "DATETIME" || x.Name == "SMALLDATETIME"
	case *ast.UserDefinedType:
		if t.tsql != nil {
			if alias := t.tsql.aliasTypes[tsqlUserTypeKey(x.Schema, x.Name)]; alias != nil && alias.BaseType != nil {
				return t.tsqlDayCountType(alias.BaseType)
			}
		}
	}
	return false
}

// tsqlLOBType reports whether dt is a large-object type: varchar /
// nvarchar / varbinary (max), text, ntext, image or xml (directly or
// through an alias type).
func (t *translator) tsqlLOBType(dt ast.DataType) bool {
	switch x := dt.(type) {
	case *ast.CharType:
		return x.Max
	case *ast.BinaryType:
		return x.Max
	case *ast.TextType:
		return true
	case *ast.TSQLType:
		return x.Name == "NTEXT" || x.Name == "IMAGE" || x.Name == "XML"
	case *ast.UserDefinedType:
		if t.tsql != nil {
			if alias := t.tsql.aliasTypes[tsqlUserTypeKey(x.Schema, x.Name)]; alias != nil && alias.BaseType != nil {
				return t.tsqlLOBType(alias.BaseType)
			}
		}
	}
	return false
}

// tsqlIntegerConst reports whether e is an integer constant: integer
// literals combined by unary - / +, binary + - * and parentheses (the
// shape SQL Server stores a numeric DEFAULT in, `((0))`,
// `(((2000)-(1))-(1))`). Its value is the same on PG.
func tsqlIntegerConst(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Literal:
		return x.Kind == "number" && tsqlIsIntegerToken(x.Text)
	case *ast.ParenExpr:
		return tsqlIntegerConst(x.Inner)
	case *ast.UnaryExpr:
		return (x.Op == "-" || x.Op == "+") && tsqlIntegerConst(x.Rhs)
	case *ast.BinaryExpr:
		return (x.Op == "+" || x.Op == "-" || x.Op == "*") && tsqlIntegerConst(x.Lhs) && tsqlIntegerConst(x.Rhs)
	}
	return false
}

// tsqlDayCountDate is the PG timestamp n days after 1900-01-01, for the
// integer constant n: CAST(CAST('1900-01-01' AS date) + (n) AS timestamp)
// (date + integer adds days).
func tsqlDayCountDate(n ast.Expr) ast.Expr {
	return &ast.CastExpr{
		Expr: &ast.BinaryExpr{
			Op:  "+",
			Lhs: &ast.CastExpr{Expr: &ast.Literal{Kind: "string", Text: "1900-01-01"}, Type: &ast.PGType{Name: "date"}},
			Rhs: &ast.ParenExpr{Inner: n},
		},
		Type: &ast.PGType{Name: "timestamp"},
	}
}

// tsqlComputedColumn translates the computed column tbl.Columns[i]
// (source c, typed by pass 1.5). A user override wins. A PERSISTED column
// whose expression squishy proves immutable and identical on PG becomes
// GENERATED ALWAYS AS (…) STORED; any other one (non-persisted, or an
// expression with user functions, getdate(), newid(), text conversions
// PG prints differently, …) becomes a plain column whose values the copy
// reads from the source (CopiedGenerated), with a blocking prerequisite.
func (t *translator) tsqlComputedColumn(tbl *PGTable, i int, s *ast.CreateTable, c *ast.ColumnDef, ctx *ExprCtx, classes map[string]tsqlClass) {
	col := &tbl.Columns[i]
	obj := tbl.Schema + "." + tbl.Name + "." + col.Name
	src := pgast.WriteExpr(c.Generated.Expr)
	ovTable := tbl.Name
	if len(t.opt.generatedOverrides(ovTable, c.Name)) == 0 {
		ovTable = s.Name
	}
	if t.takeGeneratedOverride(tbl, i, ovTable, c.Name, obj, src, t.tsql.overrideUsed) {
		return
	}
	// A non-PERSISTED column is computed on every read by SQL Server and
	// a PG generated column on every write: for an expression proven
	// immutable (same inputs, same value) both read the same value, so
	// the proof below decides for both kinds alike.
	kind := "PERSISTED computed column"
	if c.Generated.Virtual {
		kind = "non-PERSISTED computed column"
	}
	// The source half of the proof runs first: rewriters work in place
	// (ast.Rewrite), the source tree is not intact afterwards.
	p := &tsqlComputedProof{t: t, classes: classes, types: map[string]ast.DataType{}}
	for _, sc := range s.Columns {
		if sc.Type != nil {
			p.types[normalizeTSQLIdent(sc.Name)] = sc.Type
		}
	}
	expr := tsqlStripParens(c.Generated.Expr)
	_, reason := p.source(expr)
	if reason == "" {
		expr = p.applyRounding(expr)
	}
	rewritten := tsqlStripParens(t.tsqlDDLExpr(expr, ctx))
	if reason == "" && p.concat {
		rewritten = tsqlImmutableConcat(rewritten)
	}
	if reason == "" && p.userFuncs {
		// Proven but calling a function of the script: a trigger
		// computes the column (emitTSQLComputedTriggers).
		col.Generated = nil
		tbl.CopiedGenerated = append(tbl.CopiedGenerated, col.Name)
		t.tsql.computedTriggers = append(t.tsql.computedTriggers, tsqlComputedTrigger{
			// tbl is appended to Plan.Tables once its columns are done.
			table: len(t.res.Plan.Tables), col: col.Name, expr: rewritten, src: src,
		})
		return
	}
	if reason == "" {
		reason = p.target(rewritten)
	}
	if reason != "" {
		t.copyRefusedGenerated(tbl, i, obj, src, "table.computed_not_generated",
			"the expression of the T-SQL "+kind+" "+obj+" is not proven immutable and identical on PostgreSQL ("+reason+")")
		return
	}
	col.Generated = &PGGenerated{Expr: pgast.WriteExpr(rewritten), Stored: true}
	source, why := "AS ("+src+") PERSISTED", "PERSISTED computed column whose expression is proven immutable and identical on PostgreSQL: PG computes it on write, like SQL Server stores it."
	if c.Generated.Virtual {
		source = "AS (" + src + ")"
		why = "non-PERSISTED computed column whose expression is proven immutable and identical on PostgreSQL: SQL Server computes it on read, PG on write (PostgreSQL 17 has only STORED generated columns); an immutable expression gives the same value either way."
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "table." + obj,
		Source: source,
		Target: col.Type + " GENERATED ALWAYS AS (" + col.Generated.Expr + ") STORED",
		Reason: why,
		Level:  "info",
	})
}

// tsqlImmutableConcat rewrites the concat() calls of a proven computed
// column (tsqlComputedProof accepted their arguments) into the chain
// coalesce(a::text, '') || …: PG's concat() is only STABLE (it calls
// the output function of any argument type), so a generated column
// cannot use it, while T-SQL CONCAT gives exactly that chain for text,
// integer and decimal arguments (a NULL argument is the empty string).
func tsqlImmutableConcat(e ast.Expr) ast.Expr {
	out, ok := ast.Rewrite(e, func(n ast.Node) ast.Node {
		fc, ok := n.(*ast.FuncCall)
		if !ok || !strings.EqualFold(fc.Name, "concat") {
			return n
		}
		var chain ast.Expr
		for _, a := range fc.Args {
			var op ast.Expr
			switch x := unwrapParens(a).(type) {
			case *ast.Literal:
				switch x.Kind {
				case "null":
					continue
				case "string":
					op = x
				}
			}
			if op == nil {
				op = &ast.FuncCall{Name: "coalesce", Args: []ast.Expr{
					mysqlGenCastText(a),
					&ast.Literal{Kind: "string", Text: "", P: fc.P},
				}, P: fc.P}
			}
			if chain == nil {
				chain = op
				continue
			}
			chain = &ast.BinaryExpr{Op: "||", Lhs: chain, Rhs: op, P: fc.P}
		}
		if chain == nil {
			return &ast.Literal{Kind: "string", Text: "", P: fc.P}
		}
		return &ast.ParenExpr{Inner: chain, P: fc.P}
	}).(ast.Expr)
	if !ok {
		return e
	}
	return out
}

// tsqlClass is the value class of a T-SQL expression, the granularity at
// which tsqlComputedProof proves a computed column identical on PG.
type tsqlClass int

const (
	tsqlClassUnknown tsqlClass = iota
	tsqlClassNull              // NULL literal
	tsqlClassInteger
	tsqlClassNumeric // decimal / numeric, number literals
	tsqlClassMoney   // money / smallmoney (text form differs on PG)
	tsqlClassFloat
	tsqlClassBool
	tsqlClassText  // varchar / nvarchar / text / string literals
	tsqlClassChar  // char(n) / nchar(n): blank-padded (PG strips the pad in ||)
	tsqlClassOther // temporal, binary, uuid, xml, …
	// tsqlClassHierarchy is a hierarchyid value (text path on PG): only
	// its methods (GetLevel) and equality are proven.
	tsqlClassHierarchy
)

// tsqlClassOf classifies a T-SQL data type.
func (t *translator) tsqlClassOf(dt ast.DataType) tsqlClass {
	switch x := dt.(type) {
	case *ast.IntType:
		return tsqlClassInteger
	case *ast.DecimalType:
		return tsqlClassNumeric
	case *ast.FloatType:
		return tsqlClassFloat
	case *ast.BitType:
		return tsqlClassBool
	case *ast.CharType:
		if !x.Max && (strings.EqualFold(x.Name, "CHAR") || strings.EqualFold(x.Name, "NCHAR")) {
			return tsqlClassChar
		}
		return tsqlClassText
	case *ast.TextType:
		return tsqlClassText
	case *ast.TSQLType:
		switch x.Name {
		case "BIT":
			return tsqlClassBool
		case "MONEY", "SMALLMONEY":
			return tsqlClassMoney
		case "NTEXT", "SYSNAME":
			return tsqlClassText
		case "HIERARCHYID":
			return tsqlClassHierarchy
		}
		return tsqlClassOther
	case *ast.UserDefinedType:
		if t.tsql != nil {
			if alias := t.tsql.aliasTypes[tsqlUserTypeKey(x.Schema, x.Name)]; alias != nil && alias.BaseType != nil {
				return t.tsqlClassOf(alias.BaseType)
			}
		}
		return tsqlClassUnknown
	case nil:
		return tsqlClassUnknown
	}
	return tsqlClassOther
}

// tsqlNumericClass reports whether c takes part in arithmetic.
func tsqlNumericClass(c tsqlClass) bool {
	switch c {
	case tsqlClassInteger, tsqlClassNumeric, tsqlClassMoney, tsqlClassFloat:
		return true
	}
	return false
}

// tsqlComputedProof proves that a PERSISTED computed column can be a
// PG stored generated column: source runs on the T-SQL expression
// (parentheses stripped), target on the PG expression the SQL Server
// rewriter produced; each returns why not ("" when it can).
//
// The proof is in two halves. On the SOURCE AST, in T-SQL terms: only
// column references of the same table, literals, arithmetic on numbers,
// `+` between two variable-length strings, CASE, ISNULL / COALESCE /
// NULLIF / UPPER / LOWER / LTRIM / RTRIM / ABS and casts whose text form
// is identical on both sides (integers, decimals and strings to
// varchar; numbers between numeric types) — so the value PG computes is
// the value SQL Server stored. On the PG AST: only immutable functions
// (no shim, user or schema-qualified call, no subquery, sequence or
// variable), and no string `+` left unrewritten.
type tsqlComputedProof struct {
	t       *translator
	classes map[string]tsqlClass
	// textPlus is set when the source concatenates strings with `+`
	// (the PG expression must then hold || instead).
	textPlus bool
	// concat is set when the source calls CONCAT (rewritten by
	// tsqlImmutableConcat on the PG side).
	concat bool
	// userFuncs is set when the source calls a deterministic scalar
	// function of the script: the column is then computed by a trigger
	// (tsql_computed_trigger.go) instead of a generated column.
	userFuncs bool
	// types maps a folded column name of the table to its T-SQL data
	// type: the decimal(p, s) rules of tsql_computed_decimal.go need the
	// precision and scale the class does not carry.
	types map[string]ast.DataType
	// roundAt maps the products of the source tree SQL Server rounds to a
	// reduced scale (past precision 38) to that scale (applyRounding).
	roundAt map[*ast.BinaryExpr]int
}

// source proves e on the T-SQL side and returns its class.
func (p *tsqlComputedProof) source(e ast.Expr) (tsqlClass, string) {
	switch x := e.(type) {
	case *ast.Literal:
		switch x.Kind {
		case "number":
			return tsqlClassNumeric, ""
		case "string":
			return tsqlClassText, ""
		case "null":
			return tsqlClassNull, ""
		}
		return tsqlClassUnknown, x.Kind + " literal"
	case *ast.Ident:
		if x.Variable || len(x.Parts) != 1 {
			return tsqlClassUnknown, "reference " + strings.Join(x.Parts, ".")
		}
		c, ok := p.classes[normalizeTSQLIdent(x.Parts[0])]
		if !ok || c == tsqlClassUnknown {
			return tsqlClassUnknown, "column " + x.Parts[0] + " of unproven type"
		}
		if c == tsqlClassOther {
			return c, "column " + x.Parts[0] + " (temporal / binary / uuid values convert differently)"
		}
		return c, ""
	case *ast.ParenExpr:
		return p.source(x.Inner)
	case *ast.UnaryExpr:
		c, r := p.source(x.Rhs)
		if r != "" {
			return c, r
		}
		if (x.Op == "-" || x.Op == "+") && tsqlNumericClass(c) {
			return c, ""
		}
		return tsqlClassUnknown, "unary " + x.Op
	case *ast.BinaryExpr:
		l, r1 := p.source(x.Lhs)
		if r1 != "" {
			return l, r1
		}
		r, r2 := p.source(x.Rhs)
		if r2 != "" {
			return r, r2
		}
		switch x.Op {
		case "+":
			if l == tsqlClassText || r == tsqlClassText {
				if (l == tsqlClassText || l == tsqlClassNull) && (r == tsqlClassText || r == tsqlClassNull) {
					p.textPlus = true
					return tsqlClassText, ""
				}
				return tsqlClassUnknown, "string concatenation with a non-string or fixed-length operand"
			}
			fallthrough
		case "-", "*", "/", "%":
			if (tsqlNumericClass(l) || l == tsqlClassNull) && (tsqlNumericClass(r) || r == tsqlClassNull) {
				res := tsqlArithClass(l, r)
				if res == tsqlClassNumeric {
					// Exact non-integer arithmetic: SQL Server types the result
					// decimal(p, s) and may round it (tsql_computed_decimal.go).
					if why := p.tsqlDecimalReason(x); why != "" {
						return tsqlClassUnknown, why
					}
				}
				return res, ""
			}
			return tsqlClassUnknown, "operator " + x.Op + " on non-numeric operands"
		case "<", ">", "<=", ">=":
			if l == tsqlClassHierarchy || r == tsqlClassHierarchy {
				// hierarchyid orders depth-first, its text path does not.
				return tsqlClassUnknown, "hierarchyid ordering comparison"
			}
			return tsqlClassBool, ""
		case "=", "<>", "!=", "AND", "OR":
			return tsqlClassBool, ""
		}
		return tsqlClassUnknown, "operator " + x.Op
	case *ast.CaseExpr:
		if x.Operand != nil {
			if _, r := p.source(x.Operand); r != "" {
				return tsqlClassUnknown, r
			}
		}
		res := tsqlClassUnknown
		branch := func(e ast.Expr) string {
			c, r := p.source(e)
			if r != "" {
				return r
			}
			switch {
			case c == tsqlClassNull:
			case res == tsqlClassUnknown:
				res = c
			case res != c && !(tsqlNumericClass(res) && tsqlNumericClass(c)):
				return "CASE branches of different types"
			}
			return ""
		}
		for _, w := range x.Whens {
			if _, r := p.source(w.Match); r != "" {
				return tsqlClassUnknown, r
			}
			if r := branch(w.Then); r != "" {
				return tsqlClassUnknown, r
			}
		}
		if x.Else != nil {
			if r := branch(x.Else); r != "" {
				return tsqlClassUnknown, r
			}
		}
		return res, ""
	case *ast.CastExpr:
		if x.ConvertStyle != nil || x.Try {
			return tsqlClassUnknown, "CONVERT style / TRY_CAST"
		}
		in, r := p.source(x.Expr)
		if r != "" {
			return in, r
		}
		out := p.t.tsqlClassOf(x.Type)
		switch {
		case out == tsqlClassText && (in == tsqlClassInteger || in == tsqlClassNumeric || in == tsqlClassText || in == tsqlClassNull):
			return tsqlClassText, ""
		case tsqlNumericClass(out) && out != tsqlClassMoney && (tsqlNumericClass(in) || in == tsqlClassNull):
			return out, ""
		}
		return tsqlClassUnknown, "conversion to " + tsqlTypeLabel(x.Type)
	case *ast.FuncCall:
		args := make([]tsqlClass, len(x.Args))
		for i, a := range x.Args {
			c, r := p.source(a)
			if r != "" {
				return c, r
			}
			args[i] = c
		}
		switch strings.ToUpper(x.Name) {
		case "ISNULL", "COALESCE", "NULLIF":
			if strings.EqualFold(x.Name, "ISNULL") && len(x.Args) == 2 {
				if why := p.isnullFits(x.Args[0], x.Args[1]); why != "" {
					return tsqlClassUnknown, why
				}
			}
			res := tsqlClassUnknown
			for _, c := range args {
				switch {
				case c == tsqlClassNull:
				case res == tsqlClassUnknown:
					res = c
				case res != c && !(tsqlNumericClass(res) && tsqlNumericClass(c)):
					return tsqlClassUnknown, x.Name + " over different types"
				}
			}
			return res, ""
		case "UPPER", "LOWER", "LTRIM", "RTRIM":
			if len(args) == 1 && (args[0] == tsqlClassText || args[0] == tsqlClassNull) {
				return tsqlClassText, ""
			}
		case "ABS":
			if len(args) == 1 && tsqlNumericClass(args[0]) {
				return args[0], ""
			}
		case "CONCAT":
			// Each argument is converted to its string form (a NULL one
			// to the empty string): the same text as ::text on PG for
			// strings, integers and decimals. char(n) keeps its pad in
			// T-SQL but loses it in a PG text cast; money, float, bit
			// and temporal values print differently.
			for i, c := range args {
				switch c {
				case tsqlClassText, tsqlClassInteger, tsqlClassNumeric, tsqlClassNull:
				default:
					return tsqlClassUnknown, "CONCAT argument " + pgast.WriteExpr(x.Args[i]) + " does not print the same text on PostgreSQL"
				}
			}
			if len(args) > 0 {
				p.concat = true
				return tsqlClassText, ""
			}
		}
		if dt := p.t.tsql.funcReturns[tsqlFuncKey(x.Name)]; dt != nil && p.t.tsqlDeterministicFunc(x.Name) {
			p.userFuncs = true
			return p.t.tsqlClassOf(dt), ""
		}
		return tsqlClassUnknown, "function " + x.Name
	case *ast.MethodCall:
		// hierarchyid::GetLevel() of a column: the depth of the path,
		// computed by the IMMUTABLE tsql.hierarchyid_getlevel shim.
		if strings.EqualFold(x.Method, "GetLevel") && x.StaticType == "" && len(x.Args) == 0 {
			if c, r := p.source(x.Target); r == "" && c == tsqlClassHierarchy {
				return tsqlClassInteger, ""
			}
		}
		return tsqlClassUnknown, "method " + x.Method + "()"
	}
	return tsqlClassUnknown, "expression not proven identical"
}

// tsqlArithClass is the class of an arithmetic result.
func tsqlArithClass(l, r tsqlClass) tsqlClass {
	switch {
	case l == tsqlClassFloat || r == tsqlClassFloat:
		return tsqlClassFloat
	case l == tsqlClassInteger && (r == tsqlClassInteger || r == tsqlClassNull):
		return tsqlClassInteger
	case r == tsqlClassInteger && l == tsqlClassNull:
		return tsqlClassInteger
	}
	return tsqlClassNumeric
}

// tsqlImmutableFuncs are the PG functions a generated column may call:
// immutable built-ins the SQL Server rewriter emits for the source
// functions tsqlComputedProof accepts.
var tsqlImmutableFuncs = map[string]bool{
	"coalesce": true, "nullif": true, "abs": true, "upper": true, "lower": true,
	"ltrim": true, "rtrim": true, "btrim": true,
	// The one shim function declared IMMUTABLE for a generated column
	// (tsql_shim/70_hierarchyid.sql): GetLevel() of a hierarchyid.
	"tsql.hierarchyid_getlevel": true,
}

// target proves the PG expression immutable; "" when it is.
func (p *tsqlComputedProof) target(e ast.Expr) string {
	reason := ""
	ast.Walk(tsqlVisitFunc(func(n ast.Node) bool {
		if reason != "" {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncCall:
			if !tsqlImmutableFuncs[strings.ToLower(x.Name)] {
				reason = "function " + x.Name + " is not a known immutable PostgreSQL function"
			}
		case *ast.BinaryExpr:
			if x.Op == "+" && p.textPlus {
				reason = "string + not rewritten to ||"
			}
		case *ast.Ident:
			if x.Variable {
				reason = "variable " + strings.Join(x.Parts, ".")
			}
		case *ast.SubqueryExpr, *ast.ExistsExpr, *ast.SequenceRef, *ast.MethodCall,
			*ast.RawExpr, *ast.CollateExpr, *ast.WindowedAgg:
			reason = "expression not allowed in a generated column"
		}
		return reason == ""
	}), e)
	return reason
}

// tsqlVisitFunc adapts a function to ast.Visitor (descend while it
// returns true).
type tsqlVisitFunc func(ast.Node) bool

func (f tsqlVisitFunc) Visit(n ast.Node) ast.Visitor {
	if n == nil || !f(n) {
		return nil
	}
	return f
}

// inferTSQLExprType infers the PG type and class of a T-SQL computed
// column from its source expression (T-SQL computed columns declare no
// type). "" when it cannot.
func (t *translator) inferTSQLExprType(e ast.Expr, tbl *PGTable, classes map[string]tsqlClass) (string, tsqlClass) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return t.inferTSQLExprType(x.Inner, tbl, classes)
	case *ast.Literal:
		switch x.Kind {
		case "number":
			if tsqlIsIntegerToken(x.Text) {
				return "integer", tsqlClassInteger
			}
			return "numeric", tsqlClassNumeric
		case "string":
			return "text", tsqlClassText
		case "money":
			return "numeric(19,4)", tsqlClassMoney
		}
	case *ast.Ident:
		if len(x.Parts) == 1 && !x.Variable {
			name := normalizeTSQLIdent(x.Parts[0])
			if ci := columnIndex(tbl.Columns, name); ci >= 0 && tbl.Columns[ci].Type != "" {
				return tbl.Columns[ci].Type, classes[name]
			}
		}
	case *ast.UnaryExpr:
		return t.inferTSQLExprType(x.Rhs, tbl, classes)
	case *ast.CastExpr:
		return MapType(t.opt.SourceKind, x.Type, "", t.caps()).PG, t.tsqlClassOf(x.Type)
	case *ast.BinaryExpr:
		lt, lc := t.inferTSQLExprType(x.Lhs, tbl, classes)
		rt, rc := t.inferTSQLExprType(x.Rhs, tbl, classes)
		if x.Op == "+" && (lc == tsqlClassText || lc == tsqlClassChar || rc == tsqlClassText || rc == tsqlClassChar) {
			return "text", tsqlClassText
		}
		switch x.Op {
		case "+", "-", "*", "/", "%":
			switch c := tsqlArithClass(lc, rc); {
			case lt == "" && rt == "":
				return "", tsqlClassUnknown
			case c == tsqlClassFloat:
				return "double precision", c
			case c == tsqlClassInteger:
				if lt == "bigint" || rt == "bigint" {
					return "bigint", c
				}
				return "integer", c
			default:
				return "numeric", tsqlClassNumeric
			}
		}
	case *ast.CaseExpr:
		for _, w := range x.Whens {
			if pt, c := t.inferTSQLExprType(w.Then, tbl, classes); pt != "" {
				return pt, c
			}
		}
		if x.Else != nil {
			return t.inferTSQLExprType(x.Else, tbl, classes)
		}
	case *ast.FuncCall:
		switch strings.ToUpper(x.Name) {
		case "ISNULL", "COALESCE", "NULLIF", "ABS", "ROUND", "FLOOR", "CEILING":
			for _, a := range x.Args {
				if pt, c := t.inferTSQLExprType(a, tbl, classes); pt != "" {
					return pt, c
				}
			}
		case "UPPER", "LOWER", "LTRIM", "RTRIM", "TRIM", "LEFT", "RIGHT", "SUBSTRING", "REPLACE",
			"STUFF", "CONCAT", "CONCAT_WS", "FORMAT", "REPLICATE", "REVERSE", "STR", "CHAR", "NCHAR", "SPACE":
			return "text", tsqlClassText
		case "LEN", "DATALENGTH", "CHARINDEX", "PATINDEX", "DATEDIFF", "DATEPART", "YEAR", "MONTH", "DAY", "ASCII", "UNICODE":
			return "integer", tsqlClassInteger
		case "GETDATE", "SYSDATETIME", "GETUTCDATE", "SYSUTCDATETIME", "DATEADD", "CURRENT_TIMESTAMP":
			return "timestamp(3)", tsqlClassOther
		case "NEWID", "NEWSEQUENTIALID":
			return "uuid", tsqlClassOther
		}
		// A scalar function of the script: its declared return type.
		if dt := t.tsql.funcReturns[tsqlFuncKey(x.Name)]; dt != nil {
			return MapType(t.opt.SourceKind, dt, "", t.caps()).PG, t.tsqlClassOf(dt)
		}
	case *ast.MethodCall:
		switch strings.ToUpper(x.Method) {
		case "GETLEVEL":
			return "smallint", tsqlClassInteger
		case "TOSTRING", "STASTEXT":
			return "text", tsqlClassText
		}
	}
	return "", tsqlClassUnknown
}

// tsqlFuncKey is the sourceObjectKey of a function call name (a single
// identifier or schema.name: the T-SQL parser keeps a qualified call
// name dotted).
func tsqlFuncKey(name string) string {
	schema, bare := "", name
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			schema, bare = name[:i], name[i+1:]
			break
		}
	}
	return sourceObjectKey(schema, bare)
}

// tsqlIsIntegerToken reports whether a number literal token is made of
// decimal digits only.
func tsqlIsIntegerToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// T-SQL views
// ---------------------------------------------------------------------------

func (t *translator) translateTSQLView(s *ast.CreateView) {
	st := t.tsql
	srcSchema := s.View.Schema
	if srcSchema == "" {
		srcSchema = "dbo"
	}
	schema := t.useSchema(srcSchema)
	name := normalizeTSQLIdent(s.View.Name)
	obj := "view." + schema + "." + name
	cols := make([]string, len(s.Columns))
	for i, c := range s.Columns {
		cols[i] = normalizeTSQLIdent(c)
	}
	var (
		body   string
		refs   []string
		reason string
		level  = "info"
	)
	if s.Select != nil {
		sel, labels := rewriteHookedSelect(t.opt.SourceKind, s.Select, &ExprCtx{Run: st.run, Object: obj, DefaultSchema: srcSchema})
		labels = append(labels, tsqlSelectResidue(sel)...)
		body = pgast.WriteSelectStmt(sel)
		refs = collectTableRefs(sel)
		if refs == nil {
			refs = []string{}
		}
		if len(labels) > 0 {
			t.warn(obj, "view.functions",
				"view uses T-SQL constructs the translator could not rewrite ("+strings.Join(labels, "; ")+"); manual review required")
		}
		reason = "View body parsed and translated on the AST (T-SQL rewrites of the registered SQL Server passes)."
	} else {
		body = s.SelectBody
		cause := s.SelectParseError
		if cause == "" {
			cause = "no typed SELECT"
		}
		t.warnSev(obj, "view.parse",
			"view body could not be parsed ("+cause+"); copied verbatim — manual review required", SeverityBlocking)
		reason = "View body could not be parsed and is copied verbatim; manual review required."
		level = "warn"
	}
	if s.SchemaBinding || len(s.ViewOptions) > 0 {
		opts := append([]string{}, s.ViewOptions...)
		if s.SchemaBinding {
			opts = append([]string{"SCHEMABINDING"}, opts...)
		}
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "WITH " + strings.Join(opts, ", "), Target: "(dropped)",
			Reason: "PostgreSQL views always depend on the relations they read (DROP refuses while the view exists, like SCHEMABINDING); ENCRYPTION and VIEW_METADATA have no counterpart.",
			Level:  "info",
		})
	}
	node := &pgast.CreateView{Schema: schema, Name: name, Columns: cols, Body: body, CheckOption: s.CheckOption}
	st.views[t.tableKey(schema, name)] = len(t.res.Plan.Views)
	t.res.Plan.Views = append(t.res.Plan.Views, PGView{
		Schema: schema, Name: name, SelectBody: s.SelectBody, CheckOption: s.CheckOption,
		DDL:        pgast.Write([]pgast.Stmt{node}),
		References: refs,
	})
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: obj, Source: "CREATE VIEW", Target: "CREATE OR REPLACE VIEW", Reason: reason, Level: level,
	})
}

// tsqlSelectResidue lists the T-SQL-only clauses still present on a
// rewritten query that the select hook does not report itself: the PG
// writer would drop them silently. FOR XML / JSON and TOP … PERCENT are
// reported by the hook's residual walk at every depth of the query
// (tsqlResidualVisitor), so they are not repeated here.
func tsqlSelectResidue(sel *ast.SelectStmt) []string {
	var out []string
	if sel == nil {
		return nil
	}
	if sel.OptionClause != "" {
		out = append(out, "OPTION (…) query hints")
	}
	return out
}

// ---------------------------------------------------------------------------
// T-SQL routines
// ---------------------------------------------------------------------------

// tsqlRoutineParams builds the PG parameters of a routine. procedure
// selects the procedure rendering (modes; OUTPUT → INOUT).
func (t *translator) tsqlRoutineParams(params []ast.Param, procedure bool, ctx *ExprCtx) []RoutineParam {
	out := make([]RoutineParam, 0, len(params))
	for _, p := range params {
		name := tsqlParamName(p.Name)
		tr := MapType(t.opt.SourceKind, p.Type, name, t.caps())
		typ := tr.PG
		if ud, ok := p.Type.(*ast.UserDefinedType); ok {
			if ref, ok := lookupTSQLUserType(t.userTypes, ud.Schema, ud.Name); ok && ref.Kind == "composite" && p.ReadOnly {
				typ += "[]"
			}
		}
		if tr.Warning != "" {
			t.warnSev(ctx.Object+"."+name, tsqlWarningKind(tr), tr.Warning, tr.WarningSeverity)
		}
		mode := "IN"
		if procedure && (p.Output || strings.EqualFold(p.Direction, "INOUT") || strings.EqualFold(p.Direction, "OUT")) {
			mode = "INOUT"
		}
		rp := RoutineParam{SourceName: p.Name, Name: name, Type: typ, Mode: mode, Param: p}
		if p.Default != nil {
			rp.Default = t.tsqlDefault(p.Default, t.tsqlClassOf(p.Type) == tsqlClassBool, t.tsqlDayCountType(p.Type), ctx)
		}
		out = append(out, rp)
	}
	// PG: once a parameter has a default every following input
	// parameter needs one. T-SQL has no such rule (callers name the
	// arguments they pass): pad with DEFAULT NULL.
	seen, padded := false, false
	for i := range out {
		if out[i].Default != "" {
			seen = true
			continue
		}
		if seen {
			out[i].Default = "NULL"
			padded = true
		}
	}
	if padded {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: ctx.Object, Source: "parameter defaults", Target: "DEFAULT NULL on the following parameters",
			Reason: "PostgreSQL requires a default on every parameter after the first defaulted one; T-SQL does not. The parameters after it without a default got DEFAULT NULL: a call omitting them now passes NULL instead of failing.",
			Level:  "info",
		})
	}
	return out
}

// tsqlSignature renders routine parameters for CREATE FUNCTION /
// PROCEDURE (procedure: with modes).
func tsqlSignature(params []RoutineParam, procedure bool) string {
	parts := make([]string, len(params))
	for i, p := range params {
		s := quoteIdent(p.Name) + " " + p.Type
		if procedure {
			s = p.Mode + " " + s
		}
		if p.Default != "" {
			s += " DEFAULT " + p.Default
		}
		parts[i] = s
	}
	return strings.Join(parts, ", ")
}

// tsqlCommentTarget renders the COMMENT ON target of a routine:
// `"s"."f"(integer, INOUT text)`.
func tsqlCommentTarget(schema, name string, params []RoutineParam) string {
	types := make([]string, len(params))
	for i, p := range params {
		types[i] = p.Type
		if p.Mode == "INOUT" {
			types[i] = "INOUT " + p.Type
		}
	}
	return quoteIdent(schema) + "." + quoteIdent(name) + "(" + strings.Join(types, ", ") + ")"
}

// tsqlRoutineBody produces the PL/pgSQL body of a routine: the registered
// SQL Server routine-body translator, else the generic PL path (T-SQL
// parser + registered body rewriter + plTranslator), reported as such.
func (t *translator) tsqlRoutineBody(ctx *RoutineCtx) (string, []string, []string) {
	if fn := hookedRoutineBodyTranslator(t.opt.SourceKind); fn != nil {
		return fn(ctx)
	}
	var trig ast.Rewriter
	if ctx.Trigger != nil {
		trig = tsqlTriggerBareReturnVisitor(ctx.Trigger.ReturnRow)
	}
	pgBody, untranslated, notes, _ := translateRoutineBodyCore(ctx.Body, t.opt.SourceKind, "", "", ctx.Schema, nil, trig, ctx.Expr())
	untranslated = append([]string{"no SQL Server routine-body translator is registered: the body went through the generic PL translation, which does not handle T-SQL DECLARE, TRY…CATCH, table variables or result sets"}, untranslated...)
	if ctx.Trigger != nil {
		return wrapTriggerBody(pgBody, tsqlTriggerReturnStmt(ctx.Trigger.ReturnRow)), untranslated, notes
	}
	return wrapProcedureBody(pgBody), untranslated, notes
}

// tsqlTriggerReturnNode is `RETURN <row>;` for a trigger returning row
// ("NULL", "NEW" or "OLD").
func tsqlTriggerReturnNode(row string, p ast.Position) ast.PLStmt {
	if row == "NULL" {
		return &ast.ReturnStmt{Expr: &ast.Literal{Kind: "null", Text: "NULL", P: p}, P: p}
	}
	return triggerReturnNode(row, p)
}

// tsqlTriggerReturnStmt renders tsqlTriggerReturnNode.
func tsqlTriggerReturnStmt(row string) string {
	return strings.TrimSpace(pgast.WritePLStmt(tsqlTriggerReturnNode(row, ast.Position{})))
}

// tsqlTriggerBareReturnVisitor turns every bare `RETURN;` of a trigger
// body into the trigger's return statement (see
// makeTriggerBareReturnVisitor).
func tsqlTriggerBareReturnVisitor(row string) ast.Rewriter {
	return func(n ast.Node) ast.Node {
		r, ok := n.(*ast.ReturnStmt)
		if !ok || r.Expr != nil {
			return n
		}
		return tsqlTriggerReturnNode(row, r.P)
	}
}

// reportRoutineDiags records a routine translator's warnings (blocking
// manual review) and notes (info).
func (t *translator) reportRoutineDiags(obj string, warnings, notes []string) {
	for _, u := range warnings {
		t.warn(obj, "routine.untranslated_construct", u)
	}
	for _, n := range notes {
		t.warnSev(obj, "routine.translated_with_remarks", n, SeverityInfo)
	}
}

func (t *translator) translateTSQLProcedure(s *ast.CreateProcedure) {
	st := t.tsql
	srcSchema := s.Schema
	if srcSchema == "" {
		srcSchema = "dbo"
	}
	schema := t.useSchema(srcSchema)
	name := normalizeTSQLIdent(s.Name)
	obj := "procedure." + schema + "." + name
	rctx := &RoutineCtx{
		Run: st.run, Kind: RoutineProcedure, Object: obj,
		SourceSchema: srcSchema, SourceName: s.Name, Schema: schema, Name: name, Body: s.Body,
	}
	rctx.Params = t.tsqlRoutineParams(s.Params, true, rctx.Expr())
	// One parse of the body: tsqlResultSetCount counts the result-set
	// SELECTs over the same containers tsqlBodyReturnsResultSet walks,
	// so n > 0 is exactly "the body returns a result set".
	if n, ok := t.tsqlResultSetCount(s.Body); n > 0 {
		if ok {
			rctx.ResultCursors = tsqlResultCursorNames(n, rctx.Params)
			msg := "procedure " + schema + "." + name + " returns its result set(s) through INOUT refcursor parameter(s) " + strings.Join(rctx.ResultCursors, ", ") + " (DEFAULT NULL), one per result-set SELECT in source order: the body opens the cursor FOR the SELECT. A PostgreSQL procedure cannot stream rows to its caller as EXEC does: callers CALL it and FETCH ALL FROM the returned cursor name, in the same transaction (the cursor closes at commit)"
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: "SELECT … (result set)", Target: "OPEN <refcursor> FOR SELECT …", Reason: msg, Level: "info",
			})
			t.warnSev(obj, "routine.procedure_result_cursor", msg, SeverityInfo)
		} else {
			msg := "procedure " + schema + "." + name + " returns a result set (a SELECT that is not assigned to variables) from inside a loop: a PostgreSQL procedure cannot return rows to its caller, and one refcursor per SELECT cannot carry a result set per iteration. Return them through INOUT refcursor parameters, or turn the procedure into a set-returning function, and adapt the callers"
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: "SELECT … (result set)", Target: "(rows not returned)", Reason: msg, Level: "warn",
			})
			t.warnSev(obj, "routine.procedure_returns_resultset", msg, SeverityBlocking)
		}
	}
	body, warnings, notes := t.tsqlRoutineBody(rctx)
	for _, c := range rctx.ResultCursors {
		rctx.Params = append(rctx.Params, RoutineParam{Name: c, Type: "refcursor", Mode: "INOUT", Default: "NULL"})
	}
	sig := tsqlSignature(rctx.Params, true)
	node := &pgast.CreateProcedure{Schema: schema, Name: name, Params: sig, Body: body}
	st.routines["PROCEDURE|"+t.tableKey(schema, name)] = tsqlRoutineRef{
		idx: len(t.res.Plan.Routines), target: tsqlCommentTarget(schema, name, rctx.Params), object: "PROCEDURE",
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "procedure", Schema: schema, Name: name, Signature: sig, RawBody: s.Body,
		DDL: pgast.Write([]pgast.Stmt{node}),
	})
	t.tsqlRoutineOptions(obj, s.Options)
	t.reportRoutineDiags(obj, warnings, notes)
}

// tsqlRoutineOptions reports the T-SQL routine options (WITH EXECUTE AS,
// RECOMPILE, ENCRYPTION, SCHEMABINDING, …), none of which is carried.
func (t *translator) tsqlRoutineOptions(obj string, opts []string) {
	if len(opts) == 0 {
		return
	}
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: obj, Source: "WITH " + strings.Join(opts, ", "), Target: "(dropped)",
		Reason: "T-SQL routine options have no PostgreSQL counterpart in the routine header (EXECUTE AS OWNER is close to SECURITY DEFINER: set it by hand if the routine relies on the owner's rights).",
		Level:  "info",
	})
}

// tsqlResultSetCount returns the number of result-set SELECTs of a
// procedure body (tsqlStmtsReturnRows), false when one of them runs in a
// loop (one cursor per statement cannot carry a result set per
// iteration).
func (t *translator) tsqlResultSetCount(body string) (int, bool) {
	parse := hookedRoutineBodyParser(t.opt.SourceKind)
	if parse == nil {
		return 0, false
	}
	stmts, _ := parse(body)
	n, ok := 0, true
	var walk func(stmts []ast.PLStmt, inLoop bool)
	walk = func(stmts []ast.PLStmt, inLoop bool) {
		for _, s := range stmts {
			switch x := s.(type) {
			case *ast.SelectStmt:
				if x.IntoTable == nil {
					n++
					if inLoop {
						ok = false
					}
				}
			case *ast.Block:
				walk(x.Stmts, inLoop)
				if x.Except != nil {
					for _, h := range x.Except.Handlers {
						walk(h.Body, inLoop)
					}
				}
			case *ast.IfStmt:
				for _, b := range x.Branches {
					walk(b.Body, inLoop)
				}
				walk(x.Else, inLoop)
			case *ast.CaseStmt:
				for _, w := range x.When {
					walk(w.Body, inLoop)
				}
				walk(x.Else, inLoop)
			case *ast.WhileStmt:
				walk(x.Body, true)
			case *ast.LoopStmt:
				walk(x.Body, true)
			case *ast.RepeatStmt:
				walk(x.Body, true)
			}
		}
	}
	walk(stmts, false)
	return n, ok
}

// tsqlResultCursorNames names the n result refcursor parameters of a
// procedure (_result, or _result1 … _resultn), clear of its parameters.
func tsqlResultCursorNames(n int, params []RoutineParam) []string {
	taken := map[string]bool{}
	for _, p := range params {
		taken[p.Name] = true
	}
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		base := "_result"
		if n > 1 {
			base += strconv.Itoa(i)
		}
		name := base
		for k := 2; taken[name]; k++ {
			name = base + "_" + strconv.Itoa(k)
		}
		taken[name] = true
		out = append(out, name)
	}
	return out
}

// tsqlBodyReturnsResultSet reports whether a procedure body holds a
// statement-level SELECT returning rows to the caller (not SELECT @v =
// …, not SELECT … INTO table), on the parsed body.
func (t *translator) tsqlBodyReturnsResultSet(body string) bool {
	parse := hookedRoutineBodyParser(t.opt.SourceKind)
	if parse == nil || strings.TrimSpace(body) == "" {
		return false
	}
	stmts, _ := parse(body)
	return tsqlStmtsReturnRows(stmts)
}

// tsqlStmtsReturnRows walks statement containers (not expressions: a
// subquery is not a result set).
func tsqlStmtsReturnRows(stmts []ast.PLStmt) bool {
	for _, s := range stmts {
		switch x := s.(type) {
		case *ast.SelectStmt:
			if x.IntoTable == nil {
				return true
			}
		case *ast.Block:
			if tsqlStmtsReturnRows(x.Stmts) {
				return true
			}
			if x.Except != nil {
				for _, h := range x.Except.Handlers {
					if tsqlStmtsReturnRows(h.Body) {
						return true
					}
				}
			}
		case *ast.IfStmt:
			for _, b := range x.Branches {
				if tsqlStmtsReturnRows(b.Body) {
					return true
				}
			}
			if tsqlStmtsReturnRows(x.Else) {
				return true
			}
		case *ast.CaseStmt:
			for _, w := range x.When {
				if tsqlStmtsReturnRows(w.Body) {
					return true
				}
			}
			if tsqlStmtsReturnRows(x.Else) {
				return true
			}
		case *ast.WhileStmt:
			if tsqlStmtsReturnRows(x.Body) {
				return true
			}
		case *ast.LoopStmt:
			if tsqlStmtsReturnRows(x.Body) {
				return true
			}
		case *ast.RepeatStmt:
			if tsqlStmtsReturnRows(x.Body) {
				return true
			}
		}
	}
	return false
}

func (t *translator) translateTSQLFunction(s *ast.CreateFunction) {
	st := t.tsql
	srcSchema := s.Schema
	if srcSchema == "" {
		srcSchema = "dbo"
	}
	schema := t.useSchema(srcSchema)
	name := normalizeTSQLIdent(s.Name)
	obj := "function." + schema + "." + name
	rctx := &RoutineCtx{
		Run: st.run, Object: obj,
		SourceSchema: srcSchema, SourceName: s.Name, Schema: schema, Name: name, Body: s.Body,
	}
	rctx.Params = t.tsqlRoutineParams(s.Params, false, rctx.Expr())
	fn := &pgast.CreateFunction{Schema: schema, Name: name, Params: tsqlSignature(rctx.Params, false), Volatile: "VOLATILE"}
	var warnings, notes []string
	switch {
	case s.ReturnsInlineTable:
		rctx.Kind = RoutineInlineTVF
		cols, unresolved := t.tsqlInlineTVFColumns(s.Select, srcSchema)
		fn.Language = "sql"
		fn.Volatile = "STABLE"
		if unresolved != "" {
			fn.Returns = "SETOF record"
			msg := "inline table-valued function " + schema + "." + name + ": the columns of its result could not be resolved from the RETURN query (" + unresolved + "): it is emitted RETURNS SETOF record, which every caller would have to describe with a column definition list. Write its RETURNS TABLE (…) by hand"
			t.warnSev(obj, "routine.tvf_columns_unresolved", msg, SeverityBlocking)
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: "RETURNS TABLE AS RETURN (…)", Target: "RETURNS SETOF record", Reason: msg, Level: "warn",
			})
		} else {
			fn.Returns = tsqlReturnsTable(cols)
			rctx.TableCols = cols
			t.tsqlRenameClashingParams(rctx, fn)
		}
		if s.Select != nil {
			sel, labels := rewriteHookedSelect(t.opt.SourceKind, s.Select, rctx.Expr())
			labels = append(labels, tsqlSelectResidue(sel)...)
			fn.Body = pgast.WriteSelectStmt(sel) + ";"
			for _, l := range labels {
				warnings = append(warnings, "T-SQL construct not rewritten in the RETURN query: "+l)
			}
		} else {
			fn.Body = s.Body
			cause := s.SelectParseError
			if cause == "" {
				cause = "no typed query"
			}
			warnings = append(warnings, "the RETURN query could not be parsed ("+cause+"); the T-SQL text is copied verbatim")
		}
	case s.ReturnsTableVar != "":
		rctx.Kind = RoutineMultiTVF
		rctx.TableVar = s.ReturnsTableVar
		for _, c := range s.ReturnsTableCols {
			if c.Type == nil {
				continue
			}
			cn := normalizeTSQLIdent(c.Name)
			rctx.TableCols = append(rctx.TableCols, RoutineColumn{
				SourceName: c.Name, Name: cn, Type: MapType(t.opt.SourceKind, c.Type, cn, t.caps()).PG,
			})
		}
		fn.Returns = tsqlReturnsTable(rctx.TableCols)
		t.tsqlRenameClashingParams(rctx, fn)
		fn.Body, warnings, notes = t.tsqlRoutineBody(rctx)
	default:
		rctx.Kind = RoutineScalarFunction
		tr := MapType(t.opt.SourceKind, s.Returns, "ret", t.caps())
		rctx.Returns = tr.PG
		fn.Returns = tr.PG
		if tr.Warning != "" {
			t.warnSev(obj, tsqlWarningKind(tr), tr.Warning, tr.WarningSeverity)
		}
		fn.Body, warnings, notes = t.tsqlRoutineBody(rctx)
	}
	st.routines["FUNCTION|"+t.tableKey(schema, name)] = tsqlRoutineRef{
		idx: len(t.res.Plan.Routines), target: tsqlCommentTarget(schema, name, rctx.Params), object: "FUNCTION",
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "function", Schema: schema, Name: name, Signature: fn.Params, Returns: fn.Returns,
		Volatile: fn.Volatile, RawBody: s.Body,
		DDL: pgast.Write([]pgast.Stmt{fn}),
	})
	t.tsqlRoutineOptions(obj, s.Options)
	t.reportRoutineDiags(obj, warnings, notes)
}


// tsqlRenameClashingParams renames the parameters of a table-valued
// function whose PG name is also a column of its RETURNS TABLE: PG
// declares those columns as OUT parameters, so `f("personid" integer)
// RETURNS TABLE ("personid" integer, …)` is refused ("parameter name
// used more than once"). T-SQL functions are always called with
// positional arguments, so a renamed parameter changes no caller; the
// body passes follow RoutineParam.Name. fn's signature is rebuilt.
func (t *translator) tsqlRenameClashingParams(rctx *RoutineCtx, fn *pgast.CreateFunction) {
	taken := map[string]bool{}
	for _, c := range rctx.TableCols {
		taken[c.Name] = true
	}
	clash := false
	for _, p := range rctx.Params {
		if taken[p.Name] {
			clash = true
		}
	}
	if !clash {
		return
	}
	for _, p := range rctx.Params {
		taken[p.Name] = true
	}
	for i := range rctx.Params {
		p := &rctx.Params[i]
		if !tsqlHasColumn(rctx.TableCols, p.Name) {
			continue
		}
		name := "p_" + p.Name
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("p%d_%s", n, p.Name)
		}
		taken[name] = true
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: rctx.Object, Source: p.SourceName, Target: quoteIdent(name),
			Reason: "parameter renamed: PostgreSQL declares the RETURNS TABLE column " + quoteIdent(p.Name) + " as an OUT parameter of the same name (T-SQL functions are called with positional arguments, so no caller changes)",
			Level:  "info",
		})
		p.Name = name
	}
	fn.Params = tsqlSignature(rctx.Params, false)
}

// tsqlHasColumn reports whether cols has a column named name (PG name).
func tsqlHasColumn(cols []RoutineColumn, name string) bool {
	for _, c := range cols {
		if c.Name == name {
			return true
		}
	}
	return false
}

// tsqlReturnsTable renders `TABLE ("c" type, …)`.
func tsqlReturnsTable(cols []RoutineColumn) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = quoteIdent(c.Name) + " " + c.Type
	}
	return "TABLE (" + strings.Join(parts, ", ") + ")"
}

// tsqlInlineTVFColumns resolves the result columns of an inline TVF from
// its typed RETURN query: every projected item must be a column of a
// migrated table of the FROM clause (`c`, `t.c`, `t.*`, `*` over one
// table) or an aliased CAST / CONVERT. unresolved names the first item
// that is not ("" when every one is).
func (t *translator) tsqlInlineTVFColumns(sel *ast.SelectStmt, defaultSchema string) (cols []RoutineColumn, unresolved string) {
	if sel == nil {
		return nil, "the query did not parse"
	}
	// alias (lower-case; table name when unaliased) → table index.
	rels := map[string]int{}
	var order []int
	var walkFrom func(fi ast.FromItem)
	walkFrom = func(fi ast.FromItem) {
		switch x := fi.(type) {
		case *ast.FromTable:
			idx := t.tsqlTable(x.Schema, x.Name, defaultSchema)
			if idx < 0 {
				return
			}
			alias := x.Alias
			if alias == "" {
				alias = x.Name
			}
			rels[normalizeTSQLIdent(alias)] = idx
			order = append(order, idx)
		case *ast.FromJoin:
			walkFrom(x.Left)
			walkFrom(x.Right)
		}
	}
	for _, fi := range sel.From {
		walkFrom(fi)
	}
	column := func(qual, col string) (RoutineColumn, bool) {
		cn := normalizeTSQLIdent(col)
		try := func(idx int) (RoutineColumn, bool) {
			tbl := &t.res.Plan.Tables[idx]
			if ci := columnIndex(tbl.Columns, cn); ci >= 0 {
				return RoutineColumn{SourceName: col, Name: cn, Type: tbl.Columns[ci].Type}, true
			}
			return RoutineColumn{}, false
		}
		if qual != "" {
			if idx, ok := rels[normalizeTSQLIdent(qual)]; ok {
				return try(idx)
			}
			return RoutineColumn{}, false
		}
		var found RoutineColumn
		n := 0
		for _, idx := range order {
			if c, ok := try(idx); ok {
				found = c
				n++
			}
		}
		return found, n == 1
	}
	for _, it := range sel.Cols {
		switch {
		case it.Star:
			var idxs []int
			if it.Qualifier != "" {
				idx, ok := rels[normalizeTSQLIdent(it.Qualifier)]
				if !ok {
					return nil, it.Qualifier + ".*"
				}
				idxs = []int{idx}
			} else {
				if len(order) != 1 || len(sel.From) != 1 {
					return nil, "* over several relations"
				}
				idxs = order
			}
			for _, idx := range idxs {
				for _, c := range t.res.Plan.Tables[idx].Columns {
					cols = append(cols, RoutineColumn{SourceName: c.Name, Name: c.Name, Type: c.Type})
				}
			}
			continue
		}
		var rc RoutineColumn
		ok := false
		switch x := tsqlStripParens(it.Expr).(type) {
		case *ast.Ident:
			if !x.Variable && len(x.Parts) >= 1 && len(x.Parts) <= 2 {
				qual := ""
				if len(x.Parts) == 2 {
					qual = x.Parts[0]
				}
				rc, ok = column(qual, x.Parts[len(x.Parts)-1])
			}
		case *ast.CastExpr:
			if it.Alias != "" {
				rc, ok = RoutineColumn{Type: MapType(t.opt.SourceKind, x.Type, "", t.caps()).PG}, true
			}
		}
		if !ok {
			label := it.Alias
			if label == "" {
				label = pgast.WriteExpr(it.Expr)
			}
			return nil, label
		}
		if it.Alias != "" {
			rc.SourceName, rc.Name = it.Alias, normalizeTSQLIdent(it.Alias)
		}
		cols = append(cols, rc)
	}
	return cols, ""
}

// ---------------------------------------------------------------------------
// T-SQL triggers
// ---------------------------------------------------------------------------

// translateTSQLTrigger translates a DML trigger.
//
//   - AFTER (FOR) on a table → a statement-level AFTER trigger whose
//     transition tables are named like T-SQL's pseudo-tables:
//     REFERENCING NEW TABLE AS inserted (INSERT, UPDATE) OLD TABLE AS
//     deleted (UPDATE, DELETE). PostgreSQL refuses transition tables on
//     a multi-event trigger, so an `AFTER INSERT, UPDATE` trigger becomes
//     one PG trigger (and function) per event, each with the tables that
//     event has.
//   - INSTEAD OF on a view → INSTEAD OF … FOR EACH ROW (PG has no
//     statement-level INSTEAD OF): inserted / deleted are the NEW / OLD
//     row.
//   - INSTEAD OF on a table (PG only allows INSTEAD OF on views) →
//     BEFORE … FOR EACH ROW returning NULL, which runs the body instead
//     of the row operation.
func (t *translator) translateTSQLTrigger(s *ast.CreateTrigger) {
	st := t.tsql
	trgSchema := s.Schema
	if trgSchema == "" {
		trgSchema = s.Table.Schema
	}
	relSchema, relName := st.run.ResolveRelation(s.Table.Schema, s.Table.Name, trgSchema)
	key := t.tableKey(relSchema, relName)
	_, isTable := st.tables[key]
	_, isView := st.views[key]
	name := normalizeTSQLIdent(s.Name)
	obj := "trigger." + relSchema + "." + name
	if !isTable && !isView {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "CREATE TRIGGER " + s.Name + " ON " + s.Table.Name, Target: "(skipped)",
			Reason: "the trigger's relation " + relSchema + "." + relName + " is not migrated",
			Level:  "info",
		})
		return
	}
	events := make([]string, 0, len(s.Events))
	for _, e := range s.Events {
		events = append(events, strings.ToUpper(e))
	}
	if len(events) == 0 && s.Event != "" {
		events = []string{strings.ToUpper(s.Event)}
	}
	instead := strings.EqualFold(s.Time, "INSTEAD OF")
	if !instead && isView {
		t.warnSev(obj, "routine.untranslated_construct", "AFTER trigger on view "+relSchema+"."+relName+" has no PostgreSQL counterpart; skipped", SeverityBlocking)
		return
	}
	type pgTrig struct {
		name, fn string
		info     *TriggerInfo
	}
	var trigs []pgTrig
	switch {
	case instead && isView:
		ret := "NEW"
		if len(events) == 1 && events[0] == "DELETE" {
			ret = "OLD"
		}
		trigs = append(trigs, pgTrig{name, name + "_fn", &TriggerInfo{
			Timing: "INSTEAD OF", Events: events, ForEach: "ROW", OnView: true,
			Schema: relSchema, Table: relName, ReturnRow: ret,
		}})
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "INSTEAD OF " + strings.Join(events, ", ") + " ON view", Target: "INSTEAD OF … FOR EACH ROW",
			Reason: "PostgreSQL INSTEAD OF triggers are row-level: the body runs once per row, with inserted / deleted holding that single row (NEW / OLD), instead of once per statement over every affected row.",
			Level:  "info",
		})
	case instead:
		trigs = append(trigs, pgTrig{name, name + "_fn", &TriggerInfo{
			Timing: "BEFORE", Events: events, ForEach: "ROW",
			Schema: relSchema, Table: relName, ReturnRow: "NULL", InsteadGuard: true,
		}})
		msg := "INSTEAD OF trigger " + name + " on table " + relSchema + "." + relName + " is emulated by a BEFORE … FOR EACH ROW trigger returning NULL (PostgreSQL only has INSTEAD OF triggers on views): the body runs once per row with inserted / deleted holding that single row, and the row operation is skipped. The DML the body runs on " + relSchema + "." + relName + " itself goes through as a plain row operation (a guard setting), since SQL Server does not fire the INSTEAD OF trigger again for it. Review set-based logic (counts, aggregates over inserted / deleted)"
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "INSTEAD OF " + strings.Join(events, ", ") + " ON table", Target: "BEFORE … FOR EACH ROW … RETURN NULL",
			Reason: msg, Level: "warn",
		})
		t.warnSev(obj, "trigger.instead_of_table", msg, SeverityInfo)
	default:
		for _, ev := range events {
			info := &TriggerInfo{Timing: "AFTER", Events: []string{ev}, ForEach: "STATEMENT",
				Schema: relSchema, Table: relName, ReturnRow: "NULL"}
			if ev == "INSERT" || ev == "UPDATE" {
				info.NewTable = "inserted"
			}
			if ev == "UPDATE" || ev == "DELETE" {
				info.OldTable = "deleted"
			}
			trgName, fnName := name, name+"_fn"
			if len(events) > 1 {
				suffix := "_" + strings.ToLower(ev)
				trgName, fnName = name+suffix, name+suffix+"_fn"
			}
			trigs = append(trigs, pgTrig{trgName, fnName, info})
		}
		if len(events) > 1 {
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: "AFTER " + strings.Join(events, ", "), Target: fmt.Sprintf("%d statement-level PG triggers (one per event)", len(events)),
				Reason: "PostgreSQL refuses transition tables (inserted / deleted) on a trigger with more than one event: each event gets its own trigger and function, translated with the pseudo-tables that event has (an INSERT has no deleted rows, a DELETE no inserted ones).",
				Level:  "info",
			})
		}
	}
	if s.NotForReplication || len(s.Options) > 0 {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: obj, Source: "trigger options", Target: "(dropped)",
			Reason: "NOT FOR REPLICATION and the WITH options (EXECUTE AS, ENCRYPTION, APPEND) of a T-SQL trigger have no PostgreSQL counterpart.",
			Level:  "info",
		})
	}
	var stmts []pgast.Stmt
	var warnings, notes []string
	for _, tg := range trigs {
		rctx := &RoutineCtx{
			Run: st.run, Kind: RoutineTrigger, Object: obj,
			SourceSchema: trgSchema, SourceName: s.Name, Schema: relSchema, Name: tg.name,
			Body: s.Body, Trigger: tg.info,
		}
		if rctx.SourceSchema == "" {
			rctx.SourceSchema = "dbo"
		}
		body, w, n := t.tsqlRoutineBody(rctx)
		warnings = append(warnings, w...)
		notes = append(notes, n...)
		for ci, col := range tg.info.UpdatedColumns {
			mark := tsqlUpdateMarkTrigger(tg.name, ci)
			stmts = append(stmts, &pgast.CreateTrigger{
				Name: mark, Timing: "AFTER", Events: []string{"UPDATE"}, UpdateOf: []string{col},
				Schema: relSchema, Table: relName, ForEach: "STATEMENT",
				FnSchema: "tsql", FnName: "mark_column_updated", FnArgs: []string{tg.name, col},
			})
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: obj, Source: "UPDATE(" + col + ")", Target: "trigger " + mark + " AFTER UPDATE OF " + pgQuote(col) + " + tsql.take_column_updated()",
				Reason: "PostgreSQL fires an UPDATE OF " + col + " trigger exactly when the UPDATE statement's SET list names " + col + ", T-SQL's rule for UPDATE(" + col + "). A trigger with transition tables cannot have a column list, so the helper statement-level trigger " + mark + " (named to fire before " + tg.name + ") marks the statement, and the translated body reads and clears the mark when it starts.",
				Level:  "info",
			})
		}
		stmts = append(stmts,
			&pgast.CreateFunction{Schema: relSchema, Name: tg.fn, Returns: "trigger", Body: body},
			&pgast.CreateTrigger{
				Name: tg.name, Timing: tg.info.Timing, Events: tg.info.Events,
				Schema: relSchema, Table: relName, FnName: tg.fn, ForEach: tg.info.ForEach,
				NewTable: tg.info.NewTable, OldTable: tg.info.OldTable,
			})
	}
	st.triggerRoutines[t.tableKey(relSchema, name)] = append(st.triggerRoutines[t.tableKey(relSchema, name)], len(t.res.Plan.Routines))
	for _, tg := range trigs {
		st.triggerNames[len(t.res.Plan.Routines)] = append(st.triggerNames[len(t.res.Plan.Routines)], tg.name)
		for ci := range tg.info.UpdatedColumns {
			st.triggerNames[len(t.res.Plan.Routines)] = append(st.triggerNames[len(t.res.Plan.Routines)], tsqlUpdateMarkTrigger(tg.name, ci))
		}
	}
	t.res.Plan.Routines = append(t.res.Plan.Routines, PGRoutine{
		Kind: "trigger", Schema: relSchema, Name: name, RawBody: s.Body,
		DDL:   pgast.Write(stmts),
		Table: relName, FnName: trigs[0].fn,
	})
	t.rememberTrigger(name, relName)
	t.reportRoutineDiags(obj, dedupStrings(warnings), dedupStrings(notes))
}

// dedupStrings drops repeated entries, keeping the first occurrence.
func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// T-SQL sequences, no-op statements, comments
// ---------------------------------------------------------------------------

func (t *translator) translateTSQLSequence(s *ast.CreateSequence) {
	schema := t.useSchema(s.Schema)
	name := normalizeTSQLIdent(s.Name)
	as := "bigint" // T-SQL default
	if s.AsType != nil {
		switch x := s.AsType.(type) {
		case *ast.IntType:
			switch strings.ToUpper(x.Name) {
			case "TINYINT", "SMALLINT":
				as = "smallint"
			case "INT":
				as = "integer"
			}
		case *ast.DecimalType:
			t.res.Explanations = append(t.res.Explanations, Explanation{
				Object: "sequence." + schema + "." + name, Source: "AS " + tsqlTypeLabel(x), Target: "AS bigint",
				Reason: "PostgreSQL sequences are smallint, integer or bigint: a decimal / numeric sequence becomes bigint (values beyond 2^63-1 cannot be generated).",
				Level:  "warn",
			})
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE SEQUENCE IF NOT EXISTS %s.%s AS %s", quoteIdent(schema), quoteIdent(name), as)
	if s.HasIncr {
		fmt.Fprintf(&b, " INCREMENT BY %d", s.Increment)
	}
	switch {
	case s.NoMin:
		b.WriteString(" NO MINVALUE")
	case s.HasMin:
		fmt.Fprintf(&b, " MINVALUE %d", s.MinValue)
	}
	switch {
	case s.NoMax:
		b.WriteString(" NO MAXVALUE")
	case s.HasMax:
		fmt.Fprintf(&b, " MAXVALUE %d", s.MaxValue)
	}
	if s.HasStart {
		fmt.Fprintf(&b, " START WITH %d", s.Start)
	}
	if s.HasCache && s.Cache > 0 {
		fmt.Fprintf(&b, " CACHE %d", s.Cache)
	}
	if s.HasCycle && s.Cycle {
		b.WriteString(" CYCLE")
	} else {
		b.WriteString(" NO CYCLE")
	}
	b.WriteString(";")
	t.res.Plan.PreActions = append(t.res.Plan.PreActions, b.String())
	t.sequenceNames = append(t.sequenceNames, name)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: "sequence." + schema + "." + name, Source: "CREATE SEQUENCE", Target: "CREATE SEQUENCE … AS " + as,
		Reason: "T-SQL sequences map 1:1 (START WITH is the next value the source would hand out).",
		Level:  "info",
	})
}

// translateTSQLNoop reports the T-SQL objects the parser keeps as no-ops
// that a user may expect on PG. Script plumbing (USE, SET, PRINT, EXEC,
// GO, sqlcmd directives, BULK INSERT, …) is dropped silently.
func (t *translator) translateTSQLNoop(s *ast.NoopStmt) {
	reason := ""
	sev := Severity("")
	switch s.Kind {
	case "CREATE SYNONYM":
		reason = "PostgreSQL has no synonyms: create a view (or put the target schema on search_path) where the application uses it."
	case "CREATE XML SCHEMA COLLECTION":
		reason = "PostgreSQL does not validate XML against schema collections: typed xml columns become plain xml."
	case "CREATE FULLTEXT INDEX", "CREATE FULLTEXT CATALOG", "CREATE FULLTEXT STOPLIST":
		reason = "SQL Server full-text search is not migrated: create GIN indexes on to_tsvector(…) and rewrite CONTAINS / FREETEXT queries with @@ to_tsquery(…)."
	case "CREATE PRIMARY XML INDEX", "CREATE XML INDEX":
		reason = "PostgreSQL has no XML indexes: index the xpath() expressions the queries use."
	case "CREATE SPATIAL INDEX":
		reason = "Spatial index not migrated: create a GiST index on the PostGIS column."
	case "CREATE COLUMNSTORE INDEX":
		reason = "PostgreSQL has no columnstore indexes (a B-tree or BRIN index, or a columnar extension, may replace it)."
	case "CREATE PARTITION FUNCTION", "CREATE PARTITION SCHEME":
		reason = "T-SQL partitioning is not migrated: tables are created unpartitioned; use PostgreSQL declarative partitioning if needed."
	case "CREATE DDL TRIGGER":
		reason = "Database / server DDL triggers are not migrated: PostgreSQL event triggers (CREATE EVENT TRIGGER) cover DDL events with a different API."
		sev = SeverityInfo
	default:
		return
	}
	obj := "noop." + strings.ToLower(s.Kind)
	t.res.Explanations = append(t.res.Explanations, Explanation{
		Object: obj, Source: s.Kind, Target: "(not migrated)", Reason: reason, Level: "info",
	})
	if sev != "" {
		t.warnSev(obj, "trigger.ddl_not_migrated", reason, sev)
	}
}

// applyTSQLComments turns the MS_Description extended properties into
// COMMENT ON statements, once every object is known: table and column
// comments go into the CREATE TABLE script; view, routine and trigger
// comments follow their CREATE in the object's own DDL; index and
// constraint comments run after the post-copy indexes / FKs; schema,
// type and sequence comments run with the pre-actions.
func (t *translator) applyTSQLComments() {
	st := t.tsql
	write := func(object, target, body string) string {
		return pgast.Write([]pgast.Stmt{&pgast.CommentOn{Object: object, Target: target, Body: body}})
	}
	notMigrated := func(c *ast.CommentStmt, why string) {
		t.res.Explanations = append(t.res.Explanations, Explanation{
			Object: "comment." + strings.ToLower(c.ObjectKind) + "." + c.Schema + "." + c.Object + tsqlDotted(c.Column),
			Source: "MS_Description", Target: "(not migrated)", Reason: why, Level: "info",
		})
	}
	for _, c := range st.comments {
		if c.IsNull {
			continue
		}
		schema := t.schemaFor(c.Schema)
		obj := normalizeTSQLIdent(c.Object)
		key := t.tableKey(schema, obj)
		qual := quoteIdent(schema) + "." + quoteIdent(obj)
		switch c.ObjectKind {
		case "SCHEMA":
			if c.Schema == "" {
				notMigrated(c, "schema comment without a schema name")
				continue
			}
			if !st.schemaSeen[schema] {
				notMigrated(c, "the schema holds no migrated object")
				continue
			}
			t.res.Plan.PreActions = append(t.res.Plan.PreActions, strings.TrimSuffix(write("SCHEMA", quoteIdent(schema), c.Text), "\n"))
		case "TABLE":
			if idx, ok := st.tables[key]; ok {
				t.res.Plan.Tables[idx].Comment = c.Text
			} else if vi, ok := st.views[key]; ok {
				t.res.Plan.Views[vi].DDL += write("VIEW", qual, c.Text)
			} else {
				notMigrated(c, "the table is not migrated")
			}
		case "VIEW":
			if vi, ok := st.views[key]; ok {
				t.res.Plan.Views[vi].DDL += write("VIEW", qual, c.Text)
			} else {
				notMigrated(c, "the view is not migrated")
			}
		case "COLUMN":
			col := normalizeTSQLIdent(c.Column)
			if idx, ok := st.tables[key]; ok {
				tbl := &t.res.Plan.Tables[idx]
				if ci := columnIndex(tbl.Columns, col); ci >= 0 {
					tbl.Columns[ci].Comment = c.Text
					continue
				}
			}
			if vi, ok := st.views[key]; ok {
				t.res.Plan.Views[vi].DDL += write("COLUMN", qual+"."+quoteIdent(col), c.Text)
				continue
			}
			notMigrated(c, "the column is not migrated")
		case "PROCEDURE", "FUNCTION":
			if r, ok := st.routines[c.ObjectKind+"|"+key]; ok {
				t.res.Plan.Routines[r.idx].DDL += write(r.object, r.target, c.Text)
			} else {
				notMigrated(c, "the routine is not migrated")
			}
		case "TRIGGER":
			idxs := st.triggerRoutines[t.tableKey(schema, normalizeTSQLIdent(c.Column))]
			if len(idxs) == 0 {
				notMigrated(c, "the trigger is not migrated")
				continue
			}
			for _, ri := range idxs {
				r := &t.res.Plan.Routines[ri]
				for _, name := range st.triggerNames[ri] {
					r.DDL += write("TRIGGER", quoteIdent(name)+" ON "+quoteIdent(r.Schema)+"."+quoteIdent(r.Table), c.Text)
				}
			}
		case "INDEX", "CONSTRAINT":
			idx, ok := st.tables[key]
			if !ok {
				notMigrated(c, "the table is not migrated")
				continue
			}
			name := normalizeTSQLIdent(c.Column)
			if target, kind := t.tsqlConstraintTarget(idx, name); kind != "" {
				t.res.Plan.PostActions = append(t.res.Plan.PostActions, strings.TrimSuffix(write(kind, target, c.Text), "\n"))
			} else {
				notMigrated(c, "no migrated index or constraint has this name (a DEFAULT constraint has no PostgreSQL object)")
			}
		case "TYPE":
			if ref, ok := lookupTSQLUserType(t.userTypes, c.Schema, c.Object); ok && (ref.Kind == "domain" || ref.Kind == "composite") {
				kind := "TYPE"
				if ref.Kind == "domain" {
					kind = "DOMAIN"
				}
				t.res.Plan.PreActions = append(t.res.Plan.PreActions, strings.TrimSuffix(write(kind, quoteIdent(ref.Schema)+"."+quoteIdent(ref.Name), c.Text), "\n"))
			} else {
				notMigrated(c, "the type is not migrated")
			}
		case "SEQUENCE":
			t.res.Plan.PreActions = append(t.res.Plan.PreActions, strings.TrimSuffix(write("SEQUENCE", qual, c.Text), "\n"))
		default:
			notMigrated(c, "PostgreSQL has no comment on a T-SQL "+strings.ToLower(c.ObjectKind)+" (or the object is not migrated)")
		}
	}
}

// tsqlDotted returns "."+s, or "" for an empty s.
func tsqlDotted(s string) string {
	if s == "" {
		return ""
	}
	return "." + s
}


// tsqlConstraintTarget returns the COMMENT ON target and object kind of
// the index or constraint named name on the table at Plan.Tables index
// idx ("" kind when none has that name).
func (t *translator) tsqlConstraintTarget(idx int, name string) (string, string) {
	tbl := &t.res.Plan.Tables[idx]
	on := " ON " + quoteIdent(tbl.Schema) + "." + quoteIdent(tbl.Name)
	if tbl.PKName == name && name != "" {
		return quoteIdent(name) + on, "CONSTRAINT"
	}
	for _, n := range tbl.CheckNames {
		if n == name && n != "" {
			return quoteIdent(name) + on, "CONSTRAINT"
		}
	}
	for _, fk := range t.res.Plan.ForeignKeys {
		if fk.Schema == tbl.Schema && fk.Table == tbl.Name && fk.Name == name {
			return quoteIdent(name) + on, "CONSTRAINT"
		}
	}
	for _, ix := range t.res.Plan.Indexes {
		if ix.Schema == tbl.Schema && ix.Table == tbl.Name && ix.Name == name {
			return quoteIdent(tbl.Schema) + "." + quoteIdent(name), "INDEX"
		}
	}
	return "", ""
}

// tsqlDropFoldedColumnDups returns s without the columns whose folded
// name (normalizeTSQLIdent) repeats an earlier column's — [ID] and [id]
// of a case-sensitive database, or two names equal over their first 63
// bytes — each reported as a blocking collision: PG cannot hold both
// under one name, and keeping the second would make CREATE TABLE fail.
// The passes over s.Columns index tbl.Columns in step, so the duplicates
// are dropped before them. The table at Plan.Tables index idx then needs
// an explicit copy list (computeTSQLCopyColumns): the copier's catalog
// default would still select both source columns, which fold to the
// same PG column.
func (t *translator) tsqlDropFoldedColumnDups(idx int, s *ast.CreateTable, schema, name, srcSchema string) *ast.CreateTable {
	seen := map[string]string{}
	var keep []*ast.ColumnDef
	for _, c := range s.Columns {
		f := normalizeTSQLIdent(c.Name)
		if prev, dup := seen[f]; dup {
			t.tsqlFoldCollision("table."+schema+"."+name+"."+f,
				"columns "+prev+" and "+c.Name+" of "+srcSchema+"."+s.Name+" both become the PostgreSQL column "+f+
					" (identifiers are folded to lower case and cut to 63 bytes): only the first is created and copied. Rename one of them on the source before the migration")
			continue
		}
		seen[f] = c.Name
		keep = append(keep, c)
	}
	if len(keep) == len(s.Columns) {
		return s
	}
	t.tsql.explicitCopy[idx] = true
	cp := *s
	cp.Columns = keep
	return &cp
}

// tsqlSystemColumnTitle is the title of the blocking prerequisite
// listing the columns renamed off a PostgreSQL system column name.
const tsqlSystemColumnTitle = "Review SQL Server columns renamed off a PostgreSQL system column name"

// tsqlSystemColumnRenamed reports a column renamed by tsqlAvoidSystemName
// (rename is "schema.table.Source → new"): one blocking prerequisite lists
// them all. The migrated views, routines, indexes and constraints use the
// new name; SQL written outside the database (the application) does not,
// and its bare `xmin` would now read the system column without an error.
func (t *translator) tsqlSystemColumnRenamed(object, rename string) {
	msg := "column " + rename + ": its name is a PostgreSQL system column, which a table column cannot be named"
	t.warnSev(object, tsqlWarnSystemColumn, msg, SeverityBlocking)
	for i := range t.res.Prerequisites {
		if p := &t.res.Prerequisites[i]; p.Title == tsqlSystemColumnTitle {
			p.Object += ", " + object
			p.Description += "\n  • " + rename
			return
		}
	}
	t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
		Severity:    SeverityBlocking,
		Category:    CatManualReview,
		Object:      object,
		Title:       tsqlSystemColumnTitle,
		Description: "PostgreSQL reserves the column names tableoid, xmin, cmin, xmax, cmax and ctid; these source columns get a trailing _ (the migrated DDL, copy, indexes, constraints, views and routines use the new name):\n\n  • " + rename,
		Remediation: "SQL outside the database that still names a column the old way reads the PostgreSQL system column instead, without an error: rename the column in the application queries (or on the source, then re-plan), then acknowledge this prerequisite.",
	})
}

// tsqlFoldCollisionTitle is the title of the blocking prerequisite
// gathering the name.fold_collision warnings.
const tsqlFoldCollisionTitle = "Rename SQL Server objects whose names fold to one PostgreSQL name"

// tsqlFoldCollision reports two source objects (tables, columns of one
// table) folding to one PG name: a blocking name.fold_collision warning
// and its blocking prerequisite (one for every collision, the objects
// accumulating on it), so the run is gated until it is acknowledged —
// only the first object is migrated.
func (t *translator) tsqlFoldCollision(object, msg string) {
	t.warnSev(object, tsqlWarnFoldCollision, msg, SeverityBlocking)
	for i := range t.res.Prerequisites {
		if p := &t.res.Prerequisites[i]; p.Title == tsqlFoldCollisionTitle {
			p.Object += ", " + object
			p.Description += "\n  • " + msg
			return
		}
	}
	t.res.Prerequisites = append(t.res.Prerequisites, Prerequisite{
		Severity: SeverityBlocking,
		Category: CatManualReview,
		Object:   object,
		Title:    tsqlFoldCollisionTitle,
		Description: "PostgreSQL folds the SQL Server identifiers to lower case and keeps 63 bytes of them; in a case-sensitive (_CS_ / _BIN2) database, or past 63 bytes, two source names become one:\n\n  • " + msg +
			"\n\nOnly the first object of each pair is created and copied; the other one is not migrated.",
		Remediation: "Rename one object of each pair on the source (sp_rename) and re-plan, or migrate the other one separately. Acknowledge this prerequisite to migrate without it.",
	})
}

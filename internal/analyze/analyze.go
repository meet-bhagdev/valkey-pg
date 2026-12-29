// Package analyze decides, per SQL text, whether a statement may be served
// from cache, which tables it reads, and what side effects it has (writes,
// session settings) so the proxy can keep read-your-writes and cache keys
// correct. Decisions are conservative: anything not understood is forwarded.
package analyze

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

type Kind int

const (
	KindOther    Kind = iota // DDL, utility, unknown: forwarded, invalidates session reads
	KindSelect               // read-only SELECT (cacheable or not)
	KindWrite                // INSERT/UPDATE/DELETE/MERGE/TRUNCATE/COPY FROM
	KindSet                  // SET / RESET / DISCARD
	KindTxn                  // BEGIN / COMMIT / ROLLBACK / SAVEPOINT
	KindListen               // LISTEN: session switches to raw passthrough
	KindHarmless             // SHOW, plain EXPLAIN, NOTIFY etc.: no data effect
)

type Analysis struct {
	Kind           Kind
	Cacheable      bool
	Reason         string   // why not cacheable (metrics label)
	Tables         []string // relations read (lower-case relname, sorted, unique)
	WriteTables    []string // relations possibly written
	WritesAll      bool     // effect unknown: treat every table as written
	NoCacheSession bool     // e.g. set_config(): session state we cannot fingerprint

	// Session-setting effects (KindSet).
	SetVar     string
	SetValue   string // canonical JSON of the args; "" for RESET
	ResetAll   bool   // RESET ALL or DISCARD ALL
	DiscardAll bool   // DISCARD ALL also resets role and session_authorization
}

// ---- function policy ----

// Builtins that are deterministic given the session fingerprint (TimeZone,
// DateStyle, SET history are part of the cache key).
var cacheableFuncs = set(
	// aggregates
	"count", "sum", "avg", "min", "max", "string_agg", "array_agg", "bool_and", "bool_or", "every",
	"json_agg", "jsonb_agg", "json_object_agg", "jsonb_object_agg", "stddev", "stddev_pop", "stddev_samp",
	"variance", "var_pop", "var_samp", "percentile_cont", "percentile_disc", "mode", "bit_and", "bit_or",
	"corr", "covar_pop", "covar_samp",
	// window
	"row_number", "rank", "dense_rank", "percent_rank", "cume_dist", "ntile", "lag", "lead",
	"first_value", "last_value", "nth_value",
	// math
	"abs", "ceil", "ceiling", "floor", "round", "trunc", "sign", "sqrt", "power", "pow", "exp", "ln", "log",
	"mod", "div", "width_bucket",
	// text
	"lower", "upper", "length", "char_length", "octet_length", "substr", "substring", "trim", "btrim",
	"ltrim", "rtrim", "lpad", "rpad", "replace", "split_part", "left", "right", "concat", "concat_ws",
	"position", "strpos", "starts_with", "md5", "initcap", "reverse", "repeat", "to_char", "format",
	"regexp_replace", "regexp_match", "regexp_matches", "translate",
	// date/time (deterministic given TimeZone/DateStyle)
	"date_trunc", "date_part", "extract", "timezone", "date_bin", "make_date", "make_time", "make_timestamp",
	"make_timestamptz", "make_interval", "to_date", "to_timestamp", "justify_days", "justify_hours",
	"justify_interval", "isfinite",
	// sets / arrays / json
	"generate_series", "unnest", "array_length", "cardinality", "array_position", "array_to_string",
	"jsonb_extract_path", "jsonb_extract_path_text", "json_extract_path", "json_extract_path_text",
	"jsonb_array_length", "json_array_length", "jsonb_build_object", "json_build_object",
	"jsonb_build_array", "json_build_array", "to_jsonb", "to_json", "row_to_json", "jsonb_typeof",
	"jsonb_array_elements", "jsonb_array_elements_text", "jsonb_each", "jsonb_object_keys",
	"num_nonnulls", "num_nulls",
)

// Not cacheable (time, randomness, environment) but known to have no data
// side effects, so they don't force read-your-writes invalidation.
var harmlessFuncs = set(
	// read-only catalog helpers drivers and ORMs call (pgjdbc, Hibernate, Rails)
	"pg_get_expr", "pg_type_is_visible", "pg_table_is_visible", "pg_function_is_visible",
	"pg_get_constraintdef", "pg_get_viewdef", "pg_get_userbyid", "pg_get_serial_sequence",
	"pg_get_functiondef", "pg_get_function_arguments", "pg_get_function_result", "pg_encoding_to_char",
	"pg_get_triggerdef", "pg_get_ruledef", "pg_get_keywords", "pg_index_column_has_property",
	"array_upper", "array_lower", "quote_ident", "quote_literal", "has_column_privilege",
	"has_function_privilege", "has_database_privilege", "has_sequence_privilege", "pg_has_role",
	"now", "current_timestamp", "clock_timestamp", "statement_timestamp", "transaction_timestamp",
	"timeofday", "random", "random_normal", "gen_random_uuid", "uuid_generate_v4", "age",
	"current_setting", "version", "pg_backend_pid", "pg_postmaster_start_time", "txid_current",
	"pg_sleep", "pg_current_wal_lsn", "pg_current_wal_flush_lsn", "pg_is_in_recovery",
	"inet_server_addr", "current_database", "current_schema", "current_schemas", "pg_typeof",
	"format_type", "has_table_privilege", "has_schema_privilege", "pg_get_indexdef", "obj_description",
	"col_description", "pg_relation_size", "pg_total_relation_size", "pg_size_pretty", "nextval",
	"currval", "lastval", "setval", "pg_advisory_lock", "pg_advisory_unlock", "pg_try_advisory_lock",
	"pg_advisory_xact_lock", "pg_column_size",
)

// SET variables that cannot change query results.
var harmlessSetVars = set(
	"application_name", "statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout",
	"idle_session_timeout", "client_min_messages", "work_mem", "maintenance_work_mem", "jit",
	"random_page_cost", "seq_page_cost", "effective_cache_size", "max_parallel_workers_per_gather",
	"synchronous_commit", "default_transaction_isolation", "default_transaction_read_only",
	"transaction_isolation", "transaction_read_only", "session characteristics", "transaction",
	"plan_cache_mode", "geqo", "track_io_timing",
)

// Date/time input words Postgres replaces with the current time when it
// parses a value, in any position ('today 13:00', '13:00 today').
var specialDateWords = []string{"now", "today", "tomorrow", "yesterday"}

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// ---- cache of analyses by SQL text ----

type Analyzer struct {
	mu    sync.RWMutex
	cache map[string]*Analysis
	max   int
}

func New(max int) *Analyzer { return &Analyzer{cache: map[string]*Analysis{}, max: max} }

func (a *Analyzer) Analyze(sql string) *Analysis {
	a.mu.RLock()
	r, ok := a.cache[sql]
	a.mu.RUnlock()
	if ok {
		return r
	}
	r = analyze(sql)
	a.mu.Lock()
	if len(a.cache) >= a.max {
		a.cache = map[string]*Analysis{} // crude reset; analysis is cheap to redo
	}
	a.cache[sql] = r
	a.mu.Unlock()
	return r
}

// ---- analysis ----

func analyze(sql string) *Analysis {
	js, err := pg_query.ParseToJSON(sql)
	if err != nil {
		return &Analysis{Kind: KindOther, Reason: "parse_error", WritesAll: true}
	}
	var tree struct {
		Stmts []struct {
			Stmt map[string]any `json:"stmt"`
		} `json:"stmts"`
	}
	if err := json.Unmarshal([]byte(js), &tree); err != nil {
		return &Analysis{Kind: KindOther, Reason: "parse_error", WritesAll: true}
	}
	if len(tree.Stmts) == 0 {
		return &Analysis{Kind: KindHarmless, Reason: "empty"}
	}
	if len(tree.Stmts) > 1 {
		// Multi-statement simple query: never cached; union of effects.
		out := &Analysis{Kind: KindOther, Reason: "multi_statement"}
		ws := map[string]bool{}
		for _, s := range tree.Stmts {
			one := analyzeStmt(s.Stmt)
			if one.WritesAll || one.Kind == KindOther || one.Kind == KindSet || one.Kind == KindListen {
				out.WritesAll = true
			}
			if one.NoCacheSession || one.Kind == KindSet {
				out.NoCacheSession = true // can't tell if the SET took effect
			}
			for _, t := range one.WriteTables {
				ws[t] = true
			}
		}
		out.WriteTables = keys(ws)
		return out
	}
	return analyzeStmt(tree.Stmts[0].Stmt)
}

func analyzeStmt(stmt map[string]any) *Analysis {
	var typ string
	var node any
	for k, v := range stmt {
		typ, node = k, v
	}
	switch typ {
	case "SelectStmt":
		return analyzeSelect(node)
	case "InsertStmt", "UpdateStmt", "DeleteStmt", "MergeStmt", "TruncateStmt":
		w := walkTables(typ, node)
		return &Analysis{Kind: KindWrite, Reason: "write", WriteTables: w.tables,
			WritesAll: w.unknownFunc, NoCacheSession: w.sessionUnsafe()}
	case "CopyStmt":
		m, _ := node.(map[string]any)
		if q, ok := m["query"].(map[string]any); ok {
			// COPY (query) TO runs the query, which may be a DML ... RETURNING
			// or call functions with side effects.
			in := analyzeStmt(q)
			switch {
			case in.Kind == KindWrite:
				return &Analysis{Kind: KindWrite, Reason: "copy_query_write", WriteTables: in.WriteTables,
					WritesAll: in.WritesAll, NoCacheSession: in.NoCacheSession}
			case in.Kind == KindSelect && !in.WritesAll && !in.NoCacheSession:
				return &Analysis{Kind: KindHarmless, Reason: "copy_to"}
			default:
				return &Analysis{Kind: KindOther, Reason: "copy_query", WritesAll: true, NoCacheSession: in.NoCacheSession}
			}
		}
		if b, _ := m["is_from"].(bool); b {
			w := walkTables(typ, node)
			return &Analysis{Kind: KindWrite, Reason: "copy_from", WriteTables: w.tables,
				WritesAll: w.unknownFunc, NoCacheSession: w.sessionUnsafe()}
		}
		return &Analysis{Kind: KindHarmless, Reason: "copy_to"}
	case "VariableSetStmt":
		return analyzeSet(node)
	case "DiscardStmt":
		m, _ := node.(map[string]any)
		if t, _ := m["target"].(string); t == "DISCARD_ALL" {
			return &Analysis{Kind: KindSet, Reason: "set", ResetAll: true, DiscardAll: true}
		}
		return &Analysis{Kind: KindHarmless, Reason: "discard"}
	case "TransactionStmt":
		return &Analysis{Kind: KindTxn, Reason: "txn_control"}
	case "ListenStmt":
		return &Analysis{Kind: KindListen, Reason: "listen"}
	case "VariableShowStmt", "NotifyStmt", "UnlistenStmt", "DeallocateStmt", "CheckPointStmt":
		return &Analysis{Kind: KindHarmless, Reason: "utility"}
	case "ExplainStmt":
		m, _ := node.(map[string]any)
		if hasOption(m["options"], "analyze") {
			// EXPLAIN ANALYZE executes the statement, so it has its side effects.
			a := &Analysis{Kind: KindOther, Reason: "explain_analyze", WritesAll: true}
			if q, ok := m["query"].(map[string]any); ok {
				in := analyzeStmt(q)
				a.WriteTables, a.NoCacheSession = in.WriteTables, in.NoCacheSession || in.Kind == KindSet
			} else {
				a.NoCacheSession = true
			}
			return a
		}
		return &Analysis{Kind: KindHarmless, Reason: "explain"}
	case "DoStmt", "CallStmt":
		// May SET session state or create temp tables we can't see.
		return &Analysis{Kind: KindOther, Reason: "do_or_call", WritesAll: true, NoCacheSession: true}
	case "ExecuteStmt":
		// Runs a prepared statement we never analyzed.
		return &Analysis{Kind: KindOther, Reason: "execute", WritesAll: true, NoCacheSession: true}
	default:
		// DDL, PREPARE, VACUUM ... unknown data effects. A temp relation or
		// type shadows a cached name for this session, and CREATE TABLE AS,
		// DECLARE ... FETCH and CHECK validation run the functions they name.
		w := walkTables(typ, node)
		return &Analysis{Kind: KindOther, Reason: "utility_or_ddl", WritesAll: true,
			NoCacheSession: w.sessionUnsafe() || w.tempName}
	}
}

type walkResult struct {
	tables       []string
	notCacheable string
	unknownFunc  bool
	setConfig    bool
	dataModCTE   bool
	tempRel      bool // creates or names a relation in a temporary schema
	tempName     bool // some identifier is in a pg_temp schema (types, DROP lists)
}

// sessionUnsafe reports whether running the statement may change session
// state the cache key can't see: an unknown function may call set_config
// or create a temp table, and a temp relation shadows a cached table name.
func (w walkResult) sessionUnsafe() bool { return w.unknownFunc || w.setConfig || w.tempRel }

func analyzeSelect(node any) *Analysis {
	m, _ := node.(map[string]any)
	w := walkTables("SelectStmt", node)
	if m["intoClause"] != nil {
		return &Analysis{Kind: KindOther, Reason: "select_into", WriteTables: w.tables, WritesAll: true,
			NoCacheSession: w.sessionUnsafe()}
	}
	// A function we don't know might write, or change session state
	// (set_config, search_path) that the cache key can't see.
	a := &Analysis{Kind: KindSelect, Tables: w.tables, NoCacheSession: w.sessionUnsafe()}
	switch {
	case w.dataModCTE:
		a.Kind, a.Reason, a.WriteTables, a.WritesAll = KindWrite, "data_modifying_cte", w.tables, w.unknownFunc
	case w.setConfig:
		a.Reason, a.WritesAll = "set_config", true
	case w.notCacheable != "":
		a.Reason, a.WritesAll = w.notCacheable, w.unknownFunc
	case len(w.tables) == 0:
		a.Reason = "no_tables"
	default:
		a.Cacheable = true
	}
	return a
}

// cteScope holds the CTE names visible at one point of the tree.
type cteScope struct {
	names  map[string]bool
	parent *cteScope
}

func (s *cteScope) has(name string) bool {
	for ; s != nil; s = s.parent {
		if s.names[name] {
			return true
		}
	}
	return false
}

// Statements whose "relation" is the target table. CTEs never hide a target.
var dmlStmts = set("InsertStmt", "UpdateStmt", "DeleteStmt", "MergeStmt")

// walkTables collects the relations a statement names and the expression
// features that make it uncacheable. typ is the node type of root.
//
// An unqualified name is a CTE reference only where Postgres resolves it as
// one: a WITH item is visible to the main body of its statement and to later
// items of the same WITH, and with RECURSIVE to every item including itself.
// Nested WITH clauses shadow outer ones. Anything else counts as a table, so
// a scoping mistake over-invalidates or makes the query uncacheable
// (unknown table) instead of hiding a real table.
func walkTables(typ string, root any) walkResult {
	var res walkResult
	tables := map[string]bool{}
	var refs []struct{ schema, name string }

	notc := func(r string) {
		if res.notCacheable == "" {
			res.notCacheable = r
		}
	}

	var walk func(key string, v any, scope *cteScope)

	// walkWith walks the items of a WITH clause and returns the scope its
	// statement body sees.
	walkWith := func(wc map[string]any, outer *cteScope) *cteScope {
		items, _ := wc["ctes"].([]any)
		inner := &cteScope{names: map[string]bool{}, parent: outer}
		name := func(e any) string {
			m, _ := e.(map[string]any)
			c, _ := m["CommonTableExpr"].(map[string]any)
			n, _ := c["ctename"].(string)
			return n
		}
		if rec, _ := wc["recursive"].(bool); rec {
			for _, e := range items {
				if n := name(e); n != "" {
					inner.names[n] = true
				}
			}
			for _, e := range items {
				walk("", e, inner)
			}
			return inner
		}
		for _, e := range items {
			walk("", e, inner) // sees only the items before it
			if n := name(e); n != "" {
				inner.names[n] = true
			}
		}
		return inner
	}

	walk = func(key string, v any, scope *cteScope) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(key, e, scope)
			}
		case map[string]any:
			if p, _ := x["relpersistence"].(string); p == "t" {
				res.tempRel = true
			}
			if s, _ := x["schemaname"].(string); isTempSchema(s) {
				res.tempRel = true
			}
			// A RangeVar appears either wrapped as {"RangeVar": {...}} or, for
			// typed fields such as InsertStmt.relation, bare. Both carry relname.
			if name, ok := x["relname"].(string); ok {
				schema, _ := x["schemaname"].(string)
				if schema != "" || !scope.has(name) {
					refs = append(refs, struct{ schema, name string }{schema, name})
				}
			}
			if wc, ok := x["withClause"].(map[string]any); ok {
				scope = walkWith(wc, scope)
			}
			// Sorted so the first reason found doesn't depend on map order.
			for _, k := range sortedKeys(x) {
				child := x[k]
				switch k {
				case "withClause":
					continue
				case "relation":
					if dmlStmts[key] {
						walk(k, child, nil)
						continue
					}
				case "intoClause":
					walk(k, child, nil) // SELECT INTO target, never a CTE
					continue
				case "FuncCall":
					fc, _ := child.(map[string]any)
					schema, name := funcName(fc["funcname"])
					switch {
					case schema != "" && schema != "pg_catalog":
						notc("user_function")
						res.unknownFunc = true
					case name == "set_config":
						// set_config('jit', 'off', false) and friends can't change
						// results (asyncpg does this around type introspection).
						// Any other or non-constant setting name poisons the session.
						if v := setConfigName(fc["args"]); v == "" || !harmlessSetting(v) {
							res.setConfig = true
						}
						notc("volatile_function")
					case cacheableFuncs[name]:
					case harmlessFuncs[name]:
						notc("volatile_function")
					default:
						notc("function:" + name)
						res.unknownFunc = true
					}
				case "A_Const":
					// 'today' is converted when the statement is parsed,
					// with or without a cast ('now'::timestamptz, d = 'today').
					c, _ := child.(map[string]any)
					sv, _ := c["sval"].(map[string]any)
					if s, _ := sv["sval"].(string); hasSpecialDateWord([]byte(s)) {
						notc("special_date_literal")
					}
				case "String":
					sv, _ := child.(map[string]any)
					if s, _ := sv["sval"].(string); isTempSchema(s) {
						res.tempName = true
					}
				case "SQLValueFunction":
					notc("sql_value_function")
				case "lockingClause":
					if l, ok := child.([]any); ok && len(l) > 0 {
						notc("locking_clause")
					}
				case "RangeTableSample":
					notc("tablesample")
				case "CurrentOfExpr":
					notc("current_of")
				case "CommonTableExpr":
					cte, _ := child.(map[string]any)
					if q, ok := cte["ctequery"].(map[string]any); ok {
						for qk := range q {
							if dmlStmts[qk] {
								res.dataModCTE = true
							}
						}
					}
				}
				walk(k, child, scope)
			}
		}
	}
	walk(typ, root, nil)

	for _, r := range refs {
		schema, name := strings.ToLower(r.schema), strings.ToLower(r.name)
		switch {
		case isTempSchema(r.schema):
			// The session's own temp table, never the shared one.
			notc("temp_relation")
		case strings.HasPrefix(schema, "pg_") || schema == "information_schema" || strings.HasPrefix(name, "pg_"):
			notc("system_catalog")
		}
		tables[r.name] = true
	}
	if res.tempRel {
		notc("temp_relation")
	}
	res.tables = keys(tables)
	return res
}

// isTempSchema reports whether a schema name is a session's temporary
// schema (pg_temp, pg_temp_N). Case-insensitive to err on the safe side.
func isTempSchema(s string) bool {
	return len(s) >= 7 && strings.EqualFold(s[:7], "pg_temp")
}

func analyzeSet(node any) *Analysis {
	m, _ := node.(map[string]any)
	kind, _ := m["kind"].(string)
	name, _ := m["name"].(string)
	name = strings.ToLower(name)
	isLocal, _ := m["is_local"].(bool)
	a := &Analysis{Kind: KindSet, Reason: "set"}
	if kind == "VAR_RESET_ALL" {
		a.ResetAll = true
		return a
	}
	// SET x FROM CURRENT re-applies the current value, so the session
	// fingerprint stays right as it is.
	if isLocal || kind == "VAR_SET_CURRENT" || harmlessSetVars[name] || strings.HasPrefix(name, "enable_") || strings.HasPrefix(name, "log_") {
		a.Kind = KindHarmless
		return a
	}
	a.SetVar = name
	if kind == "VAR_SET_VALUE" {
		b, _ := json.Marshal(stripLocations(m["args"]))
		a.SetValue = string(b)
	} else if kind == "VAR_SET_MULTI" {
		a.SetValue = "?" + kind // can't know the value; still distinct
	}
	return a
}

// ---- helpers ----

// funcName returns the schema and name of a function call as the parser
// left them. Unquoted names are already folded to lower case, so a quoted
// "Lower" is a different (user) function and must not match the allowlist.
func funcName(v any) (schema, name string) {
	l, _ := v.([]any)
	var parts []string
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			if s, ok := m["String"].(map[string]any); ok {
				if sv, ok := s["sval"].(string); ok {
					parts = append(parts, sv)
				}
			}
		}
	}
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return "", parts[0]
	default:
		return parts[len(parts)-2], parts[len(parts)-1]
	}
}

func hasOption(v any, name string) bool {
	l, _ := v.([]any)
	for _, e := range l {
		m, _ := e.(map[string]any)
		de, _ := m["DefElem"].(map[string]any)
		if n, _ := de["defname"].(string); strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

func stripLocations(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = stripLocations(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if k == "location" {
				continue
			}
			out[k] = stripLocations(e)
		}
		return out
	}
	return v
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// IsSpecialDateParam reports whether a text parameter value may contain a
// date/time word Postgres evaluates at execution time ('now', 'today 13:00').
// False positives only cost a cache miss.
func IsSpecialDateParam(v []byte) bool { return hasSpecialDateWord(v) }

// hasSpecialDateWord reports whether s contains now, today, tomorrow or
// yesterday as a whole word (a run of ASCII letters), in any case. Postgres
// splits date/time input on spaces and punctuation and accepts these words
// in any position. A word directly followed by '-', '/' or '.' is skipped:
// the date parser glues it into one date field ('today-ish'), which fails.
func hasSpecialDateWord(s []byte) bool {
	isLetter := func(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
	for i := 0; i < len(s); {
		if !isLetter(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isLetter(s[j]) {
			j++
		}
		if j < len(s) && (s[j] == '-' || s[j] == '/' || s[j] == '.') {
			i = j
			continue
		}
		for _, w := range specialDateWords {
			if j-i == len(w) && lowerEq(s[i:j], w) {
				return true
			}
		}
		i = j
	}
	return false
}

// lowerEq compares ASCII letters b to the lower-case word w.
func lowerEq(b []byte, w string) bool {
	for k := range b {
		if b[k]|0x20 != w[k] {
			return false
		}
	}
	return true
}

// setConfigName returns set_config's first argument when it is a string
// constant, lower-cased, else "".
func setConfigName(args any) string {
	l, _ := args.([]any)
	if len(l) == 0 {
		return ""
	}
	m, _ := l[0].(map[string]any)
	ac, _ := m["A_Const"].(map[string]any)
	sv, _ := ac["sval"].(map[string]any)
	s, _ := sv["sval"].(string)
	return strings.ToLower(strings.TrimSpace(s))
}

func harmlessSetting(name string) bool {
	return harmlessSetVars[name] || strings.HasPrefix(name, "enable_") || strings.HasPrefix(name, "log_")
}

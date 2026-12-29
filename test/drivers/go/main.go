// Driver-matrix program for Go drivers: pgx v5 (every QueryExecMode) and
// lib/pq. It runs the standard operations once and prints a canonical
// transcript; run.sh runs it directly against Postgres and twice through the
// proxy and diffs the transcripts.
//
// Env: T_HOST T_PORT T_SSL(disable|require) T_USER T_PASS T_DB T_LABEL T_MODE
// T_MODE: pgx-cache_statement | pgx-cache_describe | pgx-describe_exec |
//
//	pgx-exec | pgx-simple_protocol | pq | pq-binary_parameters
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lib/pq"
)

var ctx = context.Background()

type result struct {
	cols []string
	rows [][]string
	raw  []byte // concatenated raw wire values (pgx only)
	tag  string
}

type session interface {
	query(q string, args ...any) (*result, error)
	exec(q string, args ...any) (string, error)
	close()
}

// ---------------- pgx ----------------

type pgxSess struct{ c *pgx.Conn }

func (s *pgxSess) query(q string, args ...any) (*result, error) {
	rows, err := s.c.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	r := &result{}
	for _, f := range rows.FieldDescriptions() {
		r.cols = append(r.cols, fmt.Sprintf("%s:oid=%d:tbl=%d:att=%d:size=%d:mod=%d:fmt=%d",
			f.Name, f.DataTypeOID, f.TableOID, f.TableAttributeNumber, f.DataTypeSize, f.TypeModifier, f.Format))
	}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		var line []string
		for _, v := range vals {
			line = append(line, fv(v))
		}
		for _, rv := range rows.RawValues() {
			if rv == nil {
				r.raw = append(r.raw, 0xff, 0xff, 0xff, 0xff)
				continue
			}
			r.raw = append(r.raw, byte(len(rv)>>24), byte(len(rv)>>16), byte(len(rv)>>8), byte(len(rv)))
			r.raw = append(r.raw, rv...)
		}
		r.rows = append(r.rows, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	r.tag = rows.CommandTag().String()
	return r, nil
}

func (s *pgxSess) exec(q string, args ...any) (string, error) {
	t, err := s.c.Exec(ctx, q, args...)
	return t.String(), err
}

func (s *pgxSess) close() { s.c.Close(ctx) }

// ---------------- lib/pq via database/sql ----------------

type pqSess struct {
	db *sql.DB
	c  *sql.Conn
}

func (s *pqSess) query(q string, args ...any) (*result, error) {
	for i, a := range args {
		switch v := a.(type) {
		case []int32, []string:
			args[i] = pq.Array(v)
		}
	}
	rows, err := s.c.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	r := &result{}
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	for _, ct := range cts {
		r.cols = append(r.cols, ct.Name()+":"+ct.DatabaseTypeName())
	}
	for rows.Next() {
		vals := make([]any, len(cts))
		ptrs := make([]any, len(cts))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var line []string
		for _, v := range vals {
			line = append(line, fv(v))
		}
		r.rows = append(r.rows, line)
	}
	return r, rows.Err()
}

func (s *pqSess) exec(q string, args ...any) (string, error) {
	res, err := s.c.ExecContext(ctx, q, args...)
	if err != nil {
		return "", err
	}
	n, _ := res.RowsAffected()
	return fmt.Sprintf("rows=%d", n), nil
}

func (s *pqSess) close() { s.c.Close(); s.db.Close() }

// ---------------- value formatting ----------------

func fv(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return "bytes:" + hex.EncodeToString(x)
	case string:
		return "str:" + strconv.Quote(x)
	case time.Time:
		return "time:" + x.Format(time.RFC3339Nano) + "@" + x.Location().String()
	case float32:
		return "f32:" + strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		return "f64:" + strconv.FormatFloat(x, 'g', -1, 64)
	case [16]byte:
		return "uuid:" + hex.EncodeToString(x[:])
	case pgtype.Numeric:
		b, _ := x.MarshalJSON()
		return "numeric:" + string(b)
	case pgtype.Interval:
		return fmt.Sprintf("interval:%dus:%dd:%dm:%v", x.Microseconds, x.Days, x.Months, x.Valid)
	case netip.Prefix:
		return "inet:" + x.String()
	case map[string]any, []any:
		b, _ := json.Marshal(x) // map keys are sorted
		return fmt.Sprintf("%T:%s", x, b)
	default:
		return fmt.Sprintf("%T:%v", x, x)
	}
}

func errLine(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return fmt.Sprintf("ERR sev=%s code=%s msg=%q detail=%q hint=%q pos=%d", pg.Severity, pg.Code, pg.Message, pg.Detail, pg.Hint, pg.Position)
	}
	var pe *pq.Error
	if errors.As(err, &pe) {
		return fmt.Sprintf("ERR sev=%s code=%s msg=%q detail=%q hint=%q pos=%s", pe.Severity, pe.Code, pe.Message, pe.Detail, pe.Hint, pe.Position)
	}
	return "ERR other: " + err.Error()
}

// ---------------- the standard operations ----------------

type out struct{ b strings.Builder }

func (o *out) op(name string)          { fmt.Fprintf(&o.b, "## %s\n", name) }
func (o *out) line(f string, a ...any) { fmt.Fprintf(&o.b, f+"\n", a...) }
func (o *out) fatal(where string, err error) {
	fmt.Fprint(os.Stdout, o.b.String())
	fmt.Printf("FATAL %s: %v\n", where, err)
	os.Exit(1)
}

func (o *out) result(r *result, err error) {
	if err != nil {
		o.line("%s", errLine(err))
		return
	}
	o.line("cols: %s", strings.Join(r.cols, " | "))
	for _, row := range r.rows {
		o.line("row: %s", strings.Join(row, " | "))
	}
	o.line("rows=%d tag=%q", len(r.rows), r.tag)
	if r.raw != nil {
		o.line("raw_sha=%x", sha256.Sum256(r.raw))
	}
}

func (o *out) digest(r *result, err error) {
	if err != nil {
		o.line("%s", errLine(err))
		return
	}
	h := sha256.New()
	for _, row := range r.rows {
		h.Write([]byte(strings.Join(row, "|") + "\n"))
	}
	o.line("cols: %s", strings.Join(r.cols, " | "))
	if len(r.rows) > 0 {
		o.line("first: %s", strings.Join(r.rows[0], " | "))
		o.line("last: %s", strings.Join(r.rows[len(r.rows)-1], " | "))
	}
	o.line("rows=%d tag=%q sha=%x", len(r.rows), r.tag, h.Sum(nil))
	if r.raw != nil {
		o.line("raw_sha=%x", sha256.Sum256(r.raw))
	}
}

func scalar(r *result, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if len(r.rows) != 1 || len(r.rows[0]) < 1 {
		return "", fmt.Errorf("expected one row, got %d", len(r.rows))
	}
	return r.rows[0][len(r.rows[0])-1], nil
}

func toInt(s string) int64 {
	i := strings.LastIndex(s, ":")
	n, _ := strconv.ParseInt(s[i+1:], 10, 64)
	return n
}

func run(s session, o *out, label string) {
	const allTypes = "SELECT * FROM drv.types"

	o.op("01 select_all_types_no_params")
	o.result(s.query(allTypes + " ORDER BY id"))

	o.op("02 param_by_id")
	for id := 1; id <= 6; id++ {
		o.result(s.query(allTypes+" WHERE id = $1", id))
	}

	o.op("03 param_each_type")
	ts := func(v string) time.Time { t, _ := time.Parse(time.RFC3339Nano, v); return t }
	cases := []struct {
		q string
		a []any
	}{
		{"SELECT id, c_int2 FROM drv.types WHERE c_int2 = $1", []any{int16(-32768)}},
		{"SELECT id, c_int4 FROM drv.types WHERE c_int4 = $1", []any{int32(42)}},
		{"SELECT id, c_int8 FROM drv.types WHERE c_int8 = $1", []any{int64(math.MaxInt64)}},
		{"SELECT id, c_numeric FROM drv.types WHERE c_numeric = $1", []any{"1234.5"}},
		{"SELECT id, c_float4 FROM drv.types WHERE c_float4 = $1", []any{float32(-0.25)}},
		{"SELECT id, c_float8 FROM drv.types WHERE c_float8 = $1", []any{3.141592653589793}},
		{"SELECT id, c_text FROM drv.types WHERE c_text = $1", []any{"🚀 emoji 🎉 漢字テスト 한국어 العربية é"}},
		{"SELECT id, c_varchar FROM drv.types WHERE c_varchar = $1", []any{"quote's"}},
		{"SELECT id, c_char FROM drv.types WHERE c_char = $1", []any{"ab"}},
		{"SELECT id, c_bool FROM drv.types WHERE c_bool = $1 ORDER BY id", []any{false}},
		{"SELECT id, c_date FROM drv.types WHERE c_date = $1", []any{ts("2024-02-29T00:00:00Z")}},
		{"SELECT id, c_ts FROM drv.types WHERE c_ts = $1", []any{ts("2000-02-29T23:59:59.999999Z")}},
		{"SELECT id, c_tstz FROM drv.types WHERE c_tstz = $1", []any{ts("2024-02-29T20:00:00Z")}},
		{"SELECT id, c_interval FROM drv.types WHERE c_interval = $1::interval", []any{"1 day 02:03:04"}},
		{"SELECT id, c_uuid FROM drv.types WHERE c_uuid = $1::uuid", []any{"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}},
		{"SELECT id, c_json FROM drv.types WHERE c_json->>'k' = $1", []any{"v"}},
		{"SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> $1::jsonb ORDER BY id", []any{`{"a": 2}`}},
		{"SELECT id, c_bytea FROM drv.types WHERE c_bytea = $1", []any{[]byte{0xde, 0xad, 0xbe, 0xef}}},
		{"SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = $1", []any{[]int32{1, 2, 3}}},
		{"SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = $1", []any{[]string{"with space", "with,comma", `with"quote`}}},
		{"SELECT id, c_inet FROM drv.types WHERE c_inet = $1::inet", []any{"2001:db8::1/64"}},
		{"SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM $1", []any{nil}},
		{"SELECT id FROM drv.types WHERE id BETWEEN $1 AND $2 AND c_text <> $3 ORDER BY id", []any{2, 5, "x"}},
	}
	for _, c := range cases {
		o.result(s.query(c.q, c.a...))
	}

	o.op("04 same_statement_x8")
	for i := 0; i < 8; i++ {
		o.result(s.query("SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = $1", 4))
	}

	o.op("05 explicit_transaction")
	if _, err := s.exec("BEGIN"); err != nil {
		o.fatal("begin", err)
	}
	o.result(s.query(allTypes+" WHERE id = $1", 1))
	o.result(s.query("SELECT count(*) FROM drv.big"))
	tag, err := s.exec("COMMIT")
	o.line("commit: %v %s", err, tag)

	o.op("06 read_your_writes")
	rq := "SELECT v FROM drv.rw WHERE k = $1"
	r0a, err := scalar(s.query(rq, label))
	if err != nil {
		o.fatal("ryw r0a", err)
	}
	r0b, _ := scalar(s.query(rq, label))
	u, err := scalar(s.query("UPDATE drv.rw SET v = v + 1 WHERE k = $1 RETURNING v", label))
	if err != nil {
		o.fatal("ryw update", err)
	}
	r1, _ := scalar(s.query(rq, label))
	o.line("r0a==r0b %v; update-r0a=%d; r1==update %v", r0a == r0b, toInt(u)-toInt(r0a), r1 == u)

	o.op("07 read_your_writes_txn")
	s.exec("BEGIN")
	s.exec("UPDATE drv.rw SET v = v + 10 WHERE k = $1", label)
	s.exec("COMMIT")
	r2, _ := scalar(s.query(rq, label))
	o.line("after txn: r2-r1=%d", toInt(r2)-toInt(r1))

	o.op("08 now_bypass")
	n1, err1 := scalar(s.query("SELECT id, now() FROM drv.types WHERE id = 1"))
	time.Sleep(20 * time.Millisecond)
	n2, err2 := scalar(s.query("SELECT id, now() FROM drv.types WHERE id = 1"))
	o.line("errs=%v,%v distinct=%v", err1, err2, n1 != n2)

	o.op("09 now_param_bypass")
	// Client-side interpolation (simple_protocol) turns this into 'now'::timestamptz.
	p1, err1 := scalar(s.query("SELECT id, $1::timestamptz FROM drv.types WHERE id = 1", "now"))
	time.Sleep(20 * time.Millisecond)
	p2, err2 := scalar(s.query("SELECT id, $1::timestamptz FROM drv.types WHERE id = 1", "now"))
	o.line("errs=%v,%v distinct=%v", err1, err2, p1 != p2)

	o.op("10 empty_result")
	o.result(s.query(allTypes+" WHERE id = $1", -1))
	o.result(s.query("SELECT id, c_text FROM drv.types WHERE id < 0"))

	o.op("11 multi_row_10k")
	o.digest(s.query("SELECT * FROM drv.big ORDER BY id"))

	o.op("12 over_cache_limit")
	o.digest(s.query("SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id"))

	o.op("13 error_missing_table")
	o.result(s.query("SELECT * FROM drv.no_such_table"))

	o.op("14 error_runtime_div_zero")
	o.result(s.query("SELECT id / 0 FROM drv.types WHERE id = 1"))

	o.op("15 usable_after_error")
	o.result(s.query("SELECT id FROM drv.types WHERE id = $1", 1))

	o.op("16 error_in_transaction")
	s.exec("BEGIN")
	o.result(s.query("SELECT * FROM drv.no_such_table"))
	o.result(s.query("SELECT 1"))
	_, err = s.exec("ROLLBACK")
	o.line("rollback err=%v", err)
	o.result(s.query("SELECT id FROM drv.types WHERE id = $1", 2))

	o.op("17 cursor_stream")
	// Neither pgx nor lib/pq has a portal-level fetch size; use a SQL cursor.
	s.exec("BEGIN")
	s.exec("DECLARE c NO SCROLL CURSOR FOR SELECT id, n, label FROM drv.big ORDER BY id")
	h := sha256.New()
	total, batches := 0, 0
	for {
		r, err := s.query("FETCH 1000 FROM c")
		if err != nil {
			o.line("%s", errLine(err))
			break
		}
		if len(r.rows) == 0 {
			break
		}
		batches++
		total += len(r.rows)
		for _, row := range r.rows {
			h.Write([]byte(strings.Join(row, "|") + "\n"))
		}
	}
	s.exec("CLOSE c")
	s.exec("COMMIT")
	o.line("rows=%d batches=%d sha=%x", total, batches, h.Sum(nil))

	o.op("18 aggregates")
	o.result(s.query(`SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),
		string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id) FROM drv.types GROUP BY c_bool ORDER BY c_bool`))

	o.op("19 json_ops")
	o.result(s.query(`SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id`))

	o.op("20 session_settings")
	s.exec("SET TimeZone = 'Asia/Tokyo'")
	o.result(s.query("SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id"))
	s.exec("SET bytea_output = 'escape'")
	o.result(s.query("SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id"))
	s.exec("RESET bytea_output")
	s.exec("RESET TimeZone")
	o.result(s.query("SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id"))
}

func main() {
	mode := os.Getenv("T_MODE")
	label := os.Getenv("T_LABEL")
	if label == "" {
		label = mode
	}
	o := &out{}
	var s session
	switch {
	case strings.HasPrefix(mode, "pgx-"):
		cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=%s",
			os.Getenv("T_HOST"), os.Getenv("T_PORT"), os.Getenv("T_USER"), os.Getenv("T_DB"), os.Getenv("T_SSL")))
		if err != nil {
			o.fatal("config", err)
		}
		cfg.Password = os.Getenv("T_PASS")
		modes := map[string]pgx.QueryExecMode{
			"cache_statement": pgx.QueryExecModeCacheStatement, "cache_describe": pgx.QueryExecModeCacheDescribe,
			"describe_exec": pgx.QueryExecModeDescribeExec, "exec": pgx.QueryExecModeExec,
			"simple_protocol": pgx.QueryExecModeSimpleProtocol,
		}
		m, ok := modes[strings.TrimPrefix(mode, "pgx-")]
		if !ok {
			o.fatal("mode", fmt.Errorf("unknown %q", mode))
		}
		cfg.DefaultQueryExecMode = m
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			o.fatal("connect", err)
		}
		s = &pgxSess{c: c}
	case mode == "pq" || mode == "pq-binary_parameters":
		dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
			os.Getenv("T_HOST"), os.Getenv("T_PORT"), os.Getenv("T_USER"), os.Getenv("T_PASS"), os.Getenv("T_DB"), os.Getenv("T_SSL"))
		if mode == "pq-binary_parameters" {
			dsn += " binary_parameters=yes"
		}
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			o.fatal("open", err)
		}
		c, err := db.Conn(ctx)
		if err != nil {
			o.fatal("connect", err)
		}
		s = &pqSess{db: db, c: c}
	default:
		o.fatal("mode", fmt.Errorf("unknown T_MODE %q", mode))
	}
	defer s.close()
	run(s, o, label)
	fmt.Print(o.b.String())
}

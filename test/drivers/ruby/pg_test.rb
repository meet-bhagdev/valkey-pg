# Driver-matrix program for the Ruby pg gem (libpq). See go/main.go for the
# reference operations.
#
# T_MODE: ruby-pg-exec      conn.exec with values inlined via escape_literal (simple protocol)
#         ruby-pg-params    conn.exec_params (unnamed statement, extended protocol)
#         ruby-pg-prepared  conn.prepare once per SQL text + exec_prepared (named statements)
# Values are printed as libpq returns them (raw text), so the transcript is the
# wire bytes. Op 17 streams in libpq chunked-rows mode (1000 rows per result),
# outside a transaction, so run 2 replays the cached result through the stream.
require "pg"
require "digest"
require "json"

E = %w[HOST PORT SSL USER PASS DB LABEL MODE].to_h { |k| [k, ENV["T_" + k].to_s] }
MODE = E["MODE"]
LABEL = E["LABEL"].empty? ? MODE : E["LABEL"]
ALL = "SELECT * FROM drv.types"
BYTEA = { value: "\xDE\xAD\xBE\xEF".b, format: 1 } # binary-format parameter

class Sess
  attr_reader :c

  def initialize
    @c = PG.connect(host: E["HOST"], port: E["PORT"], user: E["USER"], password: E["PASS"],
                    dbname: E["DB"], sslmode: E["SSL"])
    @stmts = {}
  end

  def inline(sql, params)
    sql.gsub(/\$(\d+)/) do
      v = params[$1.to_i - 1]
      v = v[:value].unpack1("H*").then { |h| "\\x#{h}" } if v.is_a?(Hash)
      v.nil? ? "NULL" : @c.escape_literal(v.to_s)
    end
  end

  def run(sql, params = [])
    case MODE
    when "ruby-pg-exec" then @c.exec(inline(sql, params))
    when "ruby-pg-params" then @c.exec_params(sql, params)
    when "ruby-pg-prepared"
      name = @stmts[sql] ||= "rb#{@stmts.size}".tap { |n| @c.prepare(n, sql) }
      @c.exec_prepared(name, params)
    else raise "unknown T_MODE #{MODE}"
    end
  end

  # Transaction control and SET always go through conn.exec, as apps do.
  def exec(sql) = @c.exec(sql).cmd_status

  def cols(r)
    (0...r.nfields).map do |i|
      "#{r.fname(i)}:oid=#{r.ftype(i)}:tbl=#{r.ftable(i)}:att=#{r.ftablecol(i)}:size=#{r.fsize(i)}:mod=#{r.fmod(i)}:fmt=#{r.fformat(i)}"
    end
  end

  def rows(r) = r.values.map { |row| row.map { |v| v.nil? ? "NULL" : v.inspect } }

  def errline(e)
    r = e.respond_to?(:result) ? e.result : nil
    return "ERR other: #{e.class}: #{e.message.lines.first&.strip}" unless r
    f = ->(k) { r.error_field(k).inspect }
    "ERR sev=#{f[PG::PG_DIAG_SEVERITY]} code=#{f[PG::PG_DIAG_SQLSTATE]} msg=#{f[PG::PG_DIAG_MESSAGE_PRIMARY]} " \
      "detail=#{f[PG::PG_DIAG_MESSAGE_DETAIL]} hint=#{f[PG::PG_DIAG_MESSAGE_HINT]} pos=#{f[PG::PG_DIAG_STATEMENT_POSITION]}"
  end

  def stream(sql, n)
    case MODE
    when "ruby-pg-exec" then @c.send_query(sql)
    when "ruby-pg-params" then @c.send_query_params(sql, [])
    else
      name = @stmts[sql] ||= "rb#{@stmts.size}".tap { |nm| @c.prepare(nm, sql) }
      @c.send_query_prepared(name, [])
    end
    @c.set_chunked_rows_mode(n)
    h = Digest::SHA256.new
    total = batches = 0
    while (r = @c.get_result)
      r.check
      next if r.ntuples.zero?
      batches += 1
      total += r.ntuples
      rows(r).each { |row| h << row.join("|") + "\n" }
    end
    "rows=#{total} batches=#{batches} sha=#{h.hexdigest}"
  end
end

class Out
  def initialize = @lines = []
  def op(n) = @lines << "## #{n}"
  def line(s) = @lines << s
  def dump = $stdout.write(@lines.map { |l| l + "\n" }.join)

  def fatal(where, e)
    dump
    puts "FATAL #{where}: #{e.class}: #{e.message.lines.first&.strip}"
    exit 1
  end

  def result(s)
    r = yield
    line("cols: " + s.cols(r).join(" | "))
    s.rows(r).each { |row| line("row: " + row.join(" | ")) }
    line("rows=#{r.ntuples} tag=#{r.cmd_status.inspect}")
  rescue PG::Error => e
    line(s.errline(e))
  end

  def digest(s)
    r = yield
    rs = s.rows(r)
    line("cols: " + s.cols(r).join(" | "))
    unless rs.empty?
      line("first: " + rs.first.join(" | "))
      line("last: " + rs.last.join(" | "))
    end
    line("rows=#{rs.size} tag=#{r.cmd_status.inspect} sha=#{Digest::SHA256.hexdigest(rs.map { |x| x.join("|") + "\n" }.join)}")
  rescue PG::Error => e
    line(s.errline(e))
  end
end

def scalar(r)
  raise "expected one row, got #{r.ntuples}" unless r.ntuples == 1
  r.getvalue(0, r.nfields - 1)
end

def try_scalar(s, sql, params = [])
  [scalar(s.run(sql, params)), nil]
rescue PG::Error => e
  [nil, s.errline(e)]
end

PARAM_CASES = [
  ["SELECT id, c_int2 FROM drv.types WHERE c_int2 = $1", [-32768]],
  ["SELECT id, c_int4 FROM drv.types WHERE c_int4 = $1", [42]],
  ["SELECT id, c_int8 FROM drv.types WHERE c_int8 = $1", [9223372036854775807]],
  ["SELECT id, c_numeric FROM drv.types WHERE c_numeric = $1", ["1234.5"]],
  ["SELECT id, c_float4 FROM drv.types WHERE c_float4 = $1", [-0.25]],
  ["SELECT id, c_float8 FROM drv.types WHERE c_float8 = $1", ["3.141592653589793"]],
  ["SELECT id, c_text FROM drv.types WHERE c_text = $1", ["🚀 emoji 🎉 漢字テスト 한국어 العربية é"]],
  ["SELECT id, c_varchar FROM drv.types WHERE c_varchar = $1", ["quote's"]],
  ["SELECT id, c_char FROM drv.types WHERE c_char = $1", ["ab"]],
  ["SELECT id, c_bool FROM drv.types WHERE c_bool = $1 ORDER BY id", [false]],
  ["SELECT id, c_date FROM drv.types WHERE c_date = $1", ["2024-02-29"]],
  ["SELECT id, c_ts FROM drv.types WHERE c_ts = $1", ["2000-02-29 23:59:59.999999"]],
  ["SELECT id, c_tstz FROM drv.types WHERE c_tstz = $1", ["2024-02-29 20:00:00+00"]],
  ["SELECT id, c_interval FROM drv.types WHERE c_interval = $1::interval", ["1 day 02:03:04"]],
  ["SELECT id, c_uuid FROM drv.types WHERE c_uuid = $1::uuid", ["a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"]],
  ["SELECT id, c_json FROM drv.types WHERE c_json->>'k' = $1", ["v"]],
  ["SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> $1::jsonb ORDER BY id", ['{"a": 2}']],
  ["SELECT id, c_bytea FROM drv.types WHERE c_bytea = $1", [BYTEA]],
  ["SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = $1", ["{1,2,3}"]],
  ["SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = $1", ['{"with space","with,comma","with\"quote"}']],
  ["SELECT id, c_inet FROM drv.types WHERE c_inet = $1::inet", ["2001:db8::1/64"]],
  ["SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM $1", [nil]],
  ["SELECT id FROM drv.types WHERE id BETWEEN $1 AND $2 AND c_text <> $3 ORDER BY id", [2, 5, "x"]]
].freeze

o = Out.new
begin
  s = Sess.new
rescue PG::Error => e
  o.fatal("connect", e)
end

begin
  o.op("01 select_all_types_no_params")
  o.result(s) { s.run(ALL + " ORDER BY id") }

  o.op("02 param_by_id")
  (1..6).each { |id| o.result(s) { s.run(ALL + " WHERE id = $1", [id]) } }

  o.op("03 param_each_type")
  PARAM_CASES.each { |sql, ps| o.result(s) { s.run(sql, ps) } }

  o.op("04 same_statement_x8")
  8.times { o.result(s) { s.run("SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = $1", [4]) } }

  o.op("05 explicit_transaction")
  s.exec("BEGIN")
  o.result(s) { s.run(ALL + " WHERE id = $1", [1]) }
  o.result(s) { s.run("SELECT count(*) FROM drv.big") }
  o.line("commit: #{s.exec("COMMIT")}")

  o.op("06 read_your_writes")
  rq = "SELECT v FROM drv.rw WHERE k = $1"
  r0a = scalar(s.run(rq, [LABEL]))
  r0b = scalar(s.run(rq, [LABEL]))
  u = scalar(s.run("UPDATE drv.rw SET v = v + 1 WHERE k = $1 RETURNING v", [LABEL]))
  r1 = scalar(s.run(rq, [LABEL]))
  o.line("r0a==r0b #{r0a == r0b}; update-r0a=#{u.to_i - r0a.to_i}; r1==update #{r1 == u}")

  o.op("07 read_your_writes_txn")
  s.exec("BEGIN")
  s.run("UPDATE drv.rw SET v = v + 10 WHERE k = $1", [LABEL])
  s.exec("COMMIT")
  r2, err = try_scalar(s, rq, [LABEL])
  o.line("after txn: r2-r1=#{err || (r2.to_i - r1.to_i)}")

  o.op("08 now_bypass")
  n1, e1 = try_scalar(s, "SELECT id, now() FROM drv.types WHERE id = 1")
  sleep 0.02
  n2, e2 = try_scalar(s, "SELECT id, now() FROM drv.types WHERE id = 1")
  o.line(e1 || e2 || "distinct=#{n1 != n2}")

  o.op("09 now_param_bypass")
  p1, e1 = try_scalar(s, "SELECT id, $1::timestamptz FROM drv.types WHERE id = 1", ["now"])
  sleep 0.02
  p2, e2 = try_scalar(s, "SELECT id, $1::timestamptz FROM drv.types WHERE id = 1", ["now"])
  o.line(e1 || e2 || "distinct=#{p1 != p2}")

  o.op("10 empty_result")
  o.result(s) { s.run(ALL + " WHERE id = $1", [-1]) }
  o.result(s) { s.run("SELECT id, c_text FROM drv.types WHERE id < 0") }

  o.op("11 multi_row_10k")
  o.digest(s) { s.run("SELECT * FROM drv.big ORDER BY id") }

  o.op("12 over_cache_limit")
  o.digest(s) { s.run("SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id") }

  o.op("13 error_missing_table")
  o.result(s) { s.run("SELECT * FROM drv.no_such_table") }

  o.op("14 error_runtime_div_zero")
  o.result(s) { s.run("SELECT id / 0 FROM drv.types WHERE id = 1") }

  o.op("15 usable_after_error")
  o.result(s) { s.run("SELECT id FROM drv.types WHERE id = $1", [1]) }

  o.op("16 error_in_transaction")
  s.exec("BEGIN")
  o.result(s) { s.run("SELECT * FROM drv.no_such_table") }
  o.result(s) { s.run("SELECT 1") }
  o.line("rollback: #{s.exec("ROLLBACK")}")
  o.result(s) { s.run("SELECT id FROM drv.types WHERE id = $1", [2]) }

  o.op("17 cursor_stream")
  begin
    o.line(s.stream("SELECT id, n, label FROM drv.big ORDER BY id", 1000))
  rescue PG::Error => e
    o.line(s.errline(e))
  end

  o.op("18 aggregates")
  o.result(s) do
    s.run("SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),\n\t\t" \
          "string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id) FROM drv.types GROUP BY c_bool ORDER BY c_bool")
  end

  o.op("19 json_ops")
  o.result(s) { s.run(%q(SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id)) }

  o.op("20 session_settings")
  s.exec("SET TimeZone = 'Asia/Tokyo'")
  o.result(s) { s.run("SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id") }
  s.exec("SET bytea_output = 'escape'")
  o.result(s) { s.run("SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id") }
  s.exec("RESET bytea_output")
  s.exec("RESET TimeZone")
  o.result(s) { s.run("SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id") }
rescue StandardError => e
  o.fatal("run", e)
end
o.dump
s.c.close

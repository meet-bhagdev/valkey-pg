// Driver-matrix program for pgjdbc. Runs the standard operations (see
// ../go/main.go) on one connection and prints a canonical transcript.
//
// Env: T_HOST T_PORT T_SSL(disable|require) T_USER T_PASS T_DB T_LABEL T_MODE
// T_MODE: jdbc-default | jdbc-prepareThreshold1 | jdbc-simple | jdbc-extendedCacheEverything
import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.sql.*;
import java.time.LocalDate;
import java.time.LocalDateTime;
import java.time.OffsetDateTime;
import java.util.*;
import org.postgresql.util.PGobject;
import org.postgresql.util.PSQLException;
import org.postgresql.util.ServerErrorMessage;

public class DriverTest {
    static final StringBuilder out = new StringBuilder();
    static Connection c;

    static void op(String n) { out.append("## ").append(n).append('\n'); }
    static void line(String s) { out.append(s).append('\n'); }

    static class Res {
        List<String> cols = new ArrayList<>();
        List<List<String>> rows = new ArrayList<>();
    }

    static String hex(byte[] b) {
        StringBuilder s = new StringBuilder();
        for (byte x : b) s.append(String.format("%02x", x));
        return s.toString();
    }

    static String sha(List<List<String>> rows) throws Exception {
        MessageDigest md = MessageDigest.getInstance("SHA-256");
        for (List<String> r : rows) md.update((String.join("|", r) + "\n").getBytes(StandardCharsets.UTF_8));
        return hex(md.digest());
    }

    static String q(String s) { return s == null ? "null" : "\"" + s.replace("\\", "\\\\").replace("\"", "\\\"").replace("\n", "\\n").replace("\t", "\\t") + "\""; }

    static String fv(ResultSet rs, int i) throws SQLException {
        Object o = rs.getObject(i);
        if (o == null) return "NULL";
        String v;
        if (o instanceof byte[] b) v = hex(b);
        else if (o instanceof java.sql.Array a) v = a.getBaseTypeName() + ":" + Arrays.deepToString((Object[]) a.getArray());
        else if (o instanceof PGobject p) v = p.getType() + ":" + p.getValue();
        else v = o.toString();
        // pgjdbc's getString on a binary-format bytea is byte[].toString(), an identity hash.
        if (o instanceof byte[]) return "byte[]:" + v;
        return o.getClass().getSimpleName() + ":" + v + " str=" + q(rs.getString(i));
    }

    static void bind(PreparedStatement ps, Object... args) throws SQLException {
        for (int i = 0; i < args.length; i++) {
            Object a = args[i];
            if (a == null) ps.setNull(i + 1, Types.VARCHAR);
            else if (a instanceof Short s) ps.setShort(i + 1, s);
            else if (a instanceof Integer n) ps.setInt(i + 1, n);
            else if (a instanceof Long n) ps.setLong(i + 1, n);
            else if (a instanceof Float f) ps.setFloat(i + 1, f);
            else if (a instanceof Double d) ps.setDouble(i + 1, d);
            else if (a instanceof BigDecimal d) ps.setBigDecimal(i + 1, d);
            else if (a instanceof Boolean b) ps.setBoolean(i + 1, b);
            else if (a instanceof String s) ps.setString(i + 1, s);
            else if (a instanceof byte[] b) ps.setBytes(i + 1, b);
            else if (a instanceof Integer[] arr) ps.setArray(i + 1, c.createArrayOf("int4", arr));
            else if (a instanceof String[] arr) ps.setArray(i + 1, c.createArrayOf("text", arr));
            else ps.setObject(i + 1, a);
        }
    }

    static Res read(ResultSet rs) throws SQLException {
        Res r = new Res();
        ResultSetMetaData md = rs.getMetaData();
        for (int i = 1; i <= md.getColumnCount(); i++)
            r.cols.add(md.getColumnLabel(i) + ":" + md.getColumnTypeName(i) + ":" + md.getColumnType(i) + ":p=" + md.getPrecision(i) + ":s=" + md.getScale(i));
        while (rs.next()) {
            List<String> row = new ArrayList<>();
            for (int i = 1; i <= md.getColumnCount(); i++) row.add(fv(rs, i));
            r.rows.add(row);
        }
        return r;
    }

    // query: a Statement when there are no parameters, else a PreparedStatement.
    static Res query(String sql, Object... args) throws SQLException {
        if (args.length == 0) {
            try (Statement st = c.createStatement(); ResultSet rs = st.executeQuery(sql)) { return read(rs); }
        }
        try (PreparedStatement ps = c.prepareStatement(sql)) {
            bind(ps, args);
            try (ResultSet rs = ps.executeQuery()) { return read(rs); }
        }
    }

    static String exec(String sql, Object... args) throws SQLException {
        try (PreparedStatement ps = c.prepareStatement(sql)) {
            bind(ps, args);
            ps.execute();
            return "count=" + ps.getUpdateCount();
        }
    }

    static String err(SQLException e) {
        StringBuilder s = new StringBuilder("ERR state=" + e.getSQLState());
        if (e instanceof PSQLException pe && pe.getServerErrorMessage() != null) {
            ServerErrorMessage m = pe.getServerErrorMessage();
            s.append(" sev=").append(m.getSeverity()).append(" msg=").append(q(m.getMessage()))
             .append(" detail=").append(q(m.getDetail())).append(" hint=").append(q(m.getHint()))
             .append(" pos=").append(m.getPosition()).append(" routine=").append(m.getRoutine());
        } else s.append(" msg=").append(q(e.getMessage()));
        return s.toString();
    }

    interface Q { Res run() throws SQLException; }

    static void result(Q f) {
        try {
            Res r = f.run();
            line("cols: " + String.join(" | ", r.cols));
            for (List<String> row : r.rows) line("row: " + String.join(" | ", row));
            line("rows=" + r.rows.size());
        } catch (SQLException e) { line(err(e)); }
    }

    static void digest(Q f) throws Exception {
        try {
            Res r = f.run();
            line("cols: " + String.join(" | ", r.cols));
            if (!r.rows.isEmpty()) {
                line("first: " + String.join(" | ", r.rows.get(0)));
                line("last: " + String.join(" | ", r.rows.get(r.rows.size() - 1)));
            }
            line("rows=" + r.rows.size() + " sha=" + sha(r.rows));
        } catch (SQLException e) { line(err(e)); }
    }

    static String scalar(Res r) {
        if (r.rows.size() != 1) throw new IllegalStateException("expected one row, got " + r.rows.size());
        List<String> row = r.rows.get(0);
        return row.get(row.size() - 1);
    }

    static long num(String v) { // "Long:5 str=\"5\"" -> 5
        return Long.parseLong(v.substring(v.indexOf(':') + 1, v.indexOf(' ')));
    }

    static void run(String label) throws Exception {
        final String allTypes = "SELECT * FROM drv.types";

        op("01 select_all_types_no_params");
        result(() -> query(allTypes + " ORDER BY id"));

        op("02 param_by_id");
        for (int id = 1; id <= 6; id++) { final int x = id; result(() -> query(allTypes + " WHERE id = ?", x)); }

        op("03 param_each_type");
        Object[][] cases = {
            {"SELECT id, c_int2 FROM drv.types WHERE c_int2 = ?", (short) -32768},
            {"SELECT id, c_int4 FROM drv.types WHERE c_int4 = ?", 42},
            {"SELECT id, c_int8 FROM drv.types WHERE c_int8 = ?", Long.MAX_VALUE},
            {"SELECT id, c_numeric FROM drv.types WHERE c_numeric = ?", new BigDecimal("1234.5")},
            {"SELECT id, c_float4 FROM drv.types WHERE c_float4 = ?", -0.25f},
            {"SELECT id, c_float8 FROM drv.types WHERE c_float8 = ?", 3.141592653589793},
            {"SELECT id, c_text FROM drv.types WHERE c_text = ?", "🚀 emoji 🎉 漢字テスト 한국어 العربية é"},
            {"SELECT id, c_varchar FROM drv.types WHERE c_varchar = ?", "quote's"},
            {"SELECT id, c_char FROM drv.types WHERE c_char = ?", "ab"},
            {"SELECT id, c_bool FROM drv.types WHERE c_bool = ? ORDER BY id", false},
            {"SELECT id, c_date FROM drv.types WHERE c_date = ?", LocalDate.of(2024, 2, 29)},
            {"SELECT id, c_ts FROM drv.types WHERE c_ts = ?", LocalDateTime.parse("2000-02-29T23:59:59.999999")},
            {"SELECT id, c_tstz FROM drv.types WHERE c_tstz = ?", OffsetDateTime.parse("2024-02-29T20:00:00Z")},
            {"SELECT id, c_interval FROM drv.types WHERE c_interval = ?::interval", "1 day 02:03:04"},
            {"SELECT id, c_uuid FROM drv.types WHERE c_uuid = ?::uuid", UUID.fromString("a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11")},
            {"SELECT id, c_json FROM drv.types WHERE c_json->>'k' = ?", "v"},
            {"SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> ?::jsonb ORDER BY id", "{\"a\": 2}"},
            {"SELECT id, c_bytea FROM drv.types WHERE c_bytea = ?", new byte[] {(byte) 0xde, (byte) 0xad, (byte) 0xbe, (byte) 0xef}},
            {"SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = ?", new Integer[] {1, 2, 3}},
            {"SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = ?", new String[] {"with space", "with,comma", "with\"quote"}},
            {"SELECT id, c_inet FROM drv.types WHERE c_inet = ?::inet", "2001:db8::1/64"},
            {"SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM ?", null},
            {"SELECT id FROM drv.types WHERE id BETWEEN ? AND ? AND c_text <> ? ORDER BY id", 2, 5, "x"},
        };
        for (Object[] cs : cases) {
            Object[] a = Arrays.copyOfRange(cs, 1, cs.length);
            result(() -> query((String) cs[0], a));
        }

        op("04 same_statement_x8");
        // One PreparedStatement reused: prepareThreshold switches it to a named S_n statement.
        try (PreparedStatement ps = c.prepareStatement("SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = ?")) {
            for (int i = 0; i < 8; i++) {
                ps.setInt(1, 4);
                result(() -> { try (ResultSet rs = ps.executeQuery()) { return read(rs); } });
            }
        }

        op("05 explicit_transaction");
        c.setAutoCommit(false);
        result(() -> query(allTypes + " WHERE id = ?", 1));
        result(() -> query("SELECT count(*) FROM drv.big"));
        c.commit();
        c.setAutoCommit(true);
        line("commit ok");

        op("06 read_your_writes");
        String rq = "SELECT v FROM drv.rw WHERE k = ?";
        String r0a = scalar(query(rq, label));
        String r0b = scalar(query(rq, label));
        String u = scalar(query("UPDATE drv.rw SET v = v + 1 WHERE k = ? RETURNING v", label));
        String r1 = scalar(query(rq, label));
        line("r0a==r0b " + r0a.equals(r0b) + "; update-r0a=" + (num(u) - num(r0a)) + "; r1==update " + r1.equals(u));

        op("07 read_your_writes_txn");
        c.setAutoCommit(false);
        exec("UPDATE drv.rw SET v = v + 10 WHERE k = ?", label);
        c.commit();
        c.setAutoCommit(true);
        String r2 = scalar(query(rq, label));
        line("after txn: r2-r1=" + (num(r2) - num(r1)));

        op("08 now_bypass");
        String n1 = scalar(query("SELECT id, now() FROM drv.types WHERE id = 1"));
        Thread.sleep(20);
        String n2 = scalar(query("SELECT id, now() FROM drv.types WHERE id = 1"));
        line("distinct=" + !n1.equals(n2));

        op("09 now_param_bypass");
        String p1 = scalar(query("SELECT id, ?::timestamptz FROM drv.types WHERE id = 1", "now"));
        Thread.sleep(20);
        String p2 = scalar(query("SELECT id, ?::timestamptz FROM drv.types WHERE id = 1", "now"));
        line("distinct=" + !p1.equals(p2));

        op("10 empty_result");
        result(() -> query(allTypes + " WHERE id = ?", -1));
        result(() -> query("SELECT id, c_text FROM drv.types WHERE id < 0"));

        op("11 multi_row_10k");
        digest(() -> query("SELECT * FROM drv.big ORDER BY id"));

        op("12 over_cache_limit");
        digest(() -> query("SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id"));

        op("13 error_missing_table");
        result(() -> query("SELECT * FROM drv.no_such_table"));

        op("14 error_runtime_div_zero");
        result(() -> query("SELECT id / 0 FROM drv.types WHERE id = 1"));

        op("15 usable_after_error");
        result(() -> query("SELECT id FROM drv.types WHERE id = ?", 1));

        op("16 error_in_transaction");
        c.setAutoCommit(false);
        result(() -> query("SELECT * FROM drv.no_such_table"));
        result(() -> query("SELECT 1"));
        c.rollback();
        c.setAutoCommit(true);
        line("rollback ok");
        result(() -> query("SELECT id FROM drv.types WHERE id = ?", 2));

        op("17 cursor_stream");
        // pgjdbc streams with a portal (Execute with a row limit) only outside autocommit.
        c.setAutoCommit(false);
        List<List<String>> rows = new ArrayList<>();
        try (PreparedStatement ps = c.prepareStatement("SELECT id, n, label FROM drv.big ORDER BY id")) {
            ps.setFetchSize(1000);
            try (ResultSet rs = ps.executeQuery()) {
                while (rs.next()) rows.add(List.of(fv(rs, 1), fv(rs, 2), fv(rs, 3)));
            }
        } catch (SQLException e) { line(err(e)); }
        c.commit();
        c.setAutoCommit(true);
        line("rows=" + rows.size() + " sha=" + sha(rows));

        op("18 aggregates");
        result(() -> query("SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),\n"
            + "\t\tstring_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id) FROM drv.types GROUP BY c_bool ORDER BY c_bool"));

        op("19 json_ops");
        result(() -> query("SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{\"a\": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id"));

        op("20 session_settings");
        try (Statement st = c.createStatement()) { st.execute("SET TimeZone = 'Asia/Tokyo'"); }
        result(() -> query("SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id"));
        try (Statement st = c.createStatement()) { st.execute("SET bytea_output = 'escape'"); }
        result(() -> query("SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id"));
        try (Statement st = c.createStatement()) { st.execute("RESET bytea_output"); st.execute("RESET TimeZone"); }
        result(() -> query("SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id"));
    }

    public static void main(String[] argv) {
        String mode = System.getenv("T_MODE");
        String label = Optional.ofNullable(System.getenv("T_LABEL")).orElse(mode);
        try {
            Properties p = new Properties();
            p.setProperty("user", System.getenv("T_USER"));
            p.setProperty("password", System.getenv("T_PASS"));
            p.setProperty("sslmode", System.getenv("T_SSL"));
            if (!"disable".equals(System.getenv("T_SSL"))) p.setProperty("sslfactory", "org.postgresql.ssl.NonValidatingFactory");
            switch (mode) {
                case "jdbc-default" -> {}
                case "jdbc-prepareThreshold1" -> p.setProperty("prepareThreshold", "1");
                case "jdbc-simple" -> p.setProperty("preferQueryMode", "simple");
                case "jdbc-extendedCacheEverything" -> p.setProperty("preferQueryMode", "extendedCacheEverything");
                default -> throw new IllegalArgumentException("unknown T_MODE " + mode);
            }
            if (System.getenv("T_JDBC_LOG") != null) { p.setProperty("loggerLevel", "TRACE"); p.setProperty("loggerFile", System.getenv("T_JDBC_LOG")); }
            String url = "jdbc:postgresql://" + System.getenv("T_HOST") + ":" + System.getenv("T_PORT") + "/" + System.getenv("T_DB");
            c = DriverManager.getConnection(url, p);
            run(label);
            c.close();
            System.out.print(out);
        } catch (Exception e) {
            System.out.print(out);
            System.out.println("FATAL " + e);
            System.exit(1);
        }
    }
}

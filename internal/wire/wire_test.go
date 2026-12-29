package wire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"runtime"
	"testing"
)

// ---------- encoders the package doesn't provide (client side) ----------

func be16(v int16) []byte { return binary.BigEndian.AppendUint16(nil, uint16(v)) }
func be32(v int32) []byte { return binary.BigEndian.AppendUint32(nil, uint32(v)) }

// bindParams encodes the parameter section of a Bind (format codes + values).
func bindParams(fmts []int16, params [][]byte) []byte {
	b := be16(int16(len(fmts)))
	for _, f := range fmts {
		b = append(b, be16(f)...)
	}
	b = append(b, be16(int16(len(params)))...)
	for _, p := range params {
		if p == nil {
			b = append(b, be32(-1)...)
			continue
		}
		b = append(b, be32(int32(len(p)))...)
		b = append(b, p...)
	}
	return b
}

func resultFmts(fmts []int16) []byte {
	b := be16(int16(len(fmts)))
	for _, f := range fmts {
		b = append(b, be16(f)...)
	}
	return b
}

func encodeBind(portal, stmt string, fmts []int16, params [][]byte, res []int16) []byte {
	b := append([]byte(portal), 0)
	b = append(b, stmt...)
	b = append(b, 0)
	b = append(b, bindParams(fmts, params)...)
	return append(b, resultFmts(res)...)
}

func encodeDescribe(kind byte, name string) []byte {
	return append(append([]byte{kind}, name...), 0)
}

func encodeExecute(portal string, max int32) []byte {
	return append(append([]byte(portal), 0), be32(max)...)
}

func dataRow(cols ...[]byte) []byte {
	b := be16(int16(len(cols)))
	for _, c := range cols {
		if c == nil {
			b = append(b, be32(-1)...)
			continue
		}
		b = append(b, be32(int32(len(c)))...)
		b = append(b, c...)
	}
	return b
}

// ---------- Parse ----------

func TestParseRoundTrip(t *testing.T) {
	oids := append(be16(2), append(be32(23), be32(25)...)...)
	cases := []Parse{
		{Name: "s1", SQL: "SELECT * FROM orders WHERE id = $1 AND note = $2", ParamOIDs: oids},
		{Name: "", SQL: "SELECT 1", ParamOIDs: be16(0)},
		{Name: "", SQL: "", ParamOIDs: nil},
		{Name: "ünïcode", SQL: "SELECT 'é' -- \x01\x7f", ParamOIDs: be16(0)},
	}
	for _, c := range cases {
		enc := EncodeParse(c)
		got, err := DecodeParse(enc)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if got.Name != c.Name || got.SQL != c.SQL || !bytes.Equal(got.ParamOIDs, c.ParamOIDs) {
			t.Errorf("round trip: got %+v want %+v", got, c)
		}
		if !bytes.Equal(EncodeParse(got), enc) {
			t.Errorf("re-encode differs for %+v", c)
		}
	}
}

func TestParseMalformed(t *testing.T) {
	valid := EncodeParse(Parse{Name: "stmt", SQL: "SELECT 1", ParamOIDs: append(be16(1), be32(23)...)})
	sqlEnd := len("stmt") + 1 + len("SELECT 1") + 1
	for i := 0; i < len(valid); i++ {
		_, err := DecodeParse(valid[:i])
		if i < sqlEnd && err == nil {
			t.Errorf("prefix %d (before SQL terminator) decoded without error", i)
		}
	}
	for _, b := range [][]byte{nil, {}, []byte("no-terminator"), []byte("name\x00sql-without-nul")} {
		if _, err := DecodeParse(b); err == nil {
			t.Errorf("DecodeParse(%q) = nil error", b)
		}
	}
}

// ---------- Bind ----------

func TestBindDecode(t *testing.T) {
	bin := []byte{0x00, 0x00, 0x00, 0x07, 0xff, 0x00} // binary value with NUL and 0xff
	params := [][]byte{[]byte("42"), nil, bin, {}}
	fmts := []int16{0, 0, 1, 0}
	res := []int16{1, 0}
	body := encodeBind("p1", "s1", fmts, params, res)

	b, err := DecodeBind(body)
	if err != nil {
		t.Fatal(err)
	}
	if b.Portal != "p1" || b.Stmt != "s1" {
		t.Errorf("names: %q %q", b.Portal, b.Stmt)
	}
	if !reflect.DeepEqual(b.ParamFormats, fmts) {
		t.Errorf("formats %v want %v", b.ParamFormats, fmts)
	}
	if len(b.TextParams) != 4 {
		t.Fatalf("got %d params", len(b.TextParams))
	}
	if string(b.TextParams[0]) != "42" {
		t.Errorf("param0 %q", b.TextParams[0])
	}
	if b.TextParams[1] != nil {
		t.Errorf("NULL param decoded as %q, want nil", b.TextParams[1])
	}
	if !bytes.Equal(b.TextParams[2], bin) {
		t.Errorf("binary param %x", b.TextParams[2])
	}
	// '' and NULL must stay distinguishable.
	if b.TextParams[3] == nil || len(b.TextParams[3]) != 0 {
		t.Errorf("empty param decoded as %#v, want non-nil empty", b.TextParams[3])
	}
	if want := bindParams(fmts, params); !bytes.Equal(b.ParamsRaw, want) {
		t.Errorf("ParamsRaw %x want %x", b.ParamsRaw, want)
	}
	if want := resultFmts(res); !bytes.Equal(b.ResultFmts, want) {
		t.Errorf("ResultFmts %x want %x", b.ResultFmts, want)
	}
}

func TestBindVariants(t *testing.T) {
	// No params, no formats, no result formats.
	b, err := DecodeBind(encodeBind("", "", nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.TextParams) != 0 || len(b.ParamFormats) != 0 || !bytes.Equal(b.ParamsRaw, append(be16(0), be16(0)...)) {
		t.Errorf("empty bind: %+v", b)
	}
	if !bytes.Equal(b.ResultFmts, be16(0)) {
		t.Errorf("result fmts %x", b.ResultFmts)
	}

	// One format code applies to all params.
	b, err = DecodeBind(encodeBind("", "s", []int16{1}, [][]byte{be32(1), be32(2)}, []int16{1}))
	if err != nil || len(b.ParamFormats) != 1 || len(b.TextParams) != 2 {
		t.Errorf("single format: %+v %v", b, err)
	}

	// Cache-key relevant distinctions: NULL vs '' and result formats.
	k := func(params [][]byte, res []int16) Bind {
		b, err := DecodeBind(encodeBind("", "s", nil, params, res))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	null, empty := k([][]byte{nil}, nil), k([][]byte{{}}, nil)
	if bytes.Equal(null.ParamsRaw, empty.ParamsRaw) {
		t.Error("NULL and '' produce the same ParamsRaw")
	}
	text, binres := k([][]byte{[]byte("1")}, []int16{0}), k([][]byte{[]byte("1")}, []int16{1})
	if !bytes.Equal(text.ParamsRaw, binres.ParamsRaw) || bytes.Equal(text.ResultFmts, binres.ResultFmts) {
		t.Error("result formats must not leak into ParamsRaw and must differ in ResultFmts")
	}
}

func TestBindMalformed(t *testing.T) {
	params := [][]byte{[]byte("abc"), nil, {1, 2, 3, 4}}
	body := encodeBind("portal", "stmt", []int16{0, 0, 1}, params, []int16{1})
	paramsEnd := len(body) - len(resultFmts([]int16{1}))
	for i := 0; i < len(body); i++ {
		b, err := DecodeBind(body[:i])
		if i < paramsEnd {
			if err == nil {
				t.Errorf("prefix %d of %d decoded without error: %+v", i, paramsEnd, b)
			}
			if b.ParamsRaw != nil {
				t.Errorf("prefix %d: ParamsRaw set on error", i)
			}
		}
	}
	bad := [][]byte{
		nil,
		[]byte("p\x00s\x00"),                     // no counts
		append([]byte("p\x00s\x00"), be16(5)...), // 5 formats, none present
		append([]byte("p\x00s\x00\x00\x00"), be16(1)...),                          // 1 param, no length
		append(append([]byte("p\x00s\x00\x00\x00"), be16(1)...), be32(1<<30)...),  // huge length, no data
		append(append([]byte("p\x00s\x00\x00\x00"), be16(32767)...), be32(-1)...), // claims 32767 params
	}
	for _, b := range bad {
		if _, err := DecodeBind(b); err == nil {
			t.Errorf("DecodeBind(%x) = nil error", b)
		}
	}
}

// ---------- Describe / Execute ----------

func TestDescribeExecute(t *testing.T) {
	for _, c := range []Describe{{'S', "s1"}, {'P', ""}, {'S', "long name with spaces"}} {
		got, err := DecodeDescribe(encodeDescribe(c.Kind, c.Name))
		if err != nil || got != c {
			t.Errorf("describe %+v: got %+v %v", c, got, err)
		}
	}
	for _, c := range []Execute{{"", 0}, {"p1", 100}, {"p2", -1}, {"x", 1<<31 - 1}} {
		got, err := DecodeExecute(encodeExecute(c.Portal, c.MaxRows))
		if err != nil || got != c {
			t.Errorf("execute %+v: got %+v %v", c, got, err)
		}
	}
	for _, b := range [][]byte{nil, {'S'}, []byte("Sname")} {
		if _, err := DecodeDescribe(b); err == nil {
			t.Errorf("DecodeDescribe(%q) = nil error", b)
		}
	}
	valid := encodeExecute("p1", 5)
	for i := 0; i < len(valid); i++ {
		if _, err := DecodeExecute(valid[:i]); err == nil {
			t.Errorf("execute prefix %d decoded without error", i)
		}
	}
}

// ---------- startup ----------

func TestStartupRoundTrip(t *testing.T) {
	m := map[string]string{"user": "alice", "database": "shop", "options": "-c search_path=app", "application_name": ""}
	order := []string{"user", "database", "options", "application_name"}
	body := EncodeStartupParams(m, order)
	pkt := EncodeStartup(ProtoV30, body)

	code, got, err := ReadStartup(bytes.NewReader(pkt))
	if err != nil || code != ProtoV30 || !bytes.Equal(got, body) {
		t.Fatalf("ReadStartup: code=%d err=%v", code, err)
	}
	pm, po, err := ParseStartupParams(got)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pm, m) || !reflect.DeepEqual(po, order) {
		t.Errorf("params %v %v", pm, po)
	}

	// Keys missing from the map are skipped on encode.
	if b := EncodeStartupParams(map[string]string{"user": "u"}, []string{"user", "gone"}); !bytes.Equal(b, []byte("user\x00u\x00\x00")) {
		t.Errorf("encode with missing key: %q", b)
	}
	// Duplicate keys: first position, last value.
	pm, po, err = ParseStartupParams([]byte("user\x00a\x00db\x00x\x00user\x00b\x00\x00"))
	if err != nil || pm["user"] != "b" || !reflect.DeepEqual(po, []string{"user", "db"}) {
		t.Errorf("duplicates: %v %v %v", pm, po, err)
	}
	// Empty param list.
	if pm, po, err := ParseStartupParams([]byte{0}); err != nil || len(pm) != 0 || len(po) != 0 {
		t.Errorf("empty: %v %v %v", pm, po, err)
	}
}

func TestStartupSpecialAndMalformed(t *testing.T) {
	for _, code := range []uint32{SSLRequestCode, GSSEncRequestCode} {
		c, body, err := ReadStartup(bytes.NewReader(EncodeStartup(code, nil)))
		if err != nil || c != code || len(body) != 0 {
			t.Errorf("code %d: %d %x %v", code, c, body, err)
		}
	}
	cancel := EncodeStartup(CancelRequestCode, append(be32(1234), be32(5678)...))
	if c, body, err := ReadStartup(bytes.NewReader(cancel)); err != nil || c != CancelRequestCode || len(body) != 8 {
		t.Errorf("cancel: %d %x %v", c, body, err)
	}

	hdr := func(n uint32) []byte {
		return binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, n), ProtoV30)
	}
	for _, n := range []uint32{0, 4, 7, 10001, 1 << 31} {
		if _, _, err := ReadStartup(bytes.NewReader(hdr(n))); err == nil {
			t.Errorf("length %d accepted", n)
		}
	}
	if _, _, err := ReadStartup(bytes.NewReader(append(hdr(20), 'x'))); err == nil {
		t.Error("truncated startup body accepted")
	}
	if _, _, err := ReadStartup(bytes.NewReader([]byte{0, 0, 0})); err == nil {
		t.Error("truncated startup header accepted")
	}
	for _, b := range [][]byte{nil, []byte("user"), []byte("user\x00"), []byte("user\x00bob"), []byte("user\x00bob\x00")} {
		if _, _, err := ParseStartupParams(b); err == nil {
			t.Errorf("ParseStartupParams(%q) = nil error", b)
		}
	}
}

// ---------- typed message framing ----------

func TestReadWriteMsg(t *testing.T) {
	msgs := []struct {
		typ  byte
		body []byte
	}{
		{'Q', []byte("SELECT 1\x00")},
		{'S', nil},
		{'P', EncodeParse(Parse{Name: "a", SQL: "SELECT $1"})},
		{'D', bytes.Repeat([]byte{0xff}, 70000)},    // bigger than bufio's default
		{'d', bytes.Repeat([]byte{1, 2, 3}, 1<<20)}, // above the 1 MiB incremental-read threshold
	}
	var appended []byte
	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	for _, m := range msgs {
		appended = AppendMsg(appended, m.typ, m.body)
		if err := WriteMsg(w, m.typ, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(appended, buf.Bytes()) {
		t.Fatal("AppendMsg and WriteMsg disagree")
	}
	r := bufio.NewReader(&buf)
	for _, m := range msgs {
		typ, body, err := ReadMsg(r)
		if err != nil || typ != m.typ || !bytes.Equal(body, m.body) {
			t.Fatalf("ReadMsg %q: got %q len=%d err=%v", m.typ, typ, len(body), err)
		}
	}
	if _, _, err := ReadMsg(r); err != io.EOF {
		t.Errorf("after last message: %v, want io.EOF", err)
	}
}

func TestReadMsgMalformed(t *testing.T) {
	hdr := func(typ byte, n uint32) []byte { return binary.BigEndian.AppendUint32([]byte{typ}, n) }
	// Rejected on the declared length alone, not because the body is missing.
	for _, n := range []uint32{0, 1, 3, maxMsgLen + 5, 1<<32 - 1} {
		_, _, err := ReadMsg(bufio.NewReader(bytes.NewReader(hdr('Q', n))))
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			t.Errorf("length %d: %v, want a length error", n, err)
		}
	}
	// Length 4 = empty body is valid.
	if typ, body, err := ReadMsg(bufio.NewReader(bytes.NewReader(hdr('S', 4)))); err != nil || typ != 'S' || len(body) != 0 {
		t.Errorf("empty body: %q %v %v", typ, body, err)
	}
	// Truncated body and header.
	_, _, err := ReadMsg(bufio.NewReader(bytes.NewReader(append(hdr('Q', 10), "abc"...))))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated body: %v", err)
	}
	if _, _, err := ReadMsg(bufio.NewReader(bytes.NewReader([]byte{'Q', 0, 0}))); err == nil {
		t.Error("truncated header accepted")
	}
}

// A peer can declare a 1 GiB message and send nothing. Memory must track the
// bytes actually received (regression test: ReadMsg used to allocate the
// declared length up front, reachable before authentication).
func TestReadMsgAllocationTracksInput(t *testing.T) {
	msg := binary.BigEndian.AppendUint32([]byte{'p'}, maxMsgLen) // password message, body never sent
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _, err := ReadMsg(bufio.NewReader(bytes.NewReader(msg)))
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("truncated message accepted")
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 16<<20 {
		t.Errorf("ReadMsg allocated %d MiB for a 5-byte input; allocation should track bytes received (or a pre-auth limit should apply)", d>>20)
	}
}

func TestReadMsgLimit(t *testing.T) {
	msg := AppendMsg(nil, 'p', bytes.Repeat([]byte{'x'}, MaxAuthMsg))
	if _, body, err := ReadMsgLimit(bufio.NewReader(bytes.NewReader(msg)), MaxAuthMsg); err != nil || len(body) != MaxAuthMsg {
		t.Errorf("message at the limit: len=%d err=%v", len(body), err)
	}
	over := AppendMsg(nil, 'p', bytes.Repeat([]byte{'x'}, MaxAuthMsg+1))
	if _, _, err := ReadMsgLimit(bufio.NewReader(bytes.NewReader(over)), MaxAuthMsg); err == nil {
		t.Error("message over the limit accepted")
	}
}

// ---------- server messages ----------

func TestErrorResponse(t *testing.T) {
	msg := ErrorResponse("FATAL", "28000", "valkey-pg: bad auth")
	if msg[0] != 'E' || int(binary.BigEndian.Uint32(msg[1:5])) != len(msg)-1 {
		t.Fatalf("framing: %q", msg)
	}
	r := NewReader(msg[5:])
	fields := map[byte]string{}
	for {
		f := r.Byte()
		if r.Err() != nil {
			t.Fatal("missing terminator")
		}
		if f == 0 {
			break
		}
		fields[f] = r.CString()
	}
	if len(r.Rest()) != 0 {
		t.Error("trailing bytes after terminator")
	}
	want := map[byte]string{'S': "FATAL", 'V': "FATAL", 'C': "28000", 'M': "valkey-pg: bad auth"}
	if !reflect.DeepEqual(fields, want) {
		t.Errorf("fields %q want %q", fields, want)
	}
	if got := ReadyForQuery('T'); !bytes.Equal(got, []byte{'Z', 0, 0, 0, 5, 'T'}) {
		t.Errorf("ReadyForQuery: %x", got)
	}
}

func TestFirstColumnText(t *testing.T) {
	cases := []struct {
		row  []byte
		want string
		ok   bool
	}{
		{dataRow([]byte("0/16B3748"), []byte("x")), "0/16B3748", true},
		{dataRow([]byte{}), "", true},
		{dataRow(nil), "", false}, // NULL
		{dataRow(), "", false},    // zero columns
		{be16(1), "", false},      // column count, no length
		{append(be16(1), be32(10)...), "", false},
		{append(append(be16(1), be32(10)...), "abc"...), "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		got, ok := FirstColumnText(c.row)
		if got != c.want || ok != c.ok {
			t.Errorf("FirstColumnText(%x) = %q,%v want %q,%v", c.row, got, ok, c.want, c.ok)
		}
	}
}

func TestReaderSticky(t *testing.T) {
	r := NewReader([]byte{0, 1})
	if r.Int32() != 0 || r.Err() == nil {
		t.Fatal("short Int32 not reported")
	}
	// Once failed, every read fails and returns zero values.
	if r.Int16() != 0 || r.Byte() != 0 || r.CString() != "" || r.Bytes(0) != nil || r.Err() == nil {
		t.Error("reader not sticky after error")
	}
	if NewReader([]byte{1}).Bytes(-1) != nil {
		t.Error("negative Bytes length accepted")
	}
}

// ---------- fuzzing ----------

func FuzzReadMsg(f *testing.F) {
	f.Add(AppendMsg(nil, 'Q', []byte("SELECT 1\x00")))
	f.Add(AppendMsg(AppendMsg(nil, 'P', EncodeParse(Parse{SQL: "SELECT $1"})), 'S', nil))
	f.Add([]byte{'X', 0, 0, 0, 4})
	f.Add([]byte{'Q', 0, 0, 0, 3})
	f.Fuzz(func(t *testing.T, data []byte) {
		// Declared lengths beyond the input only exercise the up-front
		// allocation (see TestRegression_ReadMsgAllocatesDeclaredLength); skip them
		// so the fuzzer spends its time on framing.
		if len(data) >= 5 && binary.BigEndian.Uint32(data[1:5]) > uint32(len(data))+1<<16 {
			t.Skip()
		}
		r := bufio.NewReader(bytes.NewReader(data))
		var consumed []byte
		for {
			typ, body, err := ReadMsg(r)
			if err != nil {
				break
			}
			consumed = AppendMsg(consumed, typ, body)
		}
		if !bytes.HasPrefix(data, consumed) {
			t.Fatalf("re-encoded messages are not a prefix of the input")
		}
	})
}

func FuzzDecodeBind(f *testing.F) {
	f.Add(encodeBind("p", "s", []int16{0, 1}, [][]byte{[]byte("1"), nil}, []int16{1}))
	f.Add(encodeBind("", "", nil, nil, nil))
	f.Add(encodeBind("", "s", []int16{1}, [][]byte{{}, {0, 0, 0, 1}}, []int16{0, 1}))
	f.Fuzz(func(t *testing.T, data []byte) {
		b, err := DecodeBind(data)
		if err != nil {
			return
		}
		// On success the raw sections tile the end of the body exactly.
		head := len(b.Portal) + 1 + len(b.Stmt) + 1
		if !bytes.Equal(append(append(data[:head:head], b.ParamsRaw...), b.ResultFmts...), data) {
			t.Fatalf("ParamsRaw+ResultFmts do not reconstruct the body")
		}
		if want := int(int16(binary.BigEndian.Uint16(b.ParamsRaw[2*len(b.ParamFormats)+2:]))); want >= 0 && len(b.TextParams) != want {
			t.Fatalf("param count %d want %d", len(b.TextParams), want)
		}
		for _, p := range b.TextParams {
			if p != nil && cap(p) > 0 && !bytes.Contains(data, p) {
				t.Fatalf("param not a slice of the input")
			}
		}
	})
}

func FuzzDecodeParse(f *testing.F) {
	f.Add(EncodeParse(Parse{Name: "s1", SQL: "SELECT $1", ParamOIDs: append(be16(1), be32(23)...)}))
	f.Add([]byte{0, 0})
	f.Add([]byte("x"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := DecodeParse(data)
		if err == nil && !bytes.Equal(EncodeParse(p), data) {
			t.Fatalf("decode/encode is not the identity")
		}
		// The other decoders share the Reader; none may panic either.
		_, _ = DecodeDescribe(data)
		_, _ = DecodeExecute(data)
		_, _, _ = ParseStartupParams(data)
		_, _ = FirstColumnText(data)
	})
}

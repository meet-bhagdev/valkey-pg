// Package wire is a minimal PostgreSQL v3 wire-protocol codec. It frames raw
// messages so the proxy can relay bytes unchanged and only decode the few
// messages it needs to make caching decisions.
package wire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	ProtoV30          = 196608 // 3.0
	SSLRequestCode    = 80877103
	GSSEncRequestCode = 80877104
	CancelRequestCode = 80877102

	maxMsgLen = 1 << 30
)

// ReadStartup reads a startup-phase packet (no type byte). Returns the
// 4-byte code (protocol version or special request code) and the rest.
func ReadStartup(r io.Reader) (uint32, []byte, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	if n < 8 || n > 10000 {
		return 0, nil, fmt.Errorf("bad startup length %d", n)
	}
	code := binary.BigEndian.Uint32(hdr[4:])
	body := make([]byte, n-8)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return code, body, nil
}

// EncodeStartup builds a startup packet for the given code and body.
func EncodeStartup(code uint32, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out, uint32(8+len(body)))
	binary.BigEndian.PutUint32(out[4:], code)
	copy(out[8:], body)
	return out
}

// ReadMsg reads one typed message. body excludes the type byte and length.
func ReadMsg(r *bufio.Reader) (byte, []byte, error) { return ReadMsgLimit(r, maxMsgLen) }

// ReadMsgLimit is ReadMsg with a maximum body size. Large bodies are read
// incrementally, so memory grows with bytes actually received rather than
// with the length a peer declares.
func ReadMsgLimit(r *bufio.Reader, limit int) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[1:]))
	if n < 4 || n-4 > limit {
		return 0, nil, fmt.Errorf("bad message length %d for type %q", n, hdr[0])
	}
	n -= 4
	if n <= 1<<20 {
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return 0, nil, err
		}
		return hdr[0], body, nil
	}
	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, r, int64(n)); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf.Bytes(), nil
}

// MaxAuthMsg bounds client messages before authentication completes.
const MaxAuthMsg = 64 << 10

// AppendMsg appends an encoded message (type + length + body) to dst.
func AppendMsg(dst []byte, typ byte, body []byte) []byte {
	dst = append(dst, typ, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(dst[len(dst)-4:], uint32(len(body)+4))
	return append(dst, body...)
}

// WriteMsg writes one typed message to a buffered writer (not flushed).
func WriteMsg(w *bufio.Writer, typ byte, body []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(body)+4))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// ---------- small decoding helpers ----------

// Reader walks a message body.
type Reader struct {
	b   []byte
	err error
}

func NewReader(b []byte) *Reader { return &Reader{b: b} }

var errShort = errors.New("short message")

func (r *Reader) Err() error { return r.err }

func (r *Reader) CString() string {
	if r.err != nil {
		return ""
	}
	i := bytes.IndexByte(r.b, 0)
	if i < 0 {
		r.err = errShort
		return ""
	}
	s := string(r.b[:i])
	r.b = r.b[i+1:]
	return s
}

func (r *Reader) Int16() int16 {
	if r.err != nil || len(r.b) < 2 {
		r.err = errShort
		return 0
	}
	v := int16(binary.BigEndian.Uint16(r.b))
	r.b = r.b[2:]
	return v
}

func (r *Reader) Int32() int32 {
	if r.err != nil || len(r.b) < 4 {
		r.err = errShort
		return 0
	}
	v := int32(binary.BigEndian.Uint32(r.b))
	r.b = r.b[4:]
	return v
}

func (r *Reader) Byte() byte {
	if r.err != nil || len(r.b) < 1 {
		r.err = errShort
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *Reader) Bytes(n int) []byte {
	if r.err != nil || n < 0 || len(r.b) < n {
		r.err = errShort
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *Reader) Rest() []byte { v := r.b; r.b = nil; return v }

// ---------- typed client messages ----------

type Parse struct {
	Name, SQL string
	ParamOIDs []byte // raw: int16 count + int32 oids, kept for cache keys and replay
}

func DecodeParse(b []byte) (Parse, error) {
	r := NewReader(b)
	p := Parse{Name: r.CString(), SQL: r.CString()}
	p.ParamOIDs = r.Rest()
	return p, r.Err()
}

func EncodeParse(p Parse) []byte {
	out := append([]byte(p.Name), 0)
	out = append(out, p.SQL...)
	out = append(out, 0)
	return append(out, p.ParamOIDs...)
}

type Bind struct {
	Portal, Stmt string
	ParamsRaw    []byte   // param format codes + param values, raw, for cache key
	ResultFmts   []byte   // raw result-format section, for cache key
	TextParams   [][]byte // decoded parameter values (nil = NULL); text or binary as sent
	ParamFormats []int16
}

func DecodeBind(b []byte) (Bind, error) {
	r := NewReader(b)
	bd := Bind{Portal: r.CString(), Stmt: r.CString()}
	start := len(b) - len(r.b)
	nf := int(r.Int16())
	for i := 0; i < nf; i++ {
		bd.ParamFormats = append(bd.ParamFormats, r.Int16())
	}
	np := int(r.Int16())
	for i := 0; i < np; i++ {
		l := r.Int32()
		if l < 0 {
			bd.TextParams = append(bd.TextParams, nil)
			continue
		}
		bd.TextParams = append(bd.TextParams, r.Bytes(int(l)))
	}
	end := len(b) - len(r.b)
	if r.Err() == nil {
		bd.ParamsRaw = b[start:end]
	}
	bd.ResultFmts = r.Rest()
	return bd, r.Err()
}

type Describe struct {
	Kind byte // 'S' or 'P'
	Name string
}

func DecodeDescribe(b []byte) (Describe, error) {
	r := NewReader(b)
	d := Describe{Kind: r.Byte(), Name: r.CString()}
	return d, r.Err()
}

type Execute struct {
	Portal  string
	MaxRows int32
}

func DecodeExecute(b []byte) (Execute, error) {
	r := NewReader(b)
	e := Execute{Portal: r.CString(), MaxRows: r.Int32()}
	return e, r.Err()
}

// ---------- server message builders ----------

func ReadyForQuery(status byte) []byte { return AppendMsg(nil, 'Z', []byte{status}) }

// ErrorResponse builds an ErrorResponse with severity, SQLSTATE and message.
func ErrorResponse(severity, code, msg string) []byte {
	var b []byte
	b = append(b, 'S')
	b = append(b, severity...)
	b = append(b, 0, 'V')
	b = append(b, severity...)
	b = append(b, 0, 'C')
	b = append(b, code...)
	b = append(b, 0, 'M')
	b = append(b, msg...)
	b = append(b, 0, 0)
	return AppendMsg(nil, 'E', b)
}

// ParseStartupParams decodes key/value pairs of a v3 startup message body.
func ParseStartupParams(body []byte) (map[string]string, []string, error) {
	r := NewReader(body)
	m := map[string]string{}
	var order []string
	for {
		k := r.CString()
		if r.Err() != nil {
			return nil, nil, r.Err()
		}
		if k == "" {
			return m, order, nil
		}
		v := r.CString()
		if _, ok := m[k]; !ok {
			order = append(order, k)
		}
		m[k] = v
	}
}

func EncodeStartupParams(m map[string]string, order []string) []byte {
	var b []byte
	for _, k := range order {
		v, ok := m[k]
		if !ok {
			continue
		}
		b = append(b, k...)
		b = append(b, 0)
		b = append(b, v...)
		b = append(b, 0)
	}
	return append(b, 0)
}

// FirstColumnText extracts the first column of a DataRow body as text.
func FirstColumnText(dataRow []byte) (string, bool) {
	r := NewReader(dataRow)
	if n := r.Int16(); n < 1 {
		return "", false
	}
	l := r.Int32()
	if l < 0 {
		return "", false
	}
	v := r.Bytes(int(l))
	return string(v), r.Err() == nil
}

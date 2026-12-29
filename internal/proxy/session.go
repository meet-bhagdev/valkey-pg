package proxy

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/meet-bhagdev/valkey-pg/internal/analyze"
	"github.com/meet-bhagdev/valkey-pg/internal/cache"
	"github.com/meet-bhagdev/valkey-pg/internal/wire"
)

type stmt struct {
	sql       string
	oids      []byte
	a         *analyze.Analysis
	upstream  bool   // also prepared on the primary connection
	paramDesc []byte // encoded 't' from a statement Describe
	rowDesc   []byte // encoded 'T' or 'n' from a statement Describe
}

// maxBatchBytes caps how much of an extended-protocol batch is buffered
// before the session switches to plain passthrough.
const maxBatchBytes = 32 << 20

type rawMsg struct {
	typ  byte
	body []byte
}

type session struct {
	srv  *Server
	cc   net.Conn
	cr   *bufio.Reader
	cw   *bufio.Writer
	uc   net.Conn
	ur   *bufio.Reader
	uw   *bufio.Writer
	user string
	db   string
	tx   byte // last ReadyForQuery status: 'I' idle, 'T' in transaction, 'E' failed

	params   map[string]string // ParameterStatus from the primary
	paramsFP string
	startFP  string            // startup parameters (options=-c ..., etc.)
	sets     map[string]string // result-affecting SETs issued in this session
	setsFP   string

	stmts      map[string]*stmt
	batch      []rawMsg
	batchBytes int

	// Read-your-writes: tables this session wrote, and the primary WAL flush
	// position after the write committed. Reads of those tables bypass the
	// cache until CDC has applied that position.
	dirty       map[string]uint64
	dirtyAll    uint64
	txWrites    map[string]bool
	txWritesAll bool
	noCache     bool
	listen      bool
	unsynced    bool // a Flush-terminated batch went to the primary; no Sync yet
}

// ---------------- upstream connect + auth relay ----------------

func (s *session) connectUpstream(params map[string]string, order []string) error {
	uc, err := s.srv.dialUpstream()
	if err != nil {
		return err
	}
	s.uc = uc
	s.ur = bufio.NewReaderSize(uc, 64<<10)
	s.uw = bufio.NewWriterSize(uc, 64<<10)
	if _, err := uc.Write(wire.EncodeStartup(wire.ProtoV30, wire.EncodeStartupParams(params, order))); err != nil {
		return err
	}
	for {
		typ, body, err := wire.ReadMsg(s.ur)
		if err != nil {
			return err
		}
		switch typ {
		case 'R':
			if len(body) < 4 {
				return errors.New("bad auth message")
			}
			switch binary.BigEndian.Uint32(body) {
			case 0: // AuthenticationOk
				_ = wire.WriteMsg(s.cw, typ, body)
				continue
			case 10: // SASL: hide SCRAM-SHA-256-PLUS; channel binding can't span a proxy
				body = filterSASL(body)
			case 12: // SASLFinal: no client response
				_ = wire.WriteMsg(s.cw, typ, body)
				continue
			case 3, 5, 11: // cleartext, MD5, SASLContinue
			default:
				_ = wire.WriteMsg(s.cw, 'E', wire.ErrorResponse("FATAL", "28000", "valkey-pg: unsupported authentication method")[5:])
				return errAuthRelayed
			}
			_ = wire.WriteMsg(s.cw, typ, body)
			if err := s.cw.Flush(); err != nil {
				return err
			}
			ct, cb, err := wire.ReadMsgLimit(s.cr, wire.MaxAuthMsg)
			if err != nil {
				return err
			}
			if err := wire.WriteMsg(s.uw, ct, cb); err != nil {
				return err
			}
			if err := s.uw.Flush(); err != nil {
				return err
			}
		case 'E':
			_ = wire.WriteMsg(s.cw, typ, body)
			return errAuthRelayed
		case 'S':
			s.onParamStatus(body)
			_ = wire.WriteMsg(s.cw, typ, body)
		case 'Z':
			s.tx = body[0]
			_ = wire.WriteMsg(s.cw, typ, body)
			return s.cw.Flush()
		default: // BackendKeyData (passed through so cancel works), notices
			_ = wire.WriteMsg(s.cw, typ, body)
		}
	}
}

func filterSASL(body []byte) []byte {
	r := wire.NewReader(body[4:])
	out := append([]byte(nil), body[:4]...)
	for {
		m := r.CString()
		if r.Err() != nil || m == "" {
			break
		}
		if m == "SCRAM-SHA-256-PLUS" {
			continue
		}
		out = append(append(out, m...), 0)
	}
	return append(out, 0)
}

// ---------------- main loop ----------------

func (s *session) run() error {
	for {
		typ, body, err := wire.ReadMsg(s.cr)
		if err != nil {
			return err
		}
		switch typ {
		case 'Q':
			err = s.simpleQuery(body)
		case 'P', 'B', 'D', 'E', 'C':
			s.batch = append(s.batch, rawMsg{typ, body})
			s.batchBytes += len(body)
			if s.batchBytes > maxBatchBytes {
				// A huge pipeline: stream it rather than buffer it all.
				s.srv.C.Inc("passthrough:large_batch")
				return s.passthrough(s.batch)
			}
			continue
		case 'S':
			s.batch = append(s.batch, rawMsg{typ, body})
			batch := s.batch
			s.batch, s.batchBytes = nil, 0
			if s.unsynced {
				err = s.forward(batch, nil) // completes the cycle a Flush left open
			} else {
				err = s.extended(batch)
			}
		case 'H':
			// Flush without Sync (asyncpg, postgres.js, cursors, pipelines):
			// forward what we have and relay its responses. Until the client's
			// Sync, nothing in this session is served from cache.
			s.batch = append(s.batch, rawMsg{typ, body})
			batch := s.batch
			s.batch, s.batchBytes = nil, 0
			err = s.forward(batch, nil)
		case 'X':
			_ = wire.WriteMsg(s.uw, 'X', nil)
			_ = s.uw.Flush()
			return nil
		default:
			// FunctionCall, stray COPY data: rare; hand the session to raw
			// passthrough (correct, just never cached again).
			s.srv.C.Inc("passthrough:" + string(typ))
			return s.passthrough(append(s.batch, rawMsg{typ, body}))
		}
		if err != nil {
			return err
		}
		if s.listen {
			return errPassthrough
		}
	}
}

// materialize prepares on the primary every statement we only served from
// cache, so the primary can take over the session (or run EXECUTE/DEALLOCATE).
// It must only run while the primary connection is idle, never mid-COPY.
// A simple Query destroys the unnamed statement anyway, so callers about to
// send one pass withUnnamed=false.
func (s *session) materialize(withUnnamed bool) error {
	var list []*stmt
	for name, st := range s.stmts {
		if !st.upstream && (withUnnamed || name != "") {
			list = append(list, st)
			if err := wire.WriteMsg(s.uw, 'P', wire.EncodeParse(wire.Parse{Name: name, SQL: st.sql, ParamOIDs: st.oids})); err != nil {
				return err
			}
		}
	}
	if len(list) == 0 {
		return nil
	}
	if err := wire.WriteMsg(s.uw, 'S', nil); err != nil {
		return err
	}
	if err := s.uw.Flush(); err != nil {
		return err
	}
	i := 0
	for {
		typ, b, err := wire.ReadMsg(s.ur)
		if err != nil {
			return err
		}
		switch typ {
		case '1':
			list[i].upstream = true
			i++
		case 'S':
			s.onParamStatus(b)
		case 'Z':
			s.tx = b[0]
			return nil
		}
	}
}

// passthrough hands the session to a raw byte pump. When the primary is
// already in COPY mode (mid-response), materialization happened before the
// statement was forwarded, so it is skipped here.
func (s *session) passthrough(pending []rawMsg) error {
	if pending != nil {
		if err := s.materialize(true); err != nil {
			return err
		}
	}
	for _, m := range pending {
		if err := wire.WriteMsg(s.uw, m.typ, m.body); err != nil {
			return err
		}
	}
	if err := s.uw.Flush(); err != nil {
		return err
	}
	if err := s.cw.Flush(); err != nil {
		return err
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(s.uc, s.cr); done <- struct{}{} }()
	go func() { _, _ = io.Copy(s.cc, s.ur); done <- struct{}{} }()
	<-done
	return nil
}

// ---------------- cacheability + keys ----------------

func (s *session) canServe(a *analyze.Analysis) (bool, string) {
	if !a.Cacheable {
		return false, a.Reason
	}
	if s.noCache {
		return false, "session_uncacheable"
	}
	if s.unsynced {
		return false, "unsynced_pipeline"
	}
	if s.db != s.srv.cfg.Database {
		return false, "other_database"
	}
	if s.tx != 'I' {
		return false, "in_transaction"
	}
	st := s.srv.st
	if !st.Ready() {
		return false, "cdc_not_ready"
	}
	for _, t := range a.Tables {
		if ok, why := st.TableCacheable(t); !ok {
			return false, why
		}
	}
	if s.dirtyAll != 0 {
		if s.dirtyAll > st.SettledAll() {
			return false, "read_your_writes"
		}
		s.dirtyAll = 0
	}
	for _, t := range a.Tables {
		if l, ok := s.dirty[t]; ok {
			if l > st.Settled(t) {
				return false, "read_your_writes"
			}
			delete(s.dirty, t)
		}
	}
	return true, ""
}

// key builds the cache key. Generations are read here, before the query
// runs on the primary, which is what makes concurrent fills safe: a fill
// racing a commit lands under the old generation and is never read again.
func (s *session) key(kind byte, sql string, oids, params, resFmts []byte, tables []string) (string, bool) {
	st := s.srv.st
	e1 := st.Epoch()
	h := sha256.New()
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], e1)
	h.Write(n[:])
	for _, p := range []string{s.user, s.db, s.startFP, s.paramsFP, s.setsFP} {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	h.Write([]byte{kind})
	h.Write([]byte(sql))
	h.Write([]byte{0})
	for _, b := range [][]byte{oids, params, resFmts} {
		binary.LittleEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	for _, t := range tables {
		h.Write([]byte(t))
		binary.LittleEndian.PutUint64(n[:], st.Gen(t))
		h.Write(n[:])
	}
	if st.Epoch() != e1 {
		return "", false
	}
	return "valkey-pg:" + hex.EncodeToString(h.Sum(nil)), true
}

func (s *session) onParamStatus(body []byte) {
	r := wire.NewReader(body)
	k, v := r.CString(), r.CString()
	if r.Err() != nil {
		return
	}
	switch k {
	case "in_hot_standby":
		// The upstream is a standby: an Aurora reader, or the old primary that
		// a writer endpoint still resolves to after a failover. Its data can
		// trail the change stream, so a fill could store old rows under a
		// newer generation. Forward everything (PostgreSQL 14+ reports this).
		if v == "on" {
			s.markNoCache("upstream_standby")
		}
		return
	case "application_name", "scram_iterations":
		return
	}
	s.params[k] = v
	s.paramsFP = fingerprint(s.params)
}

func fingerprint(m map[string]string) string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
		b.WriteByte(0)
	}
	return b.String()
}

// effects records what a statement that just ran on the primary did.
func (s *session) effects(a *analyze.Analysis) {
	if a.NoCacheSession {
		s.markNoCache(a.Reason)
	}
	// Triggers, cascades and updatable views write tables the SQL text
	// doesn't name, so any write hides the whole cache from this session
	// until the change stream catches up (milliseconds).
	if a.WritesAll || len(a.WriteTables) > 0 {
		s.txWritesAll = true
	}
	switch a.Kind {
	case analyze.KindSet:
		if s.tx != 'I' {
			s.markNoCache("set_in_transaction") // it may roll back
			return
		}
		if a.ResetAll {
			for k := range s.sets {
				// RESET ALL leaves the role in place; DISCARD ALL resets it too.
				if a.DiscardAll || (k != "role" && k != "session_authorization") {
					delete(s.sets, k)
				}
			}
		} else if a.SetValue == "" {
			delete(s.sets, a.SetVar)
		} else {
			s.sets[a.SetVar] = a.SetValue
		}
		s.setsFP = fingerprint(s.sets)
	case analyze.KindListen:
		s.listen = true
	}
}

// settle runs after ReadyForQuery. Once the session is idle again, any
// writes have committed (or rolled back): record the WAL flush position so
// reads of those tables skip the cache until CDC catches up to it.
func (s *session) settle() error {
	if s.tx != 'I' || (!s.txWritesAll && len(s.txWrites) == 0) {
		return nil
	}
	lsn, err := s.flushLSN()
	if err != nil {
		s.noCache = true // can't prove freshness for this session anymore
		s.srv.C.Inc("ryw_lsn_error")
	}
	if s.txWritesAll {
		s.dirtyAll = lsn
	}
	for t := range s.txWrites {
		s.dirty[t] = lsn
	}
	clear(s.txWrites)
	s.txWritesAll = false
	s.srv.C.Inc("ryw_writes")
	return nil
}

func (s *session) flushLSN() (uint64, error) {
	// A simple Query destroys the unnamed prepared statement on the primary.
	if st := s.stmts[""]; st != nil {
		st.upstream = false
	}
	// Insert LSN: covers our commit even under synchronous_commit=off.
	if err := wire.WriteMsg(s.uw, 'Q', []byte("SELECT pg_current_wal_insert_lsn()\x00")); err != nil {
		return 0, err
	}
	if err := s.uw.Flush(); err != nil {
		return 0, err
	}
	var lsn uint64
	var qerr error
	for {
		typ, body, err := wire.ReadMsg(s.ur)
		if err != nil {
			return 0, err
		}
		switch typ {
		case 'D':
			if v, ok := wire.FirstColumnText(body); ok {
				l, err := pglogrepl.ParseLSN(v)
				if err != nil {
					qerr = err
				}
				lsn = uint64(l)
			}
		case 'E':
			qerr = errors.New("flush lsn query failed")
		case 'S':
			s.onParamStatus(body)
		case 'Z':
			s.tx = body[0]
			return lsn, qerr
		}
	}
}

// ---------------- simple query protocol ----------------

func (s *session) simpleQuery(body []byte) error {
	start := time.Now()
	sql := strings.TrimRight(string(body), "\x00")
	a := s.srv.an.Analyze(sql)
	key := ""
	if ok, why := s.canServe(a); ok {
		if k, ok := s.key('Q', sql, nil, nil, nil, a.Tables); ok {
			key = k
			vals, err := s.srv.cache.MGet(context.Background(), []string{k})
			switch {
			case err != nil:
				s.srv.C.Inc("valkey_errors")
				key = ""
			case vals[0] != nil:
				if e, ok := cache.Decode(vals[0]); ok && e.RowDesc != nil {
					s.cw.Write(e.RowDesc)
					s.cw.Write(e.Rows)
					s.cw.Write(e.Done)
					s.cw.Write(wire.ReadyForQuery('I'))
					s.srv.C.Inc("hits")
					s.srv.HitLat.Observe(time.Since(start))
					return s.cw.Flush()
				}
				s.srv.C.Inc("misses")
			default:
				s.srv.C.Inc("misses")
			}
		}
	} else {
		s.srv.C.Inc("bypass:" + why)
	}
	var lead *flight
	if key != "" {
		f, leader := s.srv.joinFlight(key)
		if leader {
			lead = f
			defer func() { s.srv.finishFlight(key, lead) }() // no-op if already finished
		} else if e := f.wait(); e != nil && e.RowDesc != nil {
			s.cw.Write(e.RowDesc)
			s.cw.Write(e.Rows)
			s.cw.Write(e.Done)
			s.cw.Write(wire.ReadyForQuery('I'))
			s.srv.C.Inc("coalesced")
			return s.cw.Flush()
		}
	}

	// Before anything that could switch the session to passthrough (COPY,
	// LISTEN) or reference a statement by name (EXECUTE, DEALLOCATE).
	if err := s.materialize(false); err != nil {
		return err
	}
	if err := wire.WriteMsg(s.uw, 'Q', body); err != nil {
		return err
	}
	if err := s.uw.Flush(); err != nil {
		return err
	}
	capture := key != ""
	var e cache.Entry
	size := 0
	for {
		typ, b, err := wire.ReadMsg(s.ur)
		if err != nil {
			return err
		}
		if capture {
			switch typ {
			case 'T':
				if e.RowDesc != nil {
					capture = false
				}
				e.RowDesc = wire.AppendMsg(nil, typ, b)
			case 'D':
				size += len(b) + 5
				if size > s.srv.cache.MaxValue() {
					capture = false
					s.srv.C.Inc("fill_too_large")
				} else {
					e.Rows = wire.AppendMsg(e.Rows, typ, b)
				}
			case 'C':
				if e.Done != nil {
					capture = false
				}
				e.Done = wire.AppendMsg(nil, typ, b)
			case 'E', 'I':
				capture = false
			}
			if !capture && lead != nil {
				s.srv.finishFlight(key, lead) // not shareable: release waiters now
			}
		}
		switch typ {
		case 'S':
			s.onParamStatus(b)
		case 'G', 'H', 'W': // COPY: relay and go raw
			_ = wire.WriteMsg(s.cw, typ, b)
			s.srv.C.Inc("passthrough:copy")
			return errPassthrough
		case 'Z':
			s.tx = b[0]
			_ = wire.WriteMsg(s.cw, typ, b)
			ok := capture && e.RowDesc != nil && e.Done != nil && s.tx == 'I'
			if lead != nil {
				if ok {
					ec := e
					lead.entry = &ec
				}
				s.srv.finishFlight(key, lead) // before our own client flush
			}
			if err := s.cw.Flush(); err != nil {
				return err
			}
			if ok {
				s.fill(key, e)
			}
			s.effects(a)
			return s.settle()
		}
		if err := wire.WriteMsg(s.cw, typ, b); err != nil {
			return err
		}
	}
}

func (s *session) fill(key string, e cache.Entry) {
	s.srv.C.Inc("fills")
	s.srv.cache.SetAsync(key, e.Encode(), func(err error) {
		if err != nil {
			s.srv.C.Inc("fill_errors")
		}
	})
}

// ---------------- extended query protocol ----------------

type portal struct {
	st      *stmt
	bind    wire.Bind
	descIdx int // index of a Describe(portal) in the batch, -1 if none
}

type execPlan struct {
	idx    int
	key    string
	portal *portal
	entry  *cache.Entry // set on a hit

	lead   *flight // this session runs it on the primary for everyone waiting
	waitOn *flight

	// filled while relaying a miss
	captured                     bool
	capRows, capDone, capRowDesc []byte
}

type plan struct {
	execs       []*execPlan
	byIdx       map[int]*execPlan
	descFor     map[int]*execPlan // Describe(portal) index -> the Execute it precedes
	stmtDesc    map[int][]byte    // Describe(statement) index -> ParameterDescription + RowDescription
	cannotServe bool              // some response can't be built locally; forward (and fill)
	overlay     map[string]*stmt  // statements parsed/closed by this batch (nil = closed)
	allHit      bool
}

func paramsHaveSpecialDate(b wire.Bind) bool {
	for i, v := range b.TextParams {
		f := int16(0)
		switch {
		case len(b.ParamFormats) == 1:
			f = b.ParamFormats[0]
		case i < len(b.ParamFormats):
			f = b.ParamFormats[i]
		}
		_ = f // binary text is raw UTF-8: check every format; a false positive only costs a miss
		if v != nil && analyze.IsSpecialDateParam(v) {
			return true
		}
	}
	return false
}

// planBatch decides whether every Execute in the batch is a cacheable read,
// computes keys, and looks them all up in one Valkey round trip.
func (s *session) planBatch(batch []rawMsg) *plan {
	bypass := func(why string) *plan { s.srv.C.Inc("bypass:" + why); return nil }
	if s.tx != 'I' {
		return bypass("in_transaction")
	}
	p := &plan{byIdx: map[int]*execPlan{}, descFor: map[int]*execPlan{}, stmtDesc: map[int][]byte{}, overlay: map[string]*stmt{}}
	lookup := func(name string) *stmt {
		if v, ok := p.overlay[name]; ok {
			return v
		}
		return s.stmts[name]
	}
	portals := map[string]*portal{}
	for i, m := range batch {
		switch m.typ {
		case 'P':
			ps, err := wire.DecodeParse(m.body)
			if err != nil {
				return nil
			}
			if ps.Name != "" && lookup(ps.Name) != nil {
				return nil // let the primary report the duplicate
			}
			a := s.srv.an.Analyze(ps.SQL)
			if ok, why := s.canServe(a); !ok {
				return bypass(why)
			}
			st := &stmt{sql: ps.SQL, oids: ps.ParamOIDs, a: a}
			if prev := s.stmts[ps.Name]; prev != nil && prev.sql == ps.SQL && string(prev.oids) == string(ps.ParamOIDs) {
				st.paramDesc, st.rowDesc = prev.paramDesc, prev.rowDesc
			}
			p.overlay[ps.Name] = st
		case 'B':
			b, err := wire.DecodeBind(m.body)
			if err != nil {
				return nil
			}
			st := lookup(b.Stmt)
			if st == nil {
				return nil
			}
			if ok, why := s.canServe(st.a); !ok {
				return bypass(why)
			}
			if paramsHaveSpecialDate(b) {
				return bypass("special_date_param")
			}
			portals[b.Portal] = &portal{st: st, bind: b, descIdx: -1}
		case 'D':
			d, err := wire.DecodeDescribe(m.body)
			if err != nil {
				return nil
			}
			if d.Kind == 'S' {
				st := lookup(d.Name)
				if st == nil {
					return nil
				}
				if st.paramDesc == nil || st.rowDesc == nil {
					// e.g. Parse + Describe(S) + Bind + Execute in one batch:
					// can't answer locally, but the Execute can still fill.
					p.cannotServe = true
					continue
				}
				// Resolve now: a later Close in the same batch may remove it.
				p.stmtDesc[i] = append(append([]byte(nil), st.paramDesc...), st.rowDesc...)
			} else {
				pt := portals[d.Name]
				if pt == nil {
					return nil
				}
				pt.descIdx = i
			}
		case 'E':
			e, err := wire.DecodeExecute(m.body)
			if err != nil || e.MaxRows != 0 {
				return nil
			}
			pt := portals[e.Portal]
			if pt == nil {
				return nil
			}
			k, ok := s.key('X', pt.st.sql, pt.st.oids, pt.bind.ParamsRaw, pt.bind.ResultFmts, pt.st.a.Tables)
			if !ok {
				return nil
			}
			ep := &execPlan{idx: i, key: k, portal: pt}
			p.execs = append(p.execs, ep)
			p.byIdx[i] = ep
			if pt.descIdx >= 0 {
				p.descFor[pt.descIdx] = ep
			}
		case 'C':
			d, err := wire.DecodeDescribe(m.body)
			if err != nil {
				return nil
			}
			if d.Kind == 'S' {
				if st := lookup(d.Name); st != nil && st.upstream {
					return nil // must also close it on the primary
				}
				p.overlay[d.Name] = nil
			}
		case 'S':
		default:
			return nil
		}
	}
	if len(p.execs) == 0 {
		return nil // prepare-only batch: let the primary answer
	}
	for i, m := range batch {
		if m.typ == 'D' && batch[i].body[0] == 'P' {
			if _, ok := p.descFor[i]; !ok {
				return nil // Describe(portal) with no Execute in this batch
			}
		}
	}

	if p.cannotServe {
		return p // allHit stays false: forward with capture
	}
	keys := make([]string, len(p.execs))
	for i, ep := range p.execs {
		keys[i] = ep.key
	}
	vals, err := s.srv.cache.MGet(context.Background(), keys)
	if err != nil {
		s.srv.C.Inc("valkey_errors")
		return nil
	}
	p.allHit = true
	for i, v := range vals {
		ep := p.execs[i]
		if v == nil {
			p.allHit = false
			continue
		}
		e, ok := cache.Decode(v)
		if !ok || (ep.portal.descIdx >= 0 && e.RowDesc == nil) {
			p.allHit = false
			continue
		}
		ep.entry = &e
	}
	return p
}

func (s *session) extended(batch []rawMsg) error {
	start := time.Now()
	p := s.planBatch(batch)
	if p != nil && p.allHit {
		return s.serveLocal(batch, p, start)
	}
	if p != nil {
		// If another session is already running every missing statement on
		// the primary, wait and share its result instead of piling on.
		var waits []*execPlan
		all := !p.cannotServe
		for _, ep := range p.execs {
			if ep.entry != nil {
				continue
			}
			f := s.srv.peekFlight(ep.key)
			if f == nil {
				all = false
				break
			}
			ep.waitOn = f
			waits = append(waits, ep)
		}
		if all && len(waits) > 0 && waitFlights(waits) {
			s.srv.C.Add("coalesced", int64(len(waits)))
			return s.serveLocal(batch, p, start)
		}
		// The peek above and joinFlight are not atomic, so a burst of
		// sessions can all see no flight and then find one here. A session
		// that leads nothing shares those results too, instead of running
		// the query again. It never waits while leading, so no two sessions
		// can wait on each other.
		waits, leads := waits[:0], false
		for _, ep := range p.execs {
			if ep.entry != nil {
				continue
			}
			if f, leader := s.srv.joinFlight(ep.key); leader {
				ep.lead, leads = f, true
			} else {
				ep.waitOn = f
				waits = append(waits, ep)
			}
		}
		if !leads && !p.cannotServe && len(waits) > 0 && waitFlights(waits) {
			s.srv.C.Add("coalesced", int64(len(waits)))
			return s.serveLocal(batch, p, start)
		}
		for _, ep := range p.execs {
			if ep.entry == nil {
				s.srv.C.Inc("misses")
			}
		}
		defer func() {
			for _, ep := range p.execs {
				if ep.lead != nil {
					s.srv.finishFlight(ep.key, ep.lead)
				}
			}
		}()
	}
	return s.forward(batch, p)
}

// waitFlights fills each exec from the flight it waits on. It reports false,
// with every entry cleared, if any result is missing or not shareable.
func waitFlights(waits []*execPlan) bool {
	for _, ep := range waits {
		e := ep.waitOn.wait()
		if e == nil || (ep.portal.descIdx >= 0 && e.RowDesc == nil) {
			for _, w := range waits {
				w.entry = nil
			}
			return false
		}
		ep.entry = e
	}
	return true
}

func (s *session) serveLocal(batch []rawMsg, p *plan, start time.Time) error {
	for i, m := range batch {
		switch m.typ {
		case 'P':
			s.cw.Write([]byte{'1', 0, 0, 0, 4})
		case 'B':
			s.cw.Write([]byte{'2', 0, 0, 0, 4})
		case 'D':
			if m.body[0] == 'S' {
				s.cw.Write(p.stmtDesc[i])
			} else {
				s.cw.Write(p.descFor[i].entry.RowDesc)
			}
		case 'E':
			e := p.byIdx[i].entry
			s.cw.Write(e.Rows)
			s.cw.Write(e.Done)
		case 'C':
			s.cw.Write([]byte{'3', 0, 0, 0, 4})
		case 'S':
			s.cw.Write(wire.ReadyForQuery('I'))
		}
	}
	for name, st := range p.overlay {
		if st == nil {
			delete(s.stmts, name)
		} else {
			s.stmts[name] = st // upstream=false: replayed lazily if ever needed there
		}
	}
	s.srv.C.Add("hits", int64(len(p.execs)))
	s.srv.HitLat.Observe(time.Since(start))
	return s.cw.Flush()
}

// forward sends the batch to the primary, relays every response, and
// captures results for cacheable Executes when the plan allows it.
func (s *session) forward(batch []rawMsg, p *plan) error {
	// Statements served locally earlier exist only in our registry; prepare
	// them on the primary before anything there refers to them.
	if err := s.materialize(false); err != nil { // named statements; the unnamed one is injected below
		return err
	}
	var injected []*stmt // marked upstream only when their ParseComplete arrives
	var out []rawMsg
	parsedHere := map[string]bool{}
	need := func(name string) error {
		if parsedHere[name] {
			return nil
		}
		st := s.stmts[name]
		if st == nil || st.upstream {
			return nil
		}
		parsedHere[name] = true
		injected = append(injected, st)
		out = append(out, rawMsg{'P', wire.EncodeParse(wire.Parse{Name: name, SQL: st.sql, ParamOIDs: st.oids})})
		return nil
	}
	for _, m := range batch {
		switch m.typ {
		case 'P':
			if ps, err := wire.DecodeParse(m.body); err == nil {
				parsedHere[ps.Name] = true
			}
		case 'B':
			if b, err := wire.DecodeBind(m.body); err == nil {
				if err := need(b.Stmt); err != nil {
					return err
				}
			}
		case 'D':
			if d, err := wire.DecodeDescribe(m.body); err == nil && d.Kind == 'S' {
				if err := need(d.Name); err != nil {
					return err
				}
			}
		}
	}
	out = append(out, batch...)
	// Write while reading: a large pipeline can fill both socket buffers.
	werr := make(chan error, 1)
	go func() {
		for _, m := range out {
			if err := wire.WriteMsg(s.uw, m.typ, m.body); err != nil {
				werr <- err
				return
			}
		}
		werr <- s.uw.Flush()
	}()
	inject := len(injected)
	flushEnd := batch[len(batch)-1].typ == 'H'

	fill := p != nil
	var (
		reqIdx    int
		errored   bool
		portals   = map[string]*stmt{}
		descRow   = map[string][]byte{}
		rows      []byte
		size      int
		tooLarge  bool
		pendingPD []byte
		executed  []*analyze.Analysis
	)
	relay := func(typ byte, b []byte) error { return wire.WriteMsg(s.cw, typ, b) }

	for {
		if flushEnd && inject == 0 && (errored || reqIdx >= len(batch)-1) {
			// Every request before the Flush is answered (after an error the
			// primary answers nothing more until Sync).
			if err := <-werr; err != nil {
				return err
			}
			for _, a := range executed {
				if a.Kind == analyze.KindSet {
					s.noCache = true // may still roll back with the implicit transaction
				} else {
					s.effects(a)
				}
			}
			s.unsynced = true
			return s.cw.Flush()
		}
		typ, b, err := wire.ReadMsg(s.ur)
		if err != nil {
			return err
		}
		if inject > 0 && typ == '1' {
			injected[len(injected)-inject].upstream = true
			inject--
			continue
		}
		switch typ {
		case 'N', 'A':
			if err := relay(typ, b); err != nil {
				return err
			}
			continue
		case 'S':
			s.onParamStatus(b)
			if err := relay(typ, b); err != nil {
				return err
			}
			continue
		case 'E':
			inject = 0
			errored, fill = true, false
			if err := relay(typ, b); err != nil {
				return err
			}
			continue
		case 'G', 'H', 'W':
			if err := <-werr; err != nil { // the writer must be done with s.uw first
				return err
			}
			_ = relay(typ, b)
			s.srv.C.Inc("passthrough:copy")
			return errPassthrough
		case 'Z':
			if err := <-werr; err != nil {
				return err
			}
			s.tx = b[0]
			s.unsynced = false
			if err := relay(typ, b); err != nil {
				return err
			}
			var hasSet, hasTxn bool
			for _, a := range executed {
				hasSet = hasSet || a.Kind == analyze.KindSet
				hasTxn = hasTxn || a.Kind == analyze.KindTxn
			}
			if hasSet && (errored || hasTxn) {
				// We can't tell which SETs took effect (an error, or a
				// BEGIN ... ROLLBACK inside the same pipeline).
				s.noCache = true
			}
			var fills []*execPlan
			if fill && !errored && s.tx == 'I' {
				for _, ep := range p.execs {
					if ep.entry == nil && ep.captured {
						e := cache.Entry{RowDesc: ep.capRowDesc, Rows: ep.capRows, Done: ep.capDone}
						ep.entry = &e
						fills = append(fills, ep)
						if ep.lead != nil {
							ep.lead.entry = &e
						}
					}
				}
			}
			if p != nil { // release coalescing waiters before our own client flush
				for _, ep := range p.execs {
					if ep.lead != nil {
						s.srv.finishFlight(ep.key, ep.lead)
					}
				}
			}
			if err := s.cw.Flush(); err != nil {
				return err
			}
			for _, ep := range fills {
				s.fill(ep.key, *ep.entry)
			}
			for _, a := range executed {
				s.effects(a)
			}
			return s.settle()
		}
		if errored || reqIdx >= len(batch) {
			if err := relay(typ, b); err != nil {
				return err
			}
			continue
		}
		req := batch[reqIdx]
		switch req.typ {
		case 'P':
			if typ == '1' {
				if ps, err := wire.DecodeParse(req.body); err == nil {
					s.stmts[ps.Name] = &stmt{sql: ps.SQL, oids: ps.ParamOIDs, a: s.srv.an.Analyze(ps.SQL), upstream: true}
				}
			}
			reqIdx++
		case 'B':
			if bd, err := wire.DecodeBind(req.body); err == nil {
				portals[bd.Portal] = s.stmts[bd.Stmt]
				delete(descRow, bd.Portal) // a new Bind replaces the portal
			}
			reqIdx++
		case 'D':
			d, _ := wire.DecodeDescribe(req.body)
			if typ == 't' {
				pendingPD = wire.AppendMsg(nil, typ, b)
				break
			}
			if d.Kind == 'S' {
				if st := s.stmts[d.Name]; st != nil {
					st.paramDesc, st.rowDesc = pendingPD, wire.AppendMsg(nil, typ, b)
				}
			} else {
				descRow[d.Name] = wire.AppendMsg(nil, typ, b)
			}
			pendingPD = nil
			reqIdx++
		case 'E':
			ex, _ := wire.DecodeExecute(req.body)
			switch typ {
			case 'D':
				if fill && !tooLarge {
					size += len(b) + 5
					if size > s.srv.cache.MaxValue() {
						tooLarge = true
						rows = nil
						s.srv.C.Inc("fill_too_large")
					} else {
						rows = wire.AppendMsg(rows, typ, b)
					}
				}
			case 'C', 'I', 's':
				if st := portals[ex.Portal]; st != nil {
					executed = append(executed, st.a)
				} else {
					executed = append(executed, &analyze.Analysis{Kind: analyze.KindOther, WritesAll: true})
				}
				if ep := p.lookupExec(reqIdx); ep != nil && typ == 'C' && !tooLarge {
					ep.captured, ep.capRows, ep.capDone, ep.capRowDesc = true, rows, wire.AppendMsg(nil, typ, b), descRow[ex.Portal]
				}
				rows, size, tooLarge = nil, 0, false
				reqIdx++
			}
		case 'C':
			if d, err := wire.DecodeDescribe(req.body); err == nil && d.Kind == 'S' && typ == '3' {
				delete(s.stmts, d.Name)
			}
			reqIdx++
		case 'S':
			reqIdx++
		}
		if err := relay(typ, b); err != nil {
			return err
		}
	}
}

func (p *plan) lookupExec(idx int) *execPlan {
	if p == nil {
		return nil
	}
	return p.byIdx[idx]
}

// connectUpstreamPassword authenticates the client with a password over the
// client's TLS session, then opens the primary connection itself (full SCRAM,
// including SCRAM-SHA-256-PLUS channel binding to the primary's certificate).
// This is the PgBouncer model; it works with default client settings, where
// relaying SCRAM end-to-end would need clients to set channel_binding=disable.
func (s *session) connectUpstreamPassword(params map[string]string) error {
	if err := wire.WriteMsg(s.cw, 'R', binary.BigEndian.AppendUint32(nil, 3)); err != nil { // AuthenticationCleartextPassword
		return err
	}
	if err := s.cw.Flush(); err != nil {
		return err
	}
	typ, body, err := wire.ReadMsgLimit(s.cr, wire.MaxAuthMsg)
	if err != nil {
		return err
	}
	if typ != 'p' {
		return errors.New("expected password message")
	}
	password := strings.TrimRight(string(body), "\x00")

	host, port, err := net.SplitHostPort(s.srv.cfg.Upstream)
	if err != nil {
		return err
	}
	cfg, err := pgconn.ParseConfig(fmt.Sprintf("host=%s port=%s sslmode=disable connect_timeout=10", host, port))
	if err != nil {
		return err
	}
	cfg.User, cfg.Password, cfg.Database = s.user, password, s.db
	cfg.TLSConfig, cfg.Fallbacks = s.srv.cfg.UpstreamTLS, nil
	cfg.MaxProtocolVersion = "3.0" // we relay raw 3.0 messages to the client
	cfg.RuntimeParams = map[string]string{}
	for k, v := range params {
		if k != "user" && k != "database" {
			cfg.RuntimeParams[k] = v
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pc, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			_ = wire.WriteMsg(s.cw, 'E', wire.ErrorResponse(pgErr.Severity, pgErr.Code, pgErr.Message)[5:])
			return errAuthRelayed
		}
		return err
	}
	if err := pc.SyncConn(ctx); err != nil {
		pc.Close(ctx)
		return err
	}
	h, err := pc.Hijack()
	if err != nil {
		return err
	}
	s.uc = h.Conn
	s.ur = bufio.NewReaderSize(h.Conn, 64<<10)
	s.uw = bufio.NewWriterSize(h.Conn, 64<<10)
	_ = wire.WriteMsg(s.cw, 'R', binary.BigEndian.AppendUint32(nil, 0)) // AuthenticationOk
	for k, v := range h.ParameterStatuses {
		b := append(append(append([]byte(k), 0), v...), 0)
		s.onParamStatus(b)
		_ = wire.WriteMsg(s.cw, 'S', b)
	}
	key := binary.BigEndian.AppendUint32(nil, h.PID)
	key = append(key, h.SecretKey...)
	_ = wire.WriteMsg(s.cw, 'K', key) // cancel requests go to the primary with its own key
	s.tx = h.TxStatus
	_ = wire.WriteMsg(s.cw, 'Z', []byte{h.TxStatus})
	return s.cw.Flush()
}

// markNoCache stops caching for the rest of the session and records why,
// so operators can see what makes sessions uncacheable.
func (s *session) markNoCache(reason string) {
	if !s.noCache {
		s.srv.C.Inc("session_uncacheable_by:" + reason)
	}
	s.noCache = true
}

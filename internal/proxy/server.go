// Package proxy is a PostgreSQL wire-protocol proxy that answers cacheable
// reads from Valkey and forwards everything else to the primary.
package proxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meet-bhagdev/valkey-pg/internal/analyze"
	"github.com/meet-bhagdev/valkey-pg/internal/cache"
	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
	"github.com/meet-bhagdev/valkey-pg/internal/metrics"
	"github.com/meet-bhagdev/valkey-pg/internal/wire"
)

type Config struct {
	Upstream         string      // host:port of the primary
	UpstreamTLS      *tls.Config // nil = plaintext (local testing only)
	ClientTLS        *tls.Config // nil = TLS not offered to clients
	RequireClientTLS bool
	Database         string // the database the change stream follows; others are never cached
	// ClientAuth: "password" (default) = client sends its password over TLS
	// and the proxy authenticates to the primary itself; "passthrough" = relay
	// SCRAM end to end (clients must set channel_binding=disable).
	ClientAuth string
}

type Server struct {
	cfg   Config
	an    *analyze.Analyzer
	st    *cdc.State
	cache *cache.Cache
	log   *slog.Logger

	flights sync.Map // cache key -> *flight (one primary execution per missing key)

	C        metrics.Counters
	HitLat   metrics.Histogram // proxy-side time to answer a cache hit
	Sessions atomic.Int64
}

func NewServer(cfg Config, st *cdc.State, c *cache.Cache, log *slog.Logger) *Server {
	return &Server{cfg: cfg, an: analyze.New(50000), st: st, cache: c, log: log}
}

func (srv *Server) Serve(ctx context.Context, ln net.Listener) error {
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go srv.handle(c)
	}
}

var errPassthrough = errors.New("switch to passthrough")

func (srv *Server) handle(c net.Conn) {
	defer c.Close()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	var conn net.Conn = c
	tlsOn := false
	for {
		code, body, err := wire.ReadStartup(conn)
		if err != nil {
			return
		}
		switch code {
		case wire.SSLRequestCode:
			if srv.cfg.ClientTLS == nil || tlsOn {
				if _, err := conn.Write([]byte{'N'}); err != nil {
					return
				}
				continue
			}
			if _, err := conn.Write([]byte{'S'}); err != nil {
				return
			}
			t := tls.Server(conn, srv.cfg.ClientTLS)
			if err := t.Handshake(); err != nil {
				return
			}
			conn, tlsOn = t, true
			continue
		case wire.GSSEncRequestCode:
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		case wire.CancelRequestCode:
			srv.forwardCancel(body)
			_ = conn.Close() // conn may be the TLS layer: send close_notify
			return
		}
		if code>>16 != 3 {
			_, _ = conn.Write(wire.ErrorResponse("FATAL", "0A000", "unsupported frontend protocol"))
			return
		}
		if !tlsOn && srv.cfg.RequireClientTLS {
			_, _ = conn.Write(wire.ErrorResponse("FATAL", "28000", "valkey-pg requires SSL; connect with sslmode=require"))
			return
		}
		srv.startSession(conn, code, body)
		return
	}
}

func (srv *Server) startSession(conn net.Conn, code uint32, body []byte) {
	params, order, err := wire.ParseStartupParams(body)
	if err != nil {
		return
	}
	cw := bufio.NewWriterSize(conn, 64<<10)
	// We speak protocol 3.0 to the primary; tell newer clients so.
	var unrecognized []string
	kept := order[:0:0]
	for _, k := range order {
		if strings.HasPrefix(k, "_pq_.") {
			unrecognized = append(unrecognized, k)
			delete(params, k)
			continue
		}
		kept = append(kept, k)
	}
	if code&0xffff != 0 || len(unrecognized) > 0 {
		b := binary.BigEndian.AppendUint32(nil, 0)
		b = binary.BigEndian.AppendUint32(b, uint32(len(unrecognized)))
		for _, u := range unrecognized {
			b = append(append(b, u...), 0)
		}
		_ = wire.WriteMsg(cw, 'v', b)
	}

	s := &session{
		srv: srv, cc: conn, cr: bufio.NewReaderSize(conn, 64<<10), cw: cw,
		user: params["user"], db: params["database"],
		params: map[string]string{}, sets: map[string]string{},
		stmts: map[string]*stmt{}, dirty: map[string]uint64{}, txWrites: map[string]bool{},
		tx: 'I',
	}
	if s.db == "" {
		s.db = s.user
	}
	sp := map[string]string{}
	for k, v := range params {
		if k != "application_name" && k != "user" && k != "database" {
			sp[k] = v
		}
	}
	s.startFP = fingerprint(sp)
	connect := func() error { return s.connectUpstreamPassword(params) }
	if srv.cfg.ClientAuth == "passthrough" {
		connect = func() error { return s.connectUpstream(params, kept) }
	} else if !tlsOn(conn) {
		_ = wire.WriteMsg(cw, 'E', wire.ErrorResponse("FATAL", "28000", "valkey-pg: password authentication requires SSL")[5:])
		_ = cw.Flush()
		return
	}
	if err := connect(); err != nil {
		if !errors.Is(err, errAuthRelayed) {
			srv.log.Warn("upstream connect failed", "err", err)
			_ = wire.WriteMsg(cw, 'E', wire.ErrorResponse("FATAL", "08006", "valkey-pg: could not connect to the primary")[5:])
		}
		_ = cw.Flush()
		return
	}
	defer s.uc.Close()
	_ = conn.SetDeadline(time.Time{})
	_ = s.uc.SetDeadline(time.Time{})
	srv.Sessions.Add(1)
	defer srv.Sessions.Add(-1)
	defer func() { // a bug in one session must not take down every session
		if r := recover(); r != nil {
			srv.C.Inc("session_panics")
			srv.log.Error("session panic", "panic", fmt.Sprint(r))
		}
	}()

	err = s.run()
	if errors.Is(err, errPassthrough) {
		s.passthrough(nil)
	}
}

var errAuthRelayed = errors.New("auth error relayed to client")

func (srv *Server) dialUpstream() (net.Conn, error) {
	c, err := net.DialTimeout("tcp", srv.cfg.Upstream, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	if srv.cfg.UpstreamTLS == nil {
		return c, nil
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	defer c.SetDeadline(time.Time{})
	if _, err := c.Write(wire.EncodeStartup(wire.SSLRequestCode, nil)); err != nil {
		c.Close()
		return nil, err
	}
	var resp [1]byte
	if _, err := io.ReadFull(c, resp[:]); err != nil {
		c.Close()
		return nil, err
	}
	if resp[0] != 'S' {
		c.Close()
		return nil, errors.New("primary refused SSL")
	}
	t := tls.Client(c, srv.cfg.UpstreamTLS)
	if err := t.Handshake(); err != nil {
		c.Close()
		return nil, fmt.Errorf("tls to primary: %w", err)
	}
	return t, nil
}

func (srv *Server) forwardCancel(body []byte) {
	c, err := srv.dialUpstream()
	if err != nil {
		return
	}
	defer c.Close()
	_, _ = c.Write(wire.EncodeStartup(wire.CancelRequestCode, body))
	srv.C.Inc("cancels")
}

// SelfSignedTLS returns a server TLS config with a fresh ECDSA certificate.
// Clients use sslmode=require (encrypted, not pinned). Supply real certs for verify-full.
func SelfSignedTLS(hosts ...string) (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "valkey-pg"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if h != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}, nil
}

func tlsOn(c net.Conn) bool { _, ok := c.(*tls.Conn); return ok }

// flight is one in-progress execution on the primary for a cache key. Other
// sessions that miss the same key wait for it instead of running the query
// again. Same key means same table generations, so the shared result is
// exactly as fresh as a cache hit would be.
type flight struct {
	done  chan struct{}
	once  sync.Once
	entry *cache.Entry // set by the leader before done is closed; nil = not shareable
}

func (srv *Server) joinFlight(key string) (*flight, bool) {
	f := &flight{done: make(chan struct{})}
	if v, loaded := srv.flights.LoadOrStore(key, f); loaded {
		return v.(*flight), false
	}
	return f, true
}

func (srv *Server) peekFlight(key string) *flight {
	if v, ok := srv.flights.Load(key); ok {
		return v.(*flight)
	}
	return nil
}

func (srv *Server) finishFlight(key string, f *flight) {
	f.once.Do(func() {
		srv.flights.CompareAndDelete(key, f)
		close(f.done)
	})
}

func (f *flight) wait() *cache.Entry {
	select {
	case <-f.done:
		return f.entry
	case <-time.After(30 * time.Second):
		return nil
	}
}

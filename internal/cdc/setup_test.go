package cdc

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestClassify(t *testing.T) {
	pg := func(code, msg string) error { return &pgconn.PgError{Code: code, Message: msg} }
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"wal_level check", serverProblem("replica", 160004), BlockerWalLevel},
		{"old server", serverProblem("logical", 130012), BlockerVersion},
		{"slot needs wal_level", fmt.Errorf("create slot: %w", pg("55000", "logical decoding requires wal_level >= logical")), BlockerWalLevel},
		{"other 55000", pg("55000", "object not in prerequisite state"), ""},
		{"slots exhausted", fmt.Errorf("create slot: %w", pg("53400", "all replication slots are in use")), BlockerSlots},
		{"wal senders exhausted", pg("53300", "number of requested standby connections exceeds max_wal_senders (currently 10)"), BlockerSlots},
		{"too many clients", pg("53300", "sorry, too many clients already"), ""},
		{"bad password", fmt.Errorf("meta connect: %w", pg("28P01", "password authentication failed for user \"app\"")), BlockerAuth},
		{"pg_hba", pg("28000", "no pg_hba.conf entry for host"), BlockerAuth},
		{"no database", pg("3D000", "database \"shop\" does not exist"), BlockerDatabase},
		{"replication privilege", privilegeError(BlockerReplication, fmt.Errorf("replication connect: %w", pg("42501", "permission denied to start WAL sender"))), BlockerReplication},
		{"create privilege", privilegeError(BlockerCreate, fmt.Errorf("create publication: %w", pg("42501", "permission denied for database shop"))), BlockerCreate},
		{"42501 elsewhere", pg("42501", "permission denied for table t"), ""},
		{"privilegeError keeps others", privilegeError(BlockerCreate, pg("40001", "serialization failure")), ""},
		{"unknown CA", fmt.Errorf("tls error: %w", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), BlockerTLS},
		{"host mismatch", fmt.Errorf("tls error: %w", x509.HostnameError{Host: "db.example.com", Certificate: &x509.Certificate{}}), BlockerTLS},
		{"no TLS on server", errors.New("server refused TLS connection"), BlockerTLS},
		{"dns", &net.DNSError{Err: "no such host", Name: "db.example.com"}, BlockerUnreachable},
		{"dial", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}, BlockerUnreachable},
		{"read reset", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, ""},
		{"stream ended", errors.New("receive: unexpected EOF"), ""},
	}
	for _, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("%s: Classify(%v) = %q, want %q", c.name, c.err, got, c.want)
		}
	}
}

func TestServerProblem(t *testing.T) {
	if err := serverProblem("logical", 140000); err != nil {
		t.Errorf("14.0 with wal_level=logical: %v", err)
	}
	if err := serverProblem("logical", 180001); err != nil {
		t.Errorf("18.1 with wal_level=logical: %v", err)
	}
	err := serverProblem("replica", 170002)
	if err == nil || !strings.Contains(err.Error(), "wal_level=replica") || !strings.Contains(err.Error(), "rds.logical_replication=1") {
		t.Errorf("wal_level=replica: %v", err)
	}
	if err := serverProblem("logical", 130008); err == nil || !strings.Contains(err.Error(), "13.8") {
		t.Errorf("13.8: %v", err)
	}
}

func TestEveryBlockerHasAHint(t *testing.T) {
	for _, b := range []string{BlockerWalLevel, BlockerVersion, BlockerReplication, BlockerCreate, BlockerAuth,
		BlockerTLS, BlockerDatabase, BlockerSlots, BlockerUnreachable} {
		if Hint(b) == "" {
			t.Errorf("no hint for %s", b)
		}
	}
	// The hints are generic: RDS appears only as one case among others.
	for b, h := range hints {
		if strings.Contains(h, "RDS") && !strings.Contains(h, "on RDS and Aurora") {
			t.Errorf("hint for %s assumes RDS: %s", b, h)
		}
	}
}

func TestStateBlocker(t *testing.T) {
	s := NewState()
	if s.Blocker() != "" {
		t.Fatal("fresh state has a blocker")
	}
	s.setBlocker(BlockerWalLevel)
	if s.Blocker() != BlockerWalLevel {
		t.Fatalf("blocker %q", s.Blocker())
	}
	s.setBlocker("")
	if s.Blocker() != "" {
		t.Fatalf("blocker not cleared: %q", s.Blocker())
	}
}

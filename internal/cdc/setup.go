package cdc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Blockers name setup problems on the primary that stop the change stream
// until someone fixes them. The status endpoint reports only these codes,
// never error text.
const (
	BlockerWalLevel    = "wal_level"
	BlockerVersion     = "pg_version"
	BlockerReplication = "replication_privilege"
	BlockerCreate      = "create_privilege"
	BlockerAuth        = "auth"
	BlockerTLS         = "tls"
	BlockerDatabase    = "database"
	BlockerSlots       = "replication_slots"
	BlockerUnreachable = "unreachable"
)

var hints = map[string]string{
	BlockerWalLevel:    "turn on logical replication (wal_level=logical, then restart PostgreSQL; on RDS and Aurora set rds.logical_replication=1 and reboot the writer)",
	BlockerVersion:     "valkey-pg needs PostgreSQL 14 or later",
	BlockerReplication: "give the role the REPLICATION attribute (ALTER ROLE <role> REPLICATION; on RDS and Aurora GRANT rds_replication TO <role>)",
	BlockerCreate:      "let the role create the publication (GRANT CREATE ON DATABASE <db> TO <role>)",
	BlockerAuth:        "the primary rejected the role: check username and password in the database secret, and that pg_hba.conf or the provider's access rules admit it from the proxy host",
	BlockerTLS:         "the primary's certificate did not verify (verify-full): pass the CA bundle that signed it with --upstream-ca, or system for a public CA, and use a host name the certificate names",
	BlockerDatabase:    "the database does not exist on the primary: check --db",
	BlockerSlots:       "the primary has no free replication slot or WAL sender: raise max_replication_slots and max_wal_senders (each valkey-pg proxy holds one of each while connected)",
	BlockerUnreachable: "the proxy host can't reach the primary: allow TCP to the primary's port from the proxy's security group (or, for a database outside the VPC, from the subnet's NAT address) and check DNS and routes",
}

// Hint is the fix for a blocker, phrased for an operator.
func Hint(blocker string) string { return hints[blocker] }

// setupError is a problem on the primary that retrying won't fix.
type setupError struct {
	blocker string
	err     error
}

func (e *setupError) Error() string {
	return fmt.Sprintf("%v (fix: %s)", e.err, Hint(e.blocker))
}

func (e *setupError) Unwrap() error { return e.err }

func blocked(blocker string, err error) error { return &setupError{blocker: blocker, err: err} }

// Classify maps a change-stream error to a blocker, or "" when it may be
// transient (a dropped connection, a restart, a timeout mid-stream).
func Classify(err error) string {
	if err == nil {
		return ""
	}
	var se *setupError
	if errors.As(err, &se) {
		return se.blocker
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case pe.Code == "28P01" || pe.Code == "28000":
			return BlockerAuth
		case pe.Code == "3D000":
			return BlockerDatabase
		case pe.Code == "55000" && strings.Contains(pe.Message, "wal_level"):
			return BlockerWalLevel
		case pe.Code == "53400" || (pe.Code == "53300" && strings.Contains(pe.Message, "wal_senders")):
			return BlockerSlots
		}
		return ""
	}
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ci x509.CertificateInvalidError
	if errors.As(err, &cv) || errors.As(err, &ua) || errors.As(err, &he) || errors.As(err, &ci) ||
		strings.Contains(err.Error(), "server refused TLS connection") {
		return BlockerTLS
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial") {
		return BlockerUnreachable
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) && strings.Contains(err.Error(), "timeout") {
		return BlockerUnreachable
	}
	return ""
}

// checkServer stops early, with a fix, on a primary that can't feed the
// change stream: too old for pgoutput messages, or logical replication off.
func checkServer(ctx context.Context, c *pgx.Conn) error {
	var walLevel string
	var version int
	if err := c.QueryRow(ctx, `SELECT current_setting('wal_level'), current_setting('server_version_num')::int`).Scan(&walLevel, &version); err != nil {
		return fmt.Errorf("read server settings: %w", err)
	}
	return serverProblem(walLevel, version)
}

func serverProblem(walLevel string, version int) error {
	if version < 140000 {
		return blocked(BlockerVersion, fmt.Errorf("the primary runs PostgreSQL %d.%d", version/10000, version%10000))
	}
	if walLevel != "logical" {
		return blocked(BlockerWalLevel, fmt.Errorf("logical replication is off on the primary (wal_level=%s)", walLevel))
	}
	return nil
}

// privilegeError marks a permission failure at a known step as a blocker.
func privilegeError(blocker string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42501" {
		return blocked(blocker, err)
	}
	return err
}

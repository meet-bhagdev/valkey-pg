package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/meet-bhagdev/valkey-pg/internal/cache"
	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
	"github.com/meet-bhagdev/valkey-pg/internal/proxy"
)

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:5432", "client listen address (the replica endpoint)")
	upstream := fs.String("upstream", "", "primary host:port")
	upTLS := fs.String("upstream-tls", "verify-full", "verify-full | disable (disable is for local testing only)")
	caFile := fs.String("upstream-ca", "", "PEM bundle that signed the primary's certificate (the RDS global bundle on RDS and Aurora), or system for the host's roots (default system)")
	dbName := fs.String("db", "postgres", "database the change stream follows")
	dbUser := fs.String("db-user", "", "role used for the change stream and catalog (needs REPLICATION, or rds_replication on RDS and Aurora, and CREATE on the database)")
	dbPass := fs.String("db-password-env", "VALKEY_PG_DB_PASSWORD", "env var holding the db password")
	dbSecret := fs.String("db-secret-arn", "", "Secrets Manager secret {username,password} (overrides db-user/password)")
	vkAddr := fs.String("valkey", "127.0.0.1:6379", "Valkey host:port")
	vkTLS := fs.Bool("valkey-tls", false, "use TLS to Valkey")
	vkUser := fs.String("valkey-user", "", "Valkey ACL user")
	vkPass := fs.String("valkey-password-env", "VALKEY_PG_VALKEY_PASSWORD", "env var holding the Valkey password/auth token")
	vkSecret := fs.String("valkey-secret-arn", "", "Secrets Manager secret {password} for Valkey (overrides env)")
	ttl := fs.Duration("ttl", 10*time.Minute, "backstop TTL for every cached result")
	maxVal := fs.Int("max-value-bytes", 1<<20, "results larger than this are not cached")
	pub := fs.String("publication", "valkey_pg_pub", "publication name on the primary")
	maxStale := fs.Duration("max-staleness", 0, "coalesce invalidations per table to at most one per window (0 = invalidate on every commit)")
	l1mb := fs.Int("l1-mb", 0, "optional in-process cache tier in MB (0 = Valkey only)")
	status := fs.String("status-listen", "127.0.0.1:9187", "status/metrics HTTP address")
	clientTLS := fs.String("client-tls", "self-signed", "self-signed | off | cert.pem,key.pem")
	requireTLS := fs.Bool("require-client-tls", true, "reject clients that do not use SSL")
	clientAuth := fs.String("client-auth", "password", "password (client password over TLS, proxy does SCRAM to the primary) | passthrough (relay SCRAM; clients need channel_binding=disable)")
	exclude := fs.String("exclude-tables", "", "comma-separated table names never to cache")
	region := fs.String("region", os.Getenv("AWS_REGION"), "AWS region for Secrets Manager")
	ddlTrigger := fs.Bool("install-ddl-trigger", true, "install the DDL event trigger if the role can (superuser, or rds_superuser on RDS); false only uses one installed with valkey-pg install-ddl-trigger")
	_ = fs.Parse(args)
	if *upstream == "" {
		return errors.New("--upstream is required")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	user, pass := *dbUser, os.Getenv(*dbPass)
	if *dbSecret != "" {
		sec, err := getSecretJSON(ctx, *region, *dbSecret)
		if err != nil {
			return fmt.Errorf("db secret: %w", err)
		}
		user, pass = sec["username"], sec["password"]
	}
	vpass := os.Getenv(*vkPass)
	if *vkSecret != "" {
		sec, err := getSecretJSON(ctx, *region, *vkSecret)
		if err != nil {
			return fmt.Errorf("valkey secret: %w", err)
		}
		vpass = sec["password"]
	}

	host, portStr, err := net.SplitHostPort(*upstream)
	if err != nil {
		return err
	}
	port, _ := strconv.Atoi(portStr)
	upstreamTLS, err := upstreamTLSConfig(*upTLS, host, *caFile)
	if err != nil {
		return err
	}
	if upstreamTLS == nil {
		log.Warn("upstream TLS disabled: local testing only")
	}

	st := cdc.NewState()
	st.MaxStaleness = *maxStale
	ex := map[string]bool{}
	for _, t := range strings.Split(*exclude, ",") {
		if t = strings.TrimSpace(t); t != "" {
			ex[t] = true
		}
	}
	runner := &cdc.Runner{
		Cfg: cdc.PGConfig{Host: host, Port: port, User: user, Password: pass, Database: *dbName, TLS: upstreamTLS},
		Pub: *pub, St: st, Log: log, Exclude: ex, SkipDDLTrigger: !*ddlTrigger,
	}
	if *dbSecret != "" { // re-read on every reconnect so secret rotation works
		runner.Credentials = func(ctx context.Context) (string, string, error) {
			sec, err := getSecretJSON(ctx, *region, *dbSecret)
			if err != nil {
				return "", "", err
			}
			return sec["username"], sec["password"], nil
		}
	}

	var vtls *tls.Config
	if *vkTLS {
		vh, _, _ := net.SplitHostPort(*vkAddr)
		vtls = &tls.Config{ServerName: vh, MinVersion: tls.VersionTLS12}
	}
	c, err := cache.New(cache.Config{Addr: *vkAddr, Username: *vkUser, Password: vpass, TLS: vtls, TTL: *ttl, MaxValue: *maxVal, L1Bytes: *l1mb << 20})
	if err != nil {
		return fmt.Errorf("valkey: %w", err)
	}
	defer c.Close()
	if err := c.Ping(ctx); err != nil {
		return fmt.Errorf("valkey ping: %w", err)
	}

	var ctls *tls.Config
	switch {
	case *clientTLS == "off":
	case *clientTLS == "self-signed":
		h, _, _ := net.SplitHostPort(*listen)
		ctls, err = proxy.SelfSignedTLS(h, "localhost")
		if err != nil {
			return err
		}
	default:
		parts := strings.SplitN(*clientTLS, ",", 2)
		if len(parts) != 2 {
			return errors.New("--client-tls must be self-signed, off, or cert.pem,key.pem")
		}
		cert, err := tls.LoadX509KeyPair(parts[0], parts[1])
		if err != nil {
			return err
		}
		ctls = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}
	if ctls == nil && *requireTLS {
		return errors.New("--require-client-tls needs --client-tls")
	}

	srv := proxy.NewServer(proxy.Config{Upstream: *upstream, UpstreamTLS: upstreamTLS, ClientTLS: ctls, RequireClientTLS: *requireTLS, Database: *dbName, ClientAuth: *clientAuth}, st, c, log)
	go runner.Run(ctx)
	go serveStatus(ctx, *status, srv, st, c, log)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Info("valkey-pg serving", "listen", *listen, "upstream", *upstream, "valkey", *vkAddr, "ttl", ttl.String(), "max_staleness", maxStale.String(), "l1_mb", *l1mb)
	return srv.Serve(ctx, ln)
}

type statusDoc struct {
	Ready          bool             `json:"ready"`
	Sessions       int64            `json:"sessions"`
	Counters       map[string]int64 `json:"counters"`
	CDC            map[string]int64 `json:"cdc"`
	AppliedLSN     string           `json:"applied_lsn"`
	LastCommitAgo  float64          `json:"last_commit_age_s"`
	CDCLag         any              `json:"cdc_lag"`
	CDCBlocker     string           `json:"cdc_blocker,omitempty"`
	HitLatency     any              `json:"hit_latency"`
	TablesKnown    int              `json:"tables_known"`
	TablesCachable int              `json:"tables_cacheable"`
	ValkeyMemory   string           `json:"valkey_used_memory"`
	L1Hits         int64            `json:"l1_hits"`
	MaxStalenessMs int64            `json:"max_staleness_ms"`
	DDLTrigger     bool             `json:"ddl_trigger"`
	Degraded       []string         `json:"degraded,omitempty"`
	Time           time.Time        `json:"time"`
}

func serveStatus(ctx context.Context, addr string, srv *proxy.Server, st *cdc.State, c *cache.Cache, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		total, cacheable := st.CatalogSize()
		d := statusDoc{
			Ready: st.Ready(), Sessions: srv.Sessions.Load(), Counters: srv.C.Snapshot(), CDC: st.C.Snapshot(),
			AppliedLSN: fmt.Sprintf("%X/%X", st.Applied()>>32, uint32(st.Applied())),
			CDCLag:     st.Lag.Snapshot().Summary(), HitLatency: srv.HitLat.Snapshot().Summary(),
			TablesKnown: total, TablesCachable: cacheable, Time: time.Now(),
			L1Hits: c.L1Hits.Load(), MaxStalenessMs: st.MaxStaleness.Milliseconds(),
			DDLTrigger: st.DDLTrigger(),
		}
		if st.Ready() && !d.DDLTrigger {
			d.Degraded = append(d.Degraded, "no DDL event trigger: schema changes found by polling every "+cdc.CatalogEveryDegraded.String())
		}
		if !d.Ready {
			d.CDCBlocker = st.Blocker()
		}
		if t := st.LastCommit(); !t.IsZero() {
			d.LastCommitAgo = time.Since(t).Seconds()
		}
		ictx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
		defer cancel()
		if info, err := c.Info(ictx, "memory"); err == nil {
			for _, l := range strings.Split(info, "\n") {
				if strings.HasPrefix(l, "used_memory_human:") {
					d.ValkeyMemory = strings.TrimSpace(strings.TrimPrefix(l, "used_memory_human:"))
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(d)
	})
	hs := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); hs.Close() }()
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("status server", "err", err)
	}
}

func upstreamTLSConfig(mode, host, caFile string) (*tls.Config, error) {
	switch mode {
	case "disable":
		return nil, nil
	case "verify-full":
	default:
		return nil, fmt.Errorf("unknown upstream-tls mode %q", mode)
	}
	t := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if caFile != "" && caFile != "system" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("no certificates in --upstream-ca")
		}
		t.RootCAs = pool
	}
	return t, nil
}

package main

// Source kinds for valkey-pg add: an RDS for PostgreSQL DB instance, an Aurora
// PostgreSQL DB cluster, or any other PostgreSQL the proxy subnet can reach.

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2t "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdst "github.com/aws/aws-sdk-go-v2/service/rds/types"
)

type sourceKind string

const (
	kindRDSInstance   sourceKind = "rds-instance"
	kindAuroraCluster sourceKind = "aurora-cluster"
	kindUpstream      sourceKind = "upstream"
)

// Tags beyond the original set. A replica without valkey-pg-source-kind is an
// RDS DB instance replica, so replicas added before these tags existed keep working.
const (
	tagKind     = "valkey-pg-source-kind"
	tagSourceSG = "valkey-pg-source-sg"
)

var (
	subnetRe       = regexp.MustCompile(`^subnet-[0-9a-f]{8,17}$`)
	upstreamHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

const maxCABytes = 1 << 20

// addOpts are the valkey-pg add flags.
type addOpts struct {
	source, upstream, name, dbSecret, dbName  string
	nodeType, vkVersion, proxyType, clientSGs string
	bucket, binary, image                     string
	subnetID, sourceSG, upstreamCA            string
	maxStale, ttl                             time.Duration
	l1mb                                      int
	yes, allowReboot                          bool
	region                                    string

	imageSet, binarySet bool // named on the command line

	// set by validate for --upstream
	upHost string
	upPort int32
	caPEM  []byte // --upstream-ca file contents; nil for system roots

	pinned string // --image resolved to repository@sha256:<digest>; "" uploads --binary
}

// validate checks every flag that can reach user-data, a tag or a shell
// before any AWS call, and fills in defaults that need no AWS call.
func (o *addOpts) validate() error {
	switch {
	case o.source == "" && o.upstream == "":
		return errors.New("--source or --upstream is required")
	case o.source != "" && o.upstream != "":
		return errors.New("use --source for RDS or Aurora, or --upstream for any other PostgreSQL, not both")
	}
	if o.source != "" {
		for _, f := range []struct{ flag, val string }{{"--subnet-id", o.subnetID}, {"--source-sg", o.sourceSG}, {"--upstream-ca", o.upstreamCA}} {
			if f.val != "" {
				return fmt.Errorf("%s only applies with --upstream (with --source, valkey-pg reads it from RDS)", f.flag)
			}
		}
		if o.name == "" {
			o.name = o.source + "-valkey"
		}
	} else if o.name == "" {
		return errors.New("--name is required with --upstream")
	}
	if !nameRe.MatchString(o.name) {
		return fmt.Errorf("--name must match %s", nameRe)
	}
	checks := []struct {
		what, val string
		re        *regexp.Regexp
	}{{"--node-type", o.nodeType, typeRe}, {"--proxy-instance-type", o.proxyType, typeRe}}
	if o.source != "" {
		checks = append([]struct {
			what, val string
			re        *regexp.Regexp
		}{{"--source", o.source, dbInstRe}}, checks...)
	}
	for _, v := range checks {
		if err := check(v.what, v.val, v.re); err != nil {
			return err
		}
	}
	if o.upstream != "" {
		host, port, err := splitUpstream(o.upstream)
		if err != nil {
			return err
		}
		o.upHost, o.upPort = host, port
		for _, f := range []struct{ flag, val string }{{"--subnet-id", o.subnetID}, {"--db", o.dbName}, {"--db-secret-arn", o.dbSecret}} {
			if f.val == "" {
				return fmt.Errorf("%s is required with --upstream", f.flag)
			}
		}
		if err := check("--subnet-id", o.subnetID, subnetRe); err != nil {
			return err
		}
		if o.sourceSG != "" {
			if err := check("--source-sg", o.sourceSG, sgRe); err != nil {
				return err
			}
		} else if o.clientSGs == "" {
			return errors.New("--client-sg is required with --upstream unless --source-sg is given")
		}
		if o.upstreamCA == "" {
			o.upstreamCA = "system"
		}
		if o.upstreamCA != "system" {
			if o.caPEM, err = loadCA(o.upstreamCA); err != nil {
				return err
			}
		}
	}
	if o.dbName != "" {
		if err := check("--db", o.dbName, identRe); err != nil {
			return err
		}
	}
	if o.dbSecret != "" {
		if err := check("--db-secret-arn", o.dbSecret, secretArnRe); err != nil {
			return err
		}
	}
	for _, g := range splitNonEmpty(o.clientSGs) {
		if err := check("--client-sg", g, sgRe); err != nil {
			return err
		}
	}
	return o.imageMode()
}

// splitUpstream parses --upstream host:port. The pair also becomes the
// valkey-pg-source tag, so it must fit a tag value (256 characters).
func splitUpstream(s string) (string, int32, error) {
	host, ps, err := net.SplitHostPort(s)
	if err != nil {
		return "", 0, fmt.Errorf("--upstream must be host:port: %w", err)
	}
	if !upstreamHostRe.MatchString(host) || len(s) > 256 {
		return "", 0, fmt.Errorf("invalid --upstream host %q (a DNS name or IPv4 address)", host)
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != ps {
		return "", 0, fmt.Errorf("invalid --upstream port %q", ps)
	}
	return host, int32(port), nil
}

// loadCA reads an --upstream-ca bundle. Only certificates are accepted, so a
// private key passed by mistake is never uploaded.
func loadCA(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("--upstream-ca: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxCABytes {
		return nil, fmt.Errorf("--upstream-ca %s: want a PEM file under %d bytes", path, maxCABytes)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--upstream-ca: %w", err)
	}
	if err := checkCAPEM(b); err != nil {
		return nil, fmt.Errorf("--upstream-ca %s: %w", path, err)
	}
	return b, nil
}

func checkCAPEM(b []byte) error {
	n, rest := 0, b
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return fmt.Errorf("contains a %s block; pass only CA certificates", blk.Type)
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			return fmt.Errorf("certificate %d: %w", n+1, err)
		}
		n++
	}
	if n == 0 {
		return errors.New("no PEM certificates found")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return errors.New("trailing data after the last certificate")
	}
	return nil
}

// pgSource is the primary a replica attaches to, whatever its kind.
type pgSource struct {
	kind        sourceKind
	id          string // DB instance id, DB cluster id, or host:port
	host        string // the endpoint the proxy uses: instance, cluster writer endpoint, or --upstream
	port        int32
	detail      string // the "Inspecting source" summary
	dbName      string // default database
	secret      string // RDS-managed master secret, if any
	vpcID, az   string
	subnets     []string // cache subnet group
	proxySubnet string
	dbSGs       []string // the proxy's ingress rule goes on dbSGs[0]
	// RDS kinds only
	paramGroup, applyStatus string
	writer                  string // DB instance to reboot
}

// sourceAPI is the read-only AWS surface resolveSource needs.
type sourceAPI interface {
	rds.DescribeDBInstancesAPIClient
	rds.DescribeDBClustersAPIClient
	ec2.DescribeSubnetsAPIClient
	ec2.DescribeSecurityGroupsAPIClient
}

type awsSource struct {
	rds *rds.Client
	ec2 *ec2.Client
}

func (a awsSource) DescribeDBInstances(ctx context.Context, in *rds.DescribeDBInstancesInput, f ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	return a.rds.DescribeDBInstances(ctx, in, f...)
}

func (a awsSource) DescribeDBClusters(ctx context.Context, in *rds.DescribeDBClustersInput, f ...func(*rds.Options)) (*rds.DescribeDBClustersOutput, error) {
	return a.rds.DescribeDBClusters(ctx, in, f...)
}

func (a awsSource) DescribeSubnets(ctx context.Context, in *ec2.DescribeSubnetsInput, f ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	return a.ec2.DescribeSubnets(ctx, in, f...)
}

func (a awsSource) DescribeSecurityGroups(ctx context.Context, in *ec2.DescribeSecurityGroupsInput, f ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	return a.ec2.DescribeSecurityGroups(ctx, in, f...)
}

// resolveSource inspects the source and checks what valkey-pg needs from it.
// Nothing is changed.
func resolveSource(ctx context.Context, api sourceAPI, o *addOpts) (*pgSource, error) {
	if o.upstream != "" {
		return resolveUpstream(ctx, api, o)
	}
	dbo, err := api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(o.source)})
	var nf *rdst.DBInstanceNotFoundFault
	if errors.As(err, &nf) {
		return resolveCluster(ctx, api, o, o.source)
	}
	if err != nil {
		return nil, err
	}
	db := dbo.DBInstances[0]
	switch engine := aws.ToString(db.Engine); {
	case engine == "aurora-postgresql" && db.DBClusterIdentifier != nil:
		return resolveCluster(ctx, api, o, aws.ToString(db.DBClusterIdentifier))
	case engine == "postgres" && db.DBClusterIdentifier != nil:
		return nil, multiAZClusterErr(o.source, aws.ToString(db.DBClusterIdentifier))
	case engine != "postgres":
		return nil, fmt.Errorf("%s is %s; valkey-pg supports RDS for PostgreSQL and Aurora PostgreSQL (and any other PostgreSQL with --upstream)", o.source, engine)
	}
	if db.ReadReplicaSourceDBInstanceIdentifier != nil {
		return nil, fmt.Errorf("%s is itself a read replica; point --source at the primary", o.source)
	}
	if err := checkMajor(aws.ToString(db.EngineVersion)); err != nil {
		return nil, fmt.Errorf("%s: %w", o.source, err)
	}
	src := &pgSource{kind: kindRDSInstance, id: o.source, dbName: aws.ToString(db.DBName), writer: o.source}
	if db.MasterUserSecret != nil {
		src.secret = aws.ToString(db.MasterUserSecret.SecretArn)
	}
	if err := src.defaults(o, "instance"); err != nil {
		return nil, err
	}
	if db.Endpoint == nil {
		return nil, fmt.Errorf("%s has no endpoint yet (status %s)", o.source, aws.ToString(db.DBInstanceStatus))
	}
	src.host, src.port = aws.ToString(db.Endpoint.Address), aws.ToInt32(db.Endpoint.Port)
	if err := check("primary endpoint", src.host, hostRe); err != nil {
		return nil, err
	}
	src.placeIn(db)
	for _, g := range db.VpcSecurityGroups {
		src.dbSGs = append(src.dbSGs, aws.ToString(g.VpcSecurityGroupId))
	}
	if len(db.DBParameterGroups) > 0 {
		src.paramGroup = aws.ToString(db.DBParameterGroups[0].DBParameterGroupName)
		src.applyStatus = aws.ToString(db.DBParameterGroups[0].ParameterApplyStatus)
	}
	src.detail = fmt.Sprintf("postgres %s, %s, %s, db=%s", aws.ToString(db.EngineVersion), aws.ToString(db.DBInstanceClass), src.az, o.dbName)
	return src, nil
}

func resolveCluster(ctx context.Context, api sourceAPI, o *addOpts, id string) (*pgSource, error) {
	co, err := api.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{DBClusterIdentifier: aws.String(id)})
	var nf *rdst.DBClusterNotFoundFault
	if errors.As(err, &nf) {
		return nil, fmt.Errorf("no RDS DB instance or Aurora DB cluster named %s in this region", id)
	}
	if err != nil {
		return nil, err
	}
	cl := co.DBClusters[0]
	switch engine := aws.ToString(cl.Engine); engine {
	case "aurora-postgresql":
	case "postgres":
		return nil, multiAZClusterErr(id, id)
	default:
		return nil, fmt.Errorf("%s is %s; valkey-pg supports RDS for PostgreSQL and Aurora PostgreSQL (and any other PostgreSQL with --upstream)", id, engine)
	}
	if aws.ToString(cl.EngineMode) == "serverless" {
		return nil, fmt.Errorf("%s is Aurora Serverless v1, which has no logical replication; use Aurora Serverless v2 or a provisioned cluster", id)
	}
	if cl.ReplicationSourceIdentifier != nil {
		return nil, fmt.Errorf("%s is itself a read replica of %s; point --source at the primary cluster", id, aws.ToString(cl.ReplicationSourceIdentifier))
	}
	if err := checkMajor(aws.ToString(cl.EngineVersion)); err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	src := &pgSource{kind: kindAuroraCluster, id: id, dbName: aws.ToString(cl.DatabaseName), paramGroup: aws.ToString(cl.DBClusterParameterGroup)}
	for _, m := range cl.DBClusterMembers {
		if aws.ToBool(m.IsClusterWriter) {
			src.writer, src.applyStatus = aws.ToString(m.DBInstanceIdentifier), aws.ToString(m.DBClusterParameterGroupStatus)
		}
	}
	if src.writer == "" {
		return nil, fmt.Errorf("%s has no writer instance (a secondary cluster of a global database has none); point --source at the primary cluster", id)
	}
	if o.dbName == "" && src.dbName == "" {
		return nil, fmt.Errorf("--db is required: cluster %s has no DatabaseName (its default database is postgres)", id)
	}
	if cl.MasterUserSecret != nil {
		src.secret = aws.ToString(cl.MasterUserSecret.SecretArn)
	}
	if err := src.defaults(o, "cluster"); err != nil {
		return nil, err
	}
	// The writer endpoint follows failovers. Never store the writer instance's own endpoint.
	src.host, src.port = aws.ToString(cl.Endpoint), aws.ToInt32(cl.Port)
	if err := check("cluster endpoint", src.host, hostRe); err != nil {
		return nil, err
	}
	wo, err := api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(src.writer)})
	if err != nil {
		return nil, fmt.Errorf("writer %s: %w", src.writer, err)
	}
	w := wo.DBInstances[0]
	src.placeIn(w)
	for _, g := range cl.VpcSecurityGroups {
		src.dbSGs = append(src.dbSGs, aws.ToString(g.VpcSecurityGroupId))
	}
	if len(src.dbSGs) == 0 {
		return nil, fmt.Errorf("%s has no VPC security groups", id)
	}
	src.detail = fmt.Sprintf("aurora-postgresql %s, writer %s %s, %s, db=%s", aws.ToString(cl.EngineVersion), src.writer, aws.ToString(w.DBInstanceClass), src.az, o.dbName)
	return src, nil
}

func resolveUpstream(ctx context.Context, api sourceAPI, o *addOpts) (*pgSource, error) {
	so, err := api.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{o.subnetID}})
	if err != nil {
		return nil, fmt.Errorf("--subnet-id %s: %w", o.subnetID, err)
	}
	if len(so.Subnets) != 1 {
		return nil, fmt.Errorf("--subnet-id %s not found", o.subnetID)
	}
	sn := so.Subnets[0]
	src := &pgSource{kind: kindUpstream, id: o.upstream, host: o.upHost, port: o.upPort, dbName: o.dbName,
		vpcID: aws.ToString(sn.VpcId), az: aws.ToString(sn.AvailabilityZone), proxySubnet: o.subnetID, subnets: []string{o.subnetID}}
	// Security-group rules can only name groups in the same VPC: check now,
	// before anything exists that a failed rule would leave behind.
	groups := splitNonEmpty(o.clientSGs)
	if o.sourceSG != "" {
		groups = append(groups, o.sourceSG)
		src.dbSGs = []string{o.sourceSG}
	}
	if len(groups) > 0 {
		gs, err := api.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: groups})
		if err != nil {
			return nil, err
		}
		for _, g := range gs.SecurityGroups {
			if v := aws.ToString(g.VpcId); v != src.vpcID {
				return nil, fmt.Errorf("security group %s is in %s, but --subnet-id %s is in %s; pick groups in the proxy's VPC", aws.ToString(g.GroupId), v, o.subnetID, src.vpcID)
			}
		}
	}
	src.detail = fmt.Sprintf("PostgreSQL %s, %s (%s, %s), db=%s", o.upstream, o.subnetID, src.az, src.vpcID, o.dbName)
	return src, nil
}

// defaults fills --db and --db-secret-arn from RDS and validates them.
func (s *pgSource) defaults(o *addOpts, what string) error {
	if o.dbName == "" {
		o.dbName = s.dbName
	}
	if o.dbSecret == "" {
		if s.secret == "" {
			return fmt.Errorf("--db-secret-arn is required (%s has no RDS-managed master secret)", what)
		}
		o.dbSecret = s.secret
	}
	if err := check("--db", o.dbName, identRe); err != nil {
		return err
	}
	return check("--db-secret-arn", o.dbSecret, secretArnRe)
}

// placeIn puts the proxy and Valkey in the DB instance's VPC, subnets and AZ.
func (s *pgSource) placeIn(db rdst.DBInstance) {
	s.az = aws.ToString(db.AvailabilityZone)
	if db.DBSubnetGroup == nil {
		return
	}
	s.vpcID = aws.ToString(db.DBSubnetGroup.VpcId)
	for _, sn := range db.DBSubnetGroup.Subnets {
		s.subnets = append(s.subnets, aws.ToString(sn.SubnetIdentifier))
		if sn.SubnetAvailabilityZone != nil && aws.ToString(sn.SubnetAvailabilityZone.Name) == s.az && s.proxySubnet == "" {
			s.proxySubnet = aws.ToString(sn.SubnetIdentifier)
		}
	}
}

func multiAZClusterErr(what, cluster string) error {
	return fmt.Errorf("%s belongs to Multi-AZ DB cluster %s, which valkey-pg can't manage: set rds.logical_replication=1 in its DB cluster parameter group, then use --upstream with the cluster's writer endpoint and --upstream-ca with the RDS CA bundle", what, cluster)
}

// checkMajor rejects versions older than 14: pgoutput needs 14 for messages,
// which carry the DDL signal.
func checkMajor(version string) error {
	major, err := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if err != nil {
		return fmt.Errorf("unrecognized engine version %q", version)
	}
	if major < 14 {
		return fmt.Errorf("PostgreSQL %s is too old: valkey-pg needs 14 or later", version)
	}
	return nil
}

// sourceTags are the extra tags that let status and remove find the source
// again. RDS DB instance replicas carry none, as before.
func sourceTags(src *pgSource) []ec2t.Tag {
	switch src.kind {
	case kindAuroraCluster:
		return []ec2t.Tag{tag(tagKind, string(kindAuroraCluster))}
	case kindUpstream:
		t := []ec2t.Tag{tag(tagKind, string(kindUpstream))}
		if len(src.dbSGs) > 0 {
			t = append(t, tag(tagSourceSG, src.dbSGs[0]))
		}
		return t
	}
	return nil
}

// replicaSource is what status and remove learn from a replica's tags.
type replicaSource struct {
	kind     sourceKind
	id       string // valkey-pg-source
	sourceSG string // upstream only, when --source-sg was given
}

// replicaFromTags reads the proxy host's tags, falling back to its security
// groups when the host is gone (a partial add or an earlier remove).
func replicaFromTags(tagSets ...[]ec2t.Tag) replicaSource {
	var r replicaSource
	for _, tags := range tagSets {
		if r.id == "" {
			r.id = tagVal(tags, "valkey-pg-source")
		}
		if r.kind == "" {
			r.kind = sourceKind(tagVal(tags, tagKind))
		}
		if r.sourceSG == "" {
			r.sourceSG = tagVal(tags, tagSourceSG)
		}
	}
	if r.kind == "" {
		r.kind = kindRDSInstance
	}
	return r
}

// label is how status names the source.
func (r replicaSource) label() string {
	if r.kind == kindAuroraCluster {
		return r.id + " (Aurora cluster)"
	}
	return r.id
}

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2t "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdst "github.com/aws/aws-sdk-go-v2/service/rds/types"
)

// ---------- fake read-only AWS ----------

type fakeAWS struct {
	instances     map[string]rdst.DBInstance
	clusters      map[string]rdst.DBCluster
	subnets       map[string]ec2t.Subnet
	sgs           map[string]ec2t.SecurityGroup
	params        map[string][]rdst.Parameter
	clusterParams map[string][]rdst.Parameter
	calls         []string
}

func (f *fakeAWS) DescribeDBInstances(_ context.Context, in *rds.DescribeDBInstancesInput, _ ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	id := aws.ToString(in.DBInstanceIdentifier)
	f.calls = append(f.calls, "DescribeDBInstances "+id)
	db, ok := f.instances[id]
	if !ok {
		return nil, &rdst.DBInstanceNotFoundFault{Message: aws.String("DBInstance " + id + " not found.")}
	}
	return &rds.DescribeDBInstancesOutput{DBInstances: []rdst.DBInstance{db}}, nil
}

func (f *fakeAWS) DescribeDBClusters(_ context.Context, in *rds.DescribeDBClustersInput, _ ...func(*rds.Options)) (*rds.DescribeDBClustersOutput, error) {
	id := aws.ToString(in.DBClusterIdentifier)
	f.calls = append(f.calls, "DescribeDBClusters "+id)
	cl, ok := f.clusters[id]
	if !ok {
		return nil, &rdst.DBClusterNotFoundFault{Message: aws.String("DBCluster " + id + " not found.")}
	}
	return &rds.DescribeDBClustersOutput{DBClusters: []rdst.DBCluster{cl}}, nil
}

func (f *fakeAWS) DescribeSubnets(_ context.Context, in *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	out := &ec2.DescribeSubnetsOutput{}
	for _, id := range in.SubnetIds {
		if sn, ok := f.subnets[id]; ok {
			out.Subnets = append(out.Subnets, sn)
		}
	}
	return out, nil
}

func (f *fakeAWS) DescribeSecurityGroups(_ context.Context, in *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	out := &ec2.DescribeSecurityGroupsOutput{}
	for _, id := range in.GroupIds {
		if g, ok := f.sgs[id]; ok {
			out.SecurityGroups = append(out.SecurityGroups, g)
		}
	}
	return out, nil
}

// page returns two parameters per page, so lookups must follow Marker.
func page(all []rdst.Parameter, marker *string) ([]rdst.Parameter, *string) {
	i, _ := strconv.Atoi(aws.ToString(marker))
	j := min(i+2, len(all))
	var next *string
	if j < len(all) {
		next = aws.String(strconv.Itoa(j))
	}
	return all[i:j], next
}

func (f *fakeAWS) DescribeDBParameters(_ context.Context, in *rds.DescribeDBParametersInput, _ ...func(*rds.Options)) (*rds.DescribeDBParametersOutput, error) {
	p, next := page(f.params[aws.ToString(in.DBParameterGroupName)], in.Marker)
	return &rds.DescribeDBParametersOutput{Parameters: p, Marker: next}, nil
}

func (f *fakeAWS) DescribeDBClusterParameters(_ context.Context, in *rds.DescribeDBClusterParametersInput, _ ...func(*rds.Options)) (*rds.DescribeDBClusterParametersOutput, error) {
	p, next := page(f.clusterParams[aws.ToString(in.DBClusterParameterGroupName)], in.Marker)
	return &rds.DescribeDBClusterParametersOutput{Parameters: p, Marker: next}, nil
}

const (
	acct          = "123456789012"
	userSecret    = "arn:aws:secretsmanager:us-east-1:123456789012:secret:shop-db-AbCdEf"
	instSecret    = "arn:aws:secretsmanager:us-east-1:123456789012:secret:rds!db-3f2a9c1e-7b4d-4e8a-9c61-2d5f0b8a7e43-AbCdEf"
	clusterSecret = "arn:aws:secretsmanager:us-east-1:123456789012:secret:rds!cluster-0a1b2c3d-1111-2222-3333-444455556666-AbCdEf"
)

func subnetGroup(vpc string) *rdst.DBSubnetGroup {
	sn := func(id, az string) rdst.Subnet {
		return rdst.Subnet{SubnetIdentifier: aws.String(id), SubnetAvailabilityZone: &rdst.AvailabilityZone{Name: aws.String(az)}}
	}
	return &rdst.DBSubnetGroup{VpcId: aws.String(vpc), Subnets: []rdst.Subnet{
		sn("subnet-0aaaaaaaaaaaaaaa1", "us-east-1a"), sn("subnet-0bbbbbbbbbbbbbbb2", "us-east-1b"), sn("subnet-0ccccccccccccccc3", "us-east-1b")}}
}

func fixture() *fakeAWS {
	sg := func(id string) []rdst.VpcSecurityGroupMembership {
		return []rdst.VpcSecurityGroupMembership{{VpcSecurityGroupId: aws.String(id)}}
	}
	aurora := func(id string) rdst.DBInstance {
		return rdst.DBInstance{DBInstanceIdentifier: aws.String(id), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("16.6"),
			DBClusterIdentifier: aws.String("shop-cluster"), DBInstanceClass: aws.String("db.r7g.large"), AvailabilityZone: aws.String("us-east-1b"),
			DBSubnetGroup: subnetGroup("vpc-0123456789abcdef0"), VpcSecurityGroups: sg("sg-0cccccccccccccccc"),
			Endpoint: &rdst.Endpoint{Address: aws.String(id + ".abc123xyz.us-east-1.rds.amazonaws.com"), Port: aws.Int32(5432)}}
	}
	cluster := rdst.DBCluster{DBClusterIdentifier: aws.String("shop-cluster"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("16.6"),
		EngineMode: aws.String("provisioned"), DatabaseName: aws.String("shop"), DBClusterParameterGroup: aws.String("shop-apg16"),
		Endpoint: aws.String("shop-cluster.cluster-abc123xyz.us-east-1.rds.amazonaws.com"), Port: aws.Int32(5433),
		MasterUserSecret:  &rdst.MasterUserSecret{SecretArn: aws.String(clusterSecret)},
		VpcSecurityGroups: []rdst.VpcSecurityGroupMembership{{VpcSecurityGroupId: aws.String("sg-0cccccccccccccccc")}, {VpcSecurityGroupId: aws.String("sg-0dddddddddddddddd")}},
		DBClusterMembers: []rdst.DBClusterMember{
			{DBInstanceIdentifier: aws.String("shop-cluster-2"), IsClusterWriter: aws.Bool(false), DBClusterParameterGroupStatus: aws.String("in-sync")},
			{DBInstanceIdentifier: aws.String("shop-cluster-1"), IsClusterWriter: aws.Bool(true), DBClusterParameterGroupStatus: aws.String("pending-reboot")},
		}}
	return &fakeAWS{
		instances: map[string]rdst.DBInstance{
			"orders-db": {DBInstanceIdentifier: aws.String("orders-db"), Engine: aws.String("postgres"), EngineVersion: aws.String("16.4"),
				DBInstanceClass: aws.String("db.r6g.large"), AvailabilityZone: aws.String("us-east-1b"), DBName: aws.String("shop"),
				MasterUserSecret: &rdst.MasterUserSecret{SecretArn: aws.String(instSecret)},
				Endpoint:         &rdst.Endpoint{Address: aws.String("orders-db.abc123xyz.us-east-1.rds.amazonaws.com"), Port: aws.Int32(5432)},
				DBSubnetGroup:    subnetGroup("vpc-0123456789abcdef0"), VpcSecurityGroups: sg("sg-0aaaaaaaaaaaaaaaa"),
				DBParameterGroups: []rdst.DBParameterGroupStatus{{DBParameterGroupName: aws.String("orders-pg16"), ParameterApplyStatus: aws.String("in-sync")}}},
			"orders-db-ro": {DBInstanceIdentifier: aws.String("orders-db-ro"), Engine: aws.String("postgres"), EngineVersion: aws.String("16.4"),
				ReadReplicaSourceDBInstanceIdentifier: aws.String("orders-db")},
			"old-db":   {DBInstanceIdentifier: aws.String("old-db"), Engine: aws.String("postgres"), EngineVersion: aws.String("13.20")},
			"mysql-db": {DBInstanceIdentifier: aws.String("mysql-db"), Engine: aws.String("mysql"), EngineVersion: aws.String("8.0.40")},
			"maz-db-1": {DBInstanceIdentifier: aws.String("maz-db-1"), Engine: aws.String("postgres"), EngineVersion: aws.String("16.4"),
				DBClusterIdentifier: aws.String("maz-db")},
			"shop-cluster-1": aurora("shop-cluster-1"),
			"shop-cluster-2": aurora("shop-cluster-2"),
		},
		clusters: map[string]rdst.DBCluster{
			"shop-cluster": cluster,
			"maz-db":       {DBClusterIdentifier: aws.String("maz-db"), Engine: aws.String("postgres"), EngineVersion: aws.String("16.4")},
			"docdb":        {DBClusterIdentifier: aws.String("docdb"), Engine: aws.String("docdb"), EngineVersion: aws.String("5.0.0")},
			"shop-secondary": {DBClusterIdentifier: aws.String("shop-secondary"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("16.6"),
				DBClusterMembers: []rdst.DBClusterMember{{DBInstanceIdentifier: aws.String("shop-secondary-1"), IsClusterWriter: aws.Bool(false)}}},
			"shop-xr": {DBClusterIdentifier: aws.String("shop-xr"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("16.6"),
				ReplicationSourceIdentifier: aws.String("arn:aws:rds:us-west-2:123456789012:cluster:shop-cluster")},
			"apg13": {DBClusterIdentifier: aws.String("apg13"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("13.18")},
			"nodb": {DBClusterIdentifier: aws.String("nodb"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("17.4"),
				DBClusterMembers: []rdst.DBClusterMember{{DBInstanceIdentifier: aws.String("nodb-1"), IsClusterWriter: aws.Bool(true)}}},
			"sv1": {DBClusterIdentifier: aws.String("sv1"), Engine: aws.String("aurora-postgresql"), EngineVersion: aws.String("16.6"), EngineMode: aws.String("serverless")},
		},
		subnets: map[string]ec2t.Subnet{
			"subnet-0eeeeeeeeeeeeeee5": {SubnetId: aws.String("subnet-0eeeeeeeeeeeeeee5"), VpcId: aws.String("vpc-0fedcba9876543210"), AvailabilityZone: aws.String("us-east-1c")},
		},
		sgs: map[string]ec2t.SecurityGroup{
			"sg-0eeeeeeeeeeeeeeee": {GroupId: aws.String("sg-0eeeeeeeeeeeeeeee"), VpcId: aws.String("vpc-0fedcba9876543210")},
			"sg-0ffffffffffffffff": {GroupId: aws.String("sg-0ffffffffffffffff"), VpcId: aws.String("vpc-0fedcba9876543210")},
			"sg-0aaaaaaaaaaaaaaaa": {GroupId: aws.String("sg-0aaaaaaaaaaaaaaaa"), VpcId: aws.String("vpc-0123456789abcdef0")},
		},
		params: map[string][]rdst.Parameter{"orders-pg16": {
			{ParameterName: aws.String("max_connections")}, {ParameterName: aws.String("rds.force_ssl"), ParameterValue: aws.String("1")},
			{ParameterName: aws.String("rds.logical_replication"), ParameterValue: aws.String("0")}}},
		clusterParams: map[string][]rdst.Parameter{"shop-apg16": {
			{ParameterName: aws.String("autovacuum")}, {ParameterName: aws.String("rds.force_ssl"), ParameterValue: aws.String("1")},
			{ParameterName: aws.String("shared_preload_libraries"), ParameterValue: aws.String("pg_stat_statements")},
			{ParameterName: aws.String("rds.logical_replication"), ParameterValue: aws.String("1")}}},
	}
}

func sourceOpts(source string) *addOpts {
	o := &addOpts{source: source, nodeType: "cache.r8g.xlarge", proxyType: "c8g.2xlarge"}
	if err := o.validate(); err != nil {
		panic(err)
	}
	return o
}

func upstreamOpts() *addOpts {
	return &addOpts{upstream: "db.internal.example.com:5432", name: "shop-valkey", subnetID: "subnet-0eeeeeeeeeeeeeee5",
		dbName: "shop", dbSecret: userSecret, clientSGs: "sg-0eeeeeeeeeeeeeeee", nodeType: "cache.r8g.xlarge", proxyType: "c8g.2xlarge"}
}

// ---------- source resolution ----------

func TestResolveRDSInstance(t *testing.T) {
	f := fixture()
	o := sourceOpts("orders-db")
	src, err := resolveSource(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	want := &pgSource{kind: kindRDSInstance, id: "orders-db", host: "orders-db.abc123xyz.us-east-1.rds.amazonaws.com", port: 5432,
		detail: "postgres 16.4, db.r6g.large, us-east-1b, db=shop", dbName: "shop", secret: instSecret,
		vpcID: "vpc-0123456789abcdef0", az: "us-east-1b", proxySubnet: "subnet-0bbbbbbbbbbbbbbb2",
		subnets: []string{"subnet-0aaaaaaaaaaaaaaa1", "subnet-0bbbbbbbbbbbbbbb2", "subnet-0ccccccccccccccc3"},
		dbSGs:   []string{"sg-0aaaaaaaaaaaaaaaa"}, paramGroup: "orders-pg16", applyStatus: "in-sync", writer: "orders-db"}
	if !reflect.DeepEqual(src, want) {
		t.Errorf("got  %+v\nwant %+v", src, want)
	}
	if o.dbName != "shop" || o.dbSecret != instSecret {
		t.Errorf("defaults: db %q secret %q", o.dbName, o.dbSecret)
	}
	if !reflect.DeepEqual(f.calls, []string{"DescribeDBInstances orders-db"}) {
		t.Errorf("an RDS instance needs one describe call, made %v", f.calls)
	}
	if tags := sourceTags(src); tags != nil {
		t.Errorf("RDS instance replicas keep their original tags, got extra %v", tags)
	}
}

func TestResolveAuroraCluster(t *testing.T) {
	for _, source := range []string{"shop-cluster", "shop-cluster-1", "shop-cluster-2"} {
		t.Run(source, func(t *testing.T) {
			o := sourceOpts(source)
			src, err := resolveSource(context.Background(), fixture(), o)
			if err != nil {
				t.Fatal(err)
			}
			want := &pgSource{kind: kindAuroraCluster, id: "shop-cluster",
				host: "shop-cluster.cluster-abc123xyz.us-east-1.rds.amazonaws.com", port: 5433,
				detail: "aurora-postgresql 16.6, writer shop-cluster-1 db.r7g.large, us-east-1b, db=shop", dbName: "shop", secret: clusterSecret,
				vpcID: "vpc-0123456789abcdef0", az: "us-east-1b", proxySubnet: "subnet-0bbbbbbbbbbbbbbb2",
				subnets: []string{"subnet-0aaaaaaaaaaaaaaa1", "subnet-0bbbbbbbbbbbbbbb2", "subnet-0ccccccccccccccc3"},
				dbSGs:   []string{"sg-0cccccccccccccccc", "sg-0dddddddddddddddd"}, paramGroup: "shop-apg16", applyStatus: "pending-reboot", writer: "shop-cluster-1"}
			if !reflect.DeepEqual(src, want) {
				t.Errorf("got  %+v\nwant %+v", src, want)
			}
			if o.dbSecret != clusterSecret {
				t.Errorf("managed cluster secret not used: %q", o.dbSecret)
			}
			if strings.Contains(src.host, "shop-cluster-1.") {
				t.Errorf("stored the writer instance endpoint %s; failover would break it", src.host)
			}
			if o.name != source+"-valkey" {
				t.Errorf("default name %q", o.name)
			}
		})
	}
}

func TestResolveSourceErrors(t *testing.T) {
	cases := map[string]string{
		"nope":           "no RDS DB instance or Aurora DB cluster named nope",
		"orders-db-ro":   "is itself a read replica; point --source at the primary",
		"old-db":         "PostgreSQL 13.20 is too old",
		"mysql-db":       "mysql-db is mysql; valkey-pg supports RDS for PostgreSQL and Aurora PostgreSQL",
		"maz-db-1":       "belongs to Multi-AZ DB cluster maz-db",
		"maz-db":         "belongs to Multi-AZ DB cluster maz-db",
		"docdb":          "docdb is docdb",
		"shop-secondary": "has no writer instance",
		"shop-xr":        "is itself a read replica of arn:aws:rds:us-west-2",
		"apg13":          "PostgreSQL 13.18 is too old",
		"nodb":           "--db is required: cluster nodb has no DatabaseName",
		"sv1":            "Aurora Serverless v1",
	}
	for source, want := range cases {
		_, err := resolveSource(context.Background(), fixture(), sourceOpts(source))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", source, err, want)
		}
	}
	// An instance without a managed secret needs --db-secret-arn, as before.
	f := fixture()
	db := f.instances["orders-db"]
	db.MasterUserSecret = nil
	f.instances["orders-db"] = db
	if _, err := resolveSource(context.Background(), f, sourceOpts("orders-db")); err == nil || err.Error() != "--db-secret-arn is required (instance has no RDS-managed master secret)" {
		t.Errorf("no managed secret: %v", err)
	}
}

func TestResolveUpstream(t *testing.T) {
	o := upstreamOpts()
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	f := fixture()
	src, err := resolveSource(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	want := &pgSource{kind: kindUpstream, id: "db.internal.example.com:5432", host: "db.internal.example.com", port: 5432,
		detail: "PostgreSQL db.internal.example.com:5432, subnet-0eeeeeeeeeeeeeee5 (us-east-1c, vpc-0fedcba9876543210), db=shop", dbName: "shop",
		vpcID: "vpc-0fedcba9876543210", az: "us-east-1c", proxySubnet: "subnet-0eeeeeeeeeeeeeee5", subnets: []string{"subnet-0eeeeeeeeeeeeeee5"}}
	if !reflect.DeepEqual(src, want) {
		t.Errorf("got  %+v\nwant %+v", src, want)
	}
	if len(f.calls) != 0 {
		t.Errorf("--upstream must not call RDS: %v", f.calls)
	}
	if tags := sourceTags(src); !reflect.DeepEqual(tags, []ec2t.Tag{tag(tagKind, "upstream")}) {
		t.Errorf("tags %v", tags)
	}

	o = upstreamOpts()
	o.sourceSG = "sg-0ffffffffffffffff"
	_ = o.validate()
	src, err = resolveSource(context.Background(), f, o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(src.dbSGs, []string{"sg-0ffffffffffffffff"}) {
		t.Errorf("--source-sg: dbSGs %v", src.dbSGs)
	}
	if tags := sourceTags(src); !reflect.DeepEqual(tags, []ec2t.Tag{tag(tagKind, "upstream"), tag(tagSourceSG, "sg-0ffffffffffffffff")}) {
		t.Errorf("tags %v", tags)
	}

	o = upstreamOpts()
	o.clientSGs = "sg-0aaaaaaaaaaaaaaaa"
	_ = o.validate()
	if _, err := resolveSource(context.Background(), f, o); err == nil || !strings.Contains(err.Error(), "pick groups in the proxy's VPC") {
		t.Errorf("client SG in another VPC: %v", err)
	}
	o = upstreamOpts()
	o.subnetID = "subnet-0123456789abcdef0"
	_ = o.validate()
	if _, err := resolveSource(context.Background(), f, o); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("unknown subnet: %v", err)
	}
}

func TestParamLookupsFollowPages(t *testing.T) {
	f := fixture()
	if v, err := dbParam(context.Background(), f, "orders-pg16", "rds.logical_replication"); err != nil || v != "0" {
		t.Errorf("dbParam = %q, %v", v, err)
	}
	if v, err := clusterParam(context.Background(), f, "shop-apg16", "rds.logical_replication"); err != nil || v != "1" {
		t.Errorf("clusterParam = %q, %v", v, err)
	}
	if v, err := clusterParam(context.Background(), f, "shop-apg16", "wal_level"); err != nil || v != "" {
		t.Errorf("missing parameter = %q, %v", v, err)
	}
}

// ---------- validation ----------

func TestValidate(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, testCA(t), 0o600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(keyPath, append(testCA(t), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}})...), 0o600); err != nil {
		t.Fatal(err)
	}
	mod := func(f func(*addOpts)) *addOpts { o := upstreamOpts(); f(o); return o }
	src := func(f func(*addOpts)) *addOpts {
		o := &addOpts{source: "orders-db", nodeType: "cache.r8g.xlarge", proxyType: "c8g.2xlarge"}
		f(o)
		return o
	}
	cases := []struct {
		name string
		o    *addOpts
		want string // "" = valid
	}{
		{"rds source", src(func(o *addOpts) {}), ""},
		{"rds managed secret", src(func(o *addOpts) { o.dbSecret = instSecret }), ""},
		{"aurora managed secret", src(func(o *addOpts) { o.dbSecret = clusterSecret }), ""},
		{"neither", &addOpts{nodeType: "a.b", proxyType: "a.b"}, "--source or --upstream is required"},
		{"both", mod(func(o *addOpts) { o.source = "orders-db" }), "not both"},
		{"bad source", src(func(o *addOpts) { o.source = "orders db"; o.name = "x-valkey" }), `invalid --source "orders db"`},
		{"subnet with source", src(func(o *addOpts) { o.subnetID = "subnet-0eeeeeeeeeeeeeee5" }), "--subnet-id only applies with --upstream"},
		{"source-sg with source", src(func(o *addOpts) { o.sourceSG = "sg-0ffffffffffffffff" }), "--source-sg only applies with --upstream"},
		{"ca with source", src(func(o *addOpts) { o.upstreamCA = "system" }), "--upstream-ca only applies with --upstream"},
		{"bad secret", src(func(o *addOpts) { o.dbSecret = "arn:aws:secretsmanager:us-east-1:123456789012:secret:x;reboot" }), "invalid --db-secret-arn"},
		{"bang outside rds prefix", src(func(o *addOpts) { o.dbSecret = "arn:aws:secretsmanager:us-east-1:123456789012:secret:my!secret" }), "invalid --db-secret-arn"},
		{"bad db", src(func(o *addOpts) { o.dbName = "shop;drop" }), "invalid --db"},
		{"bad client sg", src(func(o *addOpts) { o.clientSGs = "sg-0eeeeeeeeeeeeeeee,0.0.0.0/0" }), `invalid --client-sg "0.0.0.0/0"`},
		{"upstream", upstreamOpts(), ""},
		{"upstream ip", mod(func(o *addOpts) { o.upstream = "10.20.3.40:6432" }), ""},
		{"upstream lakebase", mod(func(o *addOpts) {
			o.upstream = "instance-1f2e3d4c.database.cloud.databricks.com:5432"
			o.dbName = "databricks_postgres"
		}), ""},
		{"upstream ca file", mod(func(o *addOpts) { o.upstreamCA = caPath }), ""},
		{"upstream source sg only", mod(func(o *addOpts) { o.clientSGs = ""; o.sourceSG = "sg-0ffffffffffffffff" }), ""},
		{"upstream no name", mod(func(o *addOpts) { o.name = "" }), "--name is required with --upstream"},
		{"upstream no port", mod(func(o *addOpts) { o.upstream = "db.example.com" }), "--upstream must be host:port"},
		{"upstream port 0", mod(func(o *addOpts) { o.upstream = "db.example.com:0" }), "invalid --upstream port"},
		{"upstream port big", mod(func(o *addOpts) { o.upstream = "db.example.com:70000" }), "invalid --upstream port"},
		{"upstream port sign", mod(func(o *addOpts) { o.upstream = "db.example.com:+5432" }), "invalid --upstream port"},
		{"upstream shell", mod(func(o *addOpts) { o.upstream = "db$(reboot).example.com:5432" }), "invalid --upstream host"},
		{"upstream space", mod(func(o *addOpts) { o.upstream = "db example.com:5432" }), "invalid --upstream host"},
		{"upstream flag-like", mod(func(o *addOpts) { o.upstream = "-db.example.com:5432" }), "invalid --upstream host"},
		{"upstream ipv6", mod(func(o *addOpts) { o.upstream = "[::1]:5432" }), "invalid --upstream host"},
		{"upstream too long", mod(func(o *addOpts) { o.upstream = strings.Repeat("a", 252) + ".io:5432" }), "invalid --upstream host"},
		{"upstream no subnet", mod(func(o *addOpts) { o.subnetID = "" }), "--subnet-id is required with --upstream"},
		{"upstream bad subnet", mod(func(o *addOpts) { o.subnetID = "subnet-xyz" }), "invalid --subnet-id"},
		{"upstream no db", mod(func(o *addOpts) { o.dbName = "" }), "--db is required with --upstream"},
		{"upstream no secret", mod(func(o *addOpts) { o.dbSecret = "" }), "--db-secret-arn is required with --upstream"},
		{"upstream no clients", mod(func(o *addOpts) { o.clientSGs = "" }), "--client-sg is required with --upstream unless --source-sg"},
		{"upstream bad source sg", mod(func(o *addOpts) { o.sourceSG = "sg-1;x" }), "invalid --source-sg"},
		{"upstream ca missing", mod(func(o *addOpts) { o.upstreamCA = filepath.Join(dir, "nope.pem") }), "--upstream-ca"},
		{"upstream ca is a key", mod(func(o *addOpts) { o.upstreamCA = keyPath }), "contains a PRIVATE KEY block"},
		{"upstream ca dir", mod(func(o *addOpts) { o.upstreamCA = dir }), "want a PEM file"},
		{"bad name", mod(func(o *addOpts) { o.name = "Shop_Valkey" }), "--name must match"},
		{"bad node type", mod(func(o *addOpts) { o.nodeType = "cache r8g" }), "invalid --node-type"},
	}
	for _, c := range cases {
		err := c.o.validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	o := upstreamOpts()
	_ = o.validate()
	if o.upstreamCA != "system" || o.caPEM != nil || o.upHost != "db.internal.example.com" || o.upPort != 5432 {
		t.Errorf("upstream defaults: ca %q pem %v host %q port %d", o.upstreamCA, o.caPEM != nil, o.upHost, o.upPort)
	}
	o = mod(func(o *addOpts) { o.upstreamCA = caPath })
	_ = o.validate()
	if len(o.caPEM) == 0 {
		t.Error("CA file not loaded")
	}
}

func TestCheckCAPEM(t *testing.T) {
	ca := testCA(t)
	for name, c := range map[string]struct {
		pem  []byte
		want string
	}{
		"one cert":    {ca, ""},
		"bundle":      {append(append([]byte{}, ca...), testCA(t)...), ""},
		"empty":       {nil, "no PEM certificates"},
		"garbage":     {[]byte("hello"), "no PEM certificates"},
		"trailing":    {append(append([]byte{}, ca...), "junk"...), "trailing data"},
		"bad der":     {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}}), "certificate 1"},
		"private key": {pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte{1}}), "EC PRIVATE KEY"},
	} {
		err := checkCAPEM(c.pem)
		if (c.want == "" && err != nil) || (c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want))) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

func testCA(t *testing.T) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// ---------- user-data per source kind ----------

const (
	bucket  = "valkey-pg-artifacts-123456789012-us-east-1"
	binKey  = "valkey-pg/orders-db-valkey/valkey-pg"
	binSHA  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	vk      = "master.orders-db-valkey.abc123.use1.cache.amazonaws.com"
	vkSec   = "arn:aws:secretsmanager:us-east-1:123456789012:secret:valkey-pg/orders-db-valkey/valkey-XyZ123"
	rdsCurl = "curl -fsSL --retry 10 -o /opt/valkey-pg/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem\n"
)

// The RDS instance path must produce exactly what it did before source kinds existed.
func TestUserDataRDSInstanceUnchanged(t *testing.T) {
	golden, err := os.ReadFile("testdata/userdata-rds-instance.golden")
	if err != nil {
		t.Fatal(err)
	}
	ca := caFor(kindRDSInstance, nil, "orders-db-valkey")
	args := serveArgs(publicationName("orders-db-valkey"), "orders-db.abc123xyz.us-east-1.rds.amazonaws.com", 5432, ca.path(), "shop", userSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	if ud := userData(bucket, binKey, "us-east-1", acct, binSHA, args, ca); ud != string(golden) {
		t.Errorf("RDS instance user-data changed:\n%s", ud)
	}
}

func TestUserDataAurora(t *testing.T) {
	ca := caFor(kindAuroraCluster, nil, "shop-cluster-valkey")
	args := serveArgs(publicationName("shop-cluster-valkey"), "shop-cluster.cluster-abc123xyz.us-east-1.rds.amazonaws.com", 5433, ca.path(), "shop", clusterSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	ud := userData(bucket, "valkey-pg/shop-cluster-valkey/valkey-pg", "us-east-1", acct, binSHA, args, ca)
	for _, want := range []string{rdsCurl,
		"--upstream shop-cluster.cluster-abc123xyz.us-east-1.rds.amazonaws.com:5433 --upstream-ca /opt/valkey-pg/rds-ca.pem",
		"--db-secret-arn " + clusterSecret + " "} {
		if !strings.Contains(ud, want) {
			t.Errorf("Aurora user-data lacks %q", want)
		}
	}
}

func TestUserDataUpstreamCAFile(t *testing.T) {
	ca := caFor(kindUpstream, []byte("pem"), "shop-valkey")
	ca.sha = strings.Repeat("ab", 32)
	if ca.mode != caFile || ca.key != "valkey-pg/shop-valkey/upstream-ca.pem" || ca.path() != "/opt/valkey-pg/upstream-ca.pem" {
		t.Fatalf("caFor file: %+v %s", ca, ca.path())
	}
	args := serveArgs(publicationName("shop-valkey"), "10.20.3.40", 6432, ca.path(), "shop", userSecret, vk, vkSec, time.Minute, 0, 64, "us-east-1")
	ud := userData(bucket, "valkey-pg/shop-valkey/valkey-pg", "us-east-1", acct, binSHA, args, ca)
	for _, want := range []string{
		"aws s3api get-object --bucket " + bucket + " --key valkey-pg/shop-valkey/upstream-ca.pem --expected-bucket-owner " + acct + " --region us-east-1 /opt/valkey-pg/upstream-ca.pem",
		"echo \"" + ca.sha + "  /opt/valkey-pg/upstream-ca.pem\" | sha256sum -c -\n",
		"chmod 644 /opt/valkey-pg/upstream-ca.pem\n",
		"--upstream 10.20.3.40:6432 --upstream-ca /opt/valkey-pg/upstream-ca.pem --db shop",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("CA-file user-data lacks %q", want)
		}
	}
	if strings.Contains(ud, "truststore.pki.rds") {
		t.Error("CA-file user-data downloads the RDS bundle")
	}
	// The CA is verified before the service that trusts it starts.
	if strings.Index(ud, "upstream-ca.pem\" | sha256sum") > strings.Index(ud, "systemctl enable") {
		t.Error("CA checksum check comes after the service starts")
	}
}

func TestUserDataUpstreamSystemRoots(t *testing.T) {
	ca := caFor(kindUpstream, nil, "lake-valkey")
	if ca.mode != caSystem || ca.path() != "system" {
		t.Fatalf("caFor system: %+v", ca)
	}
	args := serveArgs(publicationName("lake-valkey"), "instance-1f2e3d4c.database.cloud.databricks.com", 5432, ca.path(), "databricks_postgres", userSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	ud := userData(bucket, "valkey-pg/lake-valkey/valkey-pg", "us-east-1", acct, binSHA, args, ca)
	if !strings.Contains(ud, "--upstream instance-1f2e3d4c.database.cloud.databricks.com:5432 --upstream-ca system --db databricks_postgres") {
		t.Errorf("system-roots ExecStart wrong:\n%s", ud)
	}
	if strings.Contains(ud, "rds-ca.pem") || strings.Contains(ud, "upstream-ca.pem") {
		t.Error("system-roots user-data fetches a CA bundle")
	}
	if !strings.Contains(ud, "chmod 755 /opt/valkey-pg/valkey-pg\ncat >/etc/sysctl.d/90-valkey-pg.conf") {
		t.Error("system-roots user-data is not the plain template")
	}
}

func TestUpstreamTLSConfigSystem(t *testing.T) {
	for _, ca := range []string{"", "system"} {
		c, err := upstreamTLSConfig("verify-full", "db.example.com", ca)
		if err != nil || c == nil || c.RootCAs != nil || c.ServerName != "db.example.com" || c.InsecureSkipVerify {
			t.Errorf("ca %q: %+v %v", ca, c, err)
		}
	}
	p := filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(p, testCA(t), 0o600)
	if c, err := upstreamTLSConfig("verify-full", "db.example.com", p); err != nil || c.RootCAs == nil {
		t.Errorf("file CA: %+v %v", c, err)
	}
}

// ---------- status and remove ----------

func TestReplicaFromTags(t *testing.T) {
	old := []ec2t.Tag{tag("valkey-pg-replica", "orders-db-valkey"), tag("valkey-pg-source", "orders-db")}
	if r := replicaFromTags(old); r != (replicaSource{kind: kindRDSInstance, id: "orders-db"}) || r.label() != "orders-db" {
		t.Errorf("pre-kind replica: %+v", r)
	}
	cl := []ec2t.Tag{tag("valkey-pg-source", "shop-cluster"), tag(tagKind, "aurora-cluster")}
	if r := replicaFromTags(cl); r.kind != kindAuroraCluster || r.label() != "shop-cluster (Aurora cluster)" {
		t.Errorf("cluster: %+v", r)
	}
	// Host gone: the security groups still name the source.
	up := []ec2t.Tag{tag("valkey-pg-source", "10.20.3.40:6432"), tag(tagKind, "upstream"), tag(tagSourceSG, "sg-0ffffffffffffffff")}
	if r := replicaFromTags(nil, up); r != (replicaSource{kind: kindUpstream, id: "10.20.3.40:6432", sourceSG: "sg-0ffffffffffffffff"}) {
		t.Errorf("upstream from SG tags: %+v", r)
	}
}

func TestSourceRuleTargetsUpstream(t *testing.T) {
	g, port := sourceRuleTargets(context.Background(), nil, replicaSource{kind: kindUpstream, id: "10.20.3.40:6432", sourceSG: "sg-0ffffffffffffffff"})
	if !reflect.DeepEqual(g, []string{"sg-0ffffffffffffffff"}) || port != 6432 {
		t.Errorf("got %v %d", g, port)
	}
	if g, _ := sourceRuleTargets(context.Background(), nil, replicaSource{kind: kindUpstream, id: "10.20.3.40:6432"}); g != nil {
		t.Errorf("no --source-sg: revoke nothing, got %v", g)
	}
}

// ---------- operator policy ----------

func TestOperatorPolicyCoversSourceKinds(t *testing.T) {
	b, err := os.ReadFile("../../skills/valkey-pg/reference/operator-iam-policy.json")
	if err != nil {
		t.Fatal(err)
	}
	var pol struct {
		Statement []struct {
			Sid      string
			Action   any
			Resource any
		}
	}
	if err := json.Unmarshal(b, &pol); err != nil {
		t.Fatalf("policy is not valid JSON: %v", err)
	}
	list := func(v any) []string {
		switch x := v.(type) {
		case string:
			return []string{x}
		case []any:
			var out []string
			for _, s := range x {
				out = append(out, s.(string))
			}
			return out
		}
		return nil
	}
	actions := map[string][]string{} // action -> resources
	for _, s := range pol.Statement {
		for _, a := range list(s.Action) {
			actions[a] = append(actions[a], list(s.Resource)...)
		}
	}
	for _, a := range []string{"rds:DescribeDBInstances", "rds:DescribeDBClusters", "rds:DescribeDBParameters", "rds:DescribeDBClusterParameters",
		"ec2:DescribeSubnets", "rds:ModifyDBParameterGroup", "rds:ModifyDBClusterParameterGroup", "rds:RebootDBInstance"} {
		if len(actions[a]) == 0 {
			t.Errorf("operator policy lacks %s", a)
		}
	}
	has := func(a, prefix string) bool {
		for _, r := range actions[a] {
			if strings.HasPrefix(r, prefix) {
				return true
			}
		}
		return false
	}
	if !has("rds:ModifyDBClusterParameterGroup", "arn:aws:rds:*:*:cluster-pg:") {
		t.Error("ModifyDBClusterParameterGroup is not scoped to a cluster parameter group")
	}
	if !has("rds:RebootDBInstance", "arn:aws:rds:*:*:db:REPLACE_WITH_WRITER_INSTANCE") {
		t.Error("RebootDBInstance is not scoped to the Aurora writer")
	}
	for a, rs := range actions {
		if strings.HasPrefix(a, "rds:Modify") || a == "rds:RebootDBInstance" {
			for _, r := range rs {
				if r == "*" {
					t.Errorf("%s allowed on every resource", a)
				}
			}
		}
	}
}

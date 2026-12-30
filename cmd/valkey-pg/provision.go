package main

// valkey-pg add / status / remove: the "add a Valkey read replica" experience.
// Everything is created new, tagged valkey-pg-replica=<name>, and discovered by tag.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2t "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticache"
	ect "github.com/aws/aws-sdk-go-v2/service/elasticache/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdst "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smt "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
)

type clients struct {
	region string
	rds    *rds.Client
	ec2    *ec2.Client
	ec     *elasticache.Client
	iam    *iam.Client
	ssm    *ssm.Client
	s3     *s3.Client
	sm     *secretsmanager.Client
}

func newClients(ctx context.Context, region string) (*clients, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, err
	}
	return &clients{
		region: cfg.Region,
		rds:    rds.NewFromConfig(cfg), ec2: ec2.NewFromConfig(cfg), ec: elasticache.NewFromConfig(cfg),
		iam: iam.NewFromConfig(cfg), ssm: ssm.NewFromConfig(cfg), s3: s3.NewFromConfig(cfg), sm: secretsmanager.NewFromConfig(cfg),
	}, nil
}

// ---------- tiny terminal UI ----------

type steps struct {
	n, total int
	start    time.Time
}

func (s *steps) begin(msg string) time.Time {
	s.n++
	fmt.Printf("  [%d/%d] %s ", s.n, s.total, msg)
	return time.Now()
}

func (s *steps) ok(t time.Time, detail string) {
	if detail != "" {
		detail = "  " + detail
	}
	fmt.Printf("\033[32m✓\033[0m %s%s\n", dur(time.Since(t)), detail)
}

func dur(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	return fmt.Sprintf("(%s)", d.Round(time.Second))
}

func confirm(prompt string) bool {
	fmt.Printf("%s [y/N] ", prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

func tag(k, v string) ec2t.Tag { return ec2t.Tag{Key: aws.String(k), Value: aws.String(v)} }

var (
	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	identRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	dbInstRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,62}$`)
	secretArnRe = regexp.MustCompile(`^arn:aws[a-z-]*:secretsmanager:[a-z0-9-]+:[0-9]{12}:secret:(rds!(db|cluster)-)?[A-Za-z0-9/_+=.@-]+$`)
	hostRe      = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)
	typeRe      = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)+$`)
	sgRe        = regexp.MustCompile(`^sg-[0-9a-f]{8,17}$`)
	bucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// check rejects values that don't match: everything that reaches the proxy
// host's user-data or a shell command is validated first.
func check(what, v string, re *regexp.Regexp) error {
	if !re.MatchString(v) {
		return fmt.Errorf("invalid %s %q", what, v)
	}
	return nil
}

// ---------- valkey-pg add ----------

func cmdAdd(args []string) error {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	o := &addOpts{}
	fs.StringVar(&o.source, "source", "", "RDS for PostgreSQL DB instance, or Aurora PostgreSQL DB cluster (or one of its instances)")
	fs.StringVar(&o.upstream, "upstream", "", "any other PostgreSQL primary as host:port (self-managed, other clouds over a VPN); needs --name, --subnet-id, --db, --db-secret-arn")
	fs.StringVar(&o.name, "name", "", "replica name (default <source>-valkey; required with --upstream)")
	fs.StringVar(&o.dbSecret, "db-secret-arn", "", "Secrets Manager secret {username,password} for a role with REPLICATION (rds_replication on RDS and Aurora) and CREATE on the database (default with --source: the RDS-managed master secret)")
	fs.StringVar(&o.dbName, "db", "", "database to serve (default with --source: the instance's DBName or the cluster's DatabaseName)")
	fs.StringVar(&o.nodeType, "node-type", "cache.r8g.xlarge", "ElastiCache node type")
	fs.StringVar(&o.vkVersion, "valkey-version", "", "Valkey engine version (default: latest)")
	fs.StringVar(&o.proxyType, "proxy-instance-type", "c8g.2xlarge", "EC2 instance type for the proxy")
	fs.StringVar(&o.clientSGs, "client-sg", "", "comma-separated security groups allowed to connect (default: whoever can reach the primary on its port; with --upstream, whoever can reach --source-sg)")
	fs.StringVar(&o.image, "image", defaultImage(), "container image the proxy host runs, pinned to its digest before anything is created (default: this release's image; a build from source uploads --binary instead)")
	fs.StringVar(&o.bucket, "artifact-bucket", "", "S3 bucket for --binary or an --upstream-ca file (default: a private valkey-pg-artifacts-<account>-<region> bucket, created if missing)")
	fs.StringVar(&o.binary, "binary", "dist/valkey-pg-linux-arm64", "linux/arm64 valkey-pg binary to upload and run instead of --image (for a build from source)")
	fs.StringVar(&o.subnetID, "subnet-id", "", "with --upstream: private subnet for the proxy host and Valkey, with a route to the primary")
	fs.StringVar(&o.sourceSG, "source-sg", "", "with --upstream: the primary's security group, which gets one ingress rule from the proxy (default: you allow the proxy yourself)")
	fs.StringVar(&o.upstreamCA, "upstream-ca", "", "with --upstream: PEM file with the CA that signed the primary's certificate, or system for the host's public roots (default system)")
	fs.DurationVar(&o.maxStale, "max-staleness", 2*time.Second, "freshness window: each table's cached results refresh at most this often; a connection that writes through valkey-pg reads its own writes (0 = invalidate on every commit)")
	fs.DurationVar(&o.ttl, "ttl", 10*time.Minute, "backstop TTL for cached results")
	fs.IntVar(&o.l1mb, "l1-mb", 0, "optional in-process cache tier (MB)")
	fs.BoolVar(&o.yes, "yes", false, "don't ask before creating resources (listed before anything is created)")
	fs.BoolVar(&o.allowReboot, "allow-reboot", false, "with --yes: allow setting rds.logical_replication and rebooting the primary (the writer, on Aurora) without a prompt; --upstream never reboots")
	fs.StringVar(&o.region, "region", os.Getenv("AWS_REGION"), "AWS region")
	_ = fs.Parse(args)
	fs.Visit(func(f *flag.Flag) {
		o.imageSet = o.imageSet || f.Name == "image"
		o.binarySet = o.binarySet || f.Name == "binary"
	})
	if err := o.validate(); err != nil {
		return err
	}
	ctx := context.Background()
	c, err := newClients(ctx, o.region)
	if err != nil {
		return err
	}
	account, err := callerAccount(ctx, c)
	if err != nil {
		return err
	}
	if o.image != "" {
		if o.pinned, err = resolveImage(ctx, ghcr, o.image); err != nil {
			return err
		}
	} else if _, err := os.Stat(o.binary); err != nil {
		return fmt.Errorf("binary %s: %w (build with: make dist, or pass --image %s:<version>)", o.binary, err, imageRepo)
	}

	if o.upstream != "" {
		fmt.Printf("\nAdding Valkey read replica \033[1m%s\033[0m to PostgreSQL primary \033[1m%s\033[0m (%s)\n\n", o.name, o.upstream, c.region)
	} else {
		fmt.Printf("\nAdding Valkey read replica \033[1m%s\033[0m to \033[1m%s\033[0m (%s)\n\n", o.name, o.source, c.region) // RDS instance or Aurora cluster: step 1 says which
	}
	if o.bucket != "" {
		if err := check("--artifact-bucket", o.bucket, bucketRe); err != nil {
			return err
		}
		if _, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(o.bucket), ExpectedBucketOwner: aws.String(account)}); err != nil {
			return fmt.Errorf("--artifact-bucket %s is not in account %s: %w", o.bucket, account, err)
		}
	}
	st := &steps{total: 8, start: time.Now()}

	// 1. Source
	t := st.begin("Inspecting source")
	src, err := resolveSource(ctx, awsSource{c.rds, c.ec2}, o)
	if err != nil {
		return err
	}
	st.ok(t, src.detail)

	// 2. Logical replication
	t = st.begin("Checking logical replication")
	switch src.kind {
	case kindUpstream:
		st.ok(t, "can't be read from here; step 8 checks it")
		printUpstreamNeeds(o)
	default:
		if err := ensureLogicalReplication(ctx, c, src, o, st, t); err != nil {
			return err
		}
	}

	// Nothing billable exists yet: list what will be created and ask.
	// A bucket carries --binary or an --upstream-ca file. The image needs none.
	needBucket := o.pinned == "" || o.caPEM != nil
	autoBucket := needBucket && o.bucket == ""
	bucketLine := o.bucket
	if autoBucket {
		o.bucket = artifactBucketName(account, c.region) // created at step 6, after approval
		bucketLine = o.bucket + " (private, created if missing)"
	}
	fmt.Printf("\n      This creates, tagged valkey-pg-replica=%s:\n", o.name)
	fmt.Printf("        - ElastiCache for Valkey %s, one node, TLS + AUTH, in %s\n", o.nodeType, src.az)
	fmt.Printf("        - EC2 %s proxy host (no public IP), two security groups, an IAM role\n", o.proxyType)
	if needBucket {
		fmt.Printf("        - Secrets Manager secret valkey-pg/%s/valkey, S3 bucket %s\n", o.name, bucketLine)
	} else {
		fmt.Printf("        - Secrets Manager secret valkey-pg/%s/valkey\n", o.name)
	}
	if o.pinned != "" {
		fmt.Printf("        - the proxy host runs image %s (%s)\n", o.pinned, o.image)
	}
	switch {
	case src.kind != kindUpstream:
		fmt.Printf("        - on %s: one security-group rule, publication %s, event trigger valkey_pg_ddl, schema valkey_pg\n\n", src.id, publicationName(o.name))
	case len(src.dbSGs) > 0:
		fmt.Printf("        - on %s: one rule in security group %s, publication %s, event trigger valkey_pg_ddl, schema valkey_pg\n\n", src.id, src.dbSGs[0], publicationName(o.name))
	default:
		fmt.Printf("        - on %s: publication %s, event trigger valkey_pg_ddl, schema valkey_pg (no network change: you allow the proxy)\n\n", src.id, publicationName(o.name))
	}
	if !o.yes && !confirm("      Create these resources?") {
		return errors.New("aborted")
	}

	// 3. Network
	if existing, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2t.Filter{
		{Name: aws.String("tag:valkey-pg-replica"), Values: []string{o.name}}}}); err == nil && len(existing.SecurityGroups) > 0 {
		return fmt.Errorf("a replica named %s already exists or was partly created; run `valkey-pg remove --name %s` first", o.name, o.name)
	}
	dbPort := src.port
	t = st.begin("Creating security groups")
	if o.clientSGs == "" {
		srcs, err := sgSourcesOn(ctx, c, src.dbSGs, dbPort)
		if err != nil {
			return err
		}
		o.clientSGs = strings.Join(srcs, ",")
	}
	clients := splitNonEmpty(o.clientSGs)
	if len(clients) == 0 {
		return errors.New("no client security groups found; pass --client-sg")
	}
	for _, g := range clients {
		if err := check("--client-sg", g, sgRe); err != nil {
			return err
		}
	}
	extra := sourceTags(src)
	proxySG, err := createSG(ctx, c, src.vpcID, "valkey-pg-"+o.name+"-proxy", "valkey-pg Valkey replica proxy: Postgres wire protocol from app SGs only", o.name, src.id, extra...)
	if err != nil {
		return err
	}
	valkeySG, err := createSG(ctx, c, src.vpcID, "valkey-pg-"+o.name+"-valkey", "valkey-pg Valkey cache: only the valkey-pg proxy", o.name, src.id, extra...)
	if err != nil {
		return err
	}
	var perms []ec2t.IpPermission
	for _, g := range clients {
		perms = append(perms,
			ec2t.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(5432), ToPort: aws.Int32(5432), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(g), Description: aws.String("app clients")}}},
			ec2t.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(9187), ToPort: aws.Int32(9187), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(g), Description: aws.String("valkey-pg status (metrics only)")}}})
	}
	if _, err := c.ec2.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{GroupId: aws.String(proxySG), IpPermissions: perms}); err != nil {
		return err
	}
	if err := allowFromSG(ctx, c, valkeySG, proxySG, 6379, "valkey-pg proxy"); err != nil {
		return err
	}
	if len(src.dbSGs) > 0 {
		if err := allowFromSG(ctx, c, src.dbSGs[0], proxySG, dbPort, "valkey-pg replica "+o.name); err != nil {
			return err
		}
		st.ok(t, fmt.Sprintf("proxy %s (from %s), valkey %s, primary SG %s += proxy", proxySG, strings.Join(clients, ","), valkeySG, src.dbSGs[0]))
	} else {
		st.ok(t, fmt.Sprintf("proxy %s (from %s), valkey %s, primary not changed", proxySG, strings.Join(clients, ","), valkeySG))
		fmt.Printf("\n      Allow TCP %d to %s from security group %s if the primary is in this VPC\n", dbPort, src.host, proxySG)
		fmt.Printf("      or a peered one, or from the NAT address of %s if it has a public endpoint.\n", src.proxySubnet)
		fmt.Printf("      Step 8 waits for that, so do it now.\n\n")
	}

	// 4. Valkey
	t = st.begin("Creating ElastiCache for Valkey (TLS + AUTH)")
	if o.vkVersion == "" {
		o.vkVersion, err = latestValkey(ctx, c)
		if err != nil {
			return err
		}
	}
	token := randToken(40)
	secretName := "valkey-pg/" + o.name + "/valkey"
	secretValue := fmt.Sprintf(`{"password":%q}`, token)
	sec, err := c.sm.CreateSecret(ctx, &secretsmanager.CreateSecretInput{
		Name:         aws.String(secretName),
		Description:  aws.String("valkey-pg replica " + o.name + ": Valkey AUTH token"),
		SecretString: aws.String(secretValue),
		Tags:         []smt.Tag{{Key: aws.String("valkey-pg-replica"), Value: aws.String(o.name)}, {Key: aws.String("project"), Value: aws.String("valkey-pg")}},
	})
	if err != nil && strings.Contains(err.Error(), "scheduled for deletion") {
		// Left in its recovery window by an earlier remove: reuse it if it is ours.
		sec, err = reuseDeletedSecret(ctx, c, secretName, o.name, secretValue)
	}
	if err != nil {
		return err
	}
	rgID := o.name
	ectags := []ect.Tag{{Key: aws.String("valkey-pg-replica"), Value: aws.String(o.name)}, {Key: aws.String("project"), Value: aws.String("valkey-pg")}}
	_, err = c.ec.CreateCacheSubnetGroup(ctx, &elasticache.CreateCacheSubnetGroupInput{
		CacheSubnetGroupName: aws.String("valkey-pg-" + o.name), CacheSubnetGroupDescription: aws.String("valkey-pg " + o.name), SubnetIds: src.subnets, Tags: ectags,
	})
	if err != nil {
		return err
	}
	_, err = c.ec.CreateReplicationGroup(ctx, &elasticache.CreateReplicationGroupInput{
		ReplicationGroupId:          aws.String(rgID),
		ReplicationGroupDescription: aws.String("valkey-pg Valkey read replica for " + src.id),
		Engine:                      aws.String("valkey"),
		EngineVersion:               aws.String(o.vkVersion),
		CacheNodeType:               aws.String(o.nodeType),
		NumCacheClusters:            aws.Int32(1),
		CacheSubnetGroupName:        aws.String("valkey-pg-" + o.name),
		SecurityGroupIds:            []string{valkeySG},
		PreferredCacheClusterAZs:    []string{src.az},
		TransitEncryptionEnabled:    aws.Bool(true),
		AtRestEncryptionEnabled:     aws.Bool(true),
		AuthToken:                   aws.String(token),
		Tags:                        ectags,
	})
	if err != nil {
		return err
	}

	// 5. IAM (in parallel with cache creation)
	roleName := "valkey-pg-" + o.name + "-proxy"
	if err := createProxyRole(ctx, c, roleName, o.name, []string{o.dbSecret, aws.ToString(sec.ARN)}, o.bucket, account); err != nil {
		return err
	}
	if err := elasticache.NewReplicationGroupAvailableWaiter(c.ec).Wait(ctx, &elasticache.DescribeReplicationGroupsInput{ReplicationGroupId: aws.String(rgID)}, 30*time.Minute); err != nil {
		return err
	}
	rgo, err := c.ec.DescribeReplicationGroups(ctx, &elasticache.DescribeReplicationGroupsInput{ReplicationGroupId: aws.String(rgID)})
	if err != nil {
		return err
	}
	vkEndpoint := aws.ToString(rgo.ReplicationGroups[0].NodeGroups[0].PrimaryEndpoint.Address)
	if err := check("valkey endpoint", vkEndpoint, hostRe); err != nil {
		return err
	}
	st.ok(t, fmt.Sprintf("valkey %s %s", o.vkVersion, o.nodeType))
	t = st.begin("Created IAM role for the proxy")
	switch {
	case o.pinned == "":
		st.ok(t, roleName+" (SSM, read 2 secrets, read binary)")
	case needBucket:
		st.ok(t, roleName+" (SSM, read 2 secrets, read CA bundle)")
	default:
		st.ok(t, roleName+" (SSM, read 2 secrets)")
	}

	// 6. Binary, or the pinned image (plus an --upstream-ca file)
	if autoBucket {
		if _, err = ensureArtifactBucket(ctx, c, account); err != nil {
			return fmt.Errorf("artifact bucket: %w", err)
		}
	}
	ca := caFor(src.kind, o.caPEM, o.name)
	key := "valkey-pg/" + o.name + "/valkey-pg"
	var binSHA string
	if o.pinned == "" {
		t = st.begin("Uploading valkey-pg binary")
		bin, err := os.ReadFile(o.binary)
		if err != nil {
			return err
		}
		if binSHA, err = putArtifact(ctx, c, o.bucket, key, account, bin); err != nil {
			return err
		}
	} else {
		t = st.begin("Pinning proxy image")
	}
	what := "s3://" + o.bucket + "/" + key
	if o.pinned != "" {
		what = o.pinned
	}
	if ca.mode == caFile {
		if ca.sha, err = putArtifact(ctx, c, o.bucket, ca.key, account, o.caPEM); err != nil {
			return err
		}
		what += fmt.Sprintf(", CA bundle s3://%s/%s", o.bucket, ca.key)
	}
	st.ok(t, what)

	// 7. Proxy host
	t = st.begin("Launching proxy host")
	ami, err := c.ssm.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64")})
	if err != nil {
		return err
	}
	// The proxy host has no public IP and sits in a private subnet; its security
	// group admits 5432/9187 only from the client security groups above.
	sargs := serveArgs(publicationName(o.name), src.host, src.port, ca.path(), o.dbName, o.dbSecret, vkEndpoint, aws.ToString(sec.ARN), o.ttl, o.maxStale, o.l1mb, c.region)
	instTags := append([]ec2t.Tag{
		tag("Name", "valkey-pg-"+o.name), tag("valkey-pg-replica", o.name), tag("valkey-pg-source", src.id), tag("project", "valkey-pg"),
		tag("valkey-pg-db", o.dbName), tag("valkey-pg-db-secret", o.dbSecret)}, extra...)
	if o.bucket != "" {
		instTags = append(instTags, tag("valkey-pg-bucket", o.bucket))
	}
	var ud string
	if o.pinned != "" {
		if err := check("pinned image", o.pinned, pinnedImageRe); err != nil {
			return err
		}
		ud = imageUserData(o.pinned, o.bucket, c.region, account, sargs, ca)
		instTags = append(instTags, tag("valkey-pg-image", o.pinned))
	} else {
		ud = userData(o.bucket, key, c.region, account, binSHA, sargs, ca)
	}
	var inst *ec2.RunInstancesOutput
	for attempt := 0; attempt < 10; attempt++ { // instance profile propagation is eventually consistent
		inst, err = c.ec2.RunInstances(ctx, &ec2.RunInstancesInput{
			ImageId: ami.Parameter.Value, InstanceType: ec2t.InstanceType(o.proxyType), MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
			NetworkInterfaces: []ec2t.InstanceNetworkInterfaceSpecification{{DeviceIndex: aws.Int32(0), SubnetId: aws.String(src.proxySubnet),
				Groups: []string{proxySG}, AssociatePublicIpAddress: aws.Bool(false), DeleteOnTermination: aws.Bool(true)}},
			IamInstanceProfile: &ec2t.IamInstanceProfileSpecification{Name: aws.String(roleName)},
			MetadataOptions:    &ec2t.InstanceMetadataOptionsRequest{HttpTokens: ec2t.HttpTokensStateRequired},
			Monitoring:         &ec2t.RunInstancesMonitoringEnabled{Enabled: aws.Bool(true)},
			UserData:           aws.String(base64.StdEncoding.EncodeToString([]byte(ud))),
			BlockDeviceMappings: []ec2t.BlockDeviceMapping{{DeviceName: aws.String("/dev/xvda"),
				Ebs: &ec2t.EbsBlockDevice{VolumeSize: aws.Int32(20), VolumeType: ec2t.VolumeTypeGp3, Encrypted: aws.Bool(true)}}},
			TagSpecifications: []ec2t.TagSpecification{{ResourceType: ec2t.ResourceTypeInstance, Tags: instTags}},
		})
		if err == nil || !strings.Contains(err.Error(), "Invalid IAM Instance Profile") {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if err != nil {
		return err
	}
	iid := aws.ToString(inst.Instances[0].InstanceId)
	if err := ec2.NewInstanceRunningWaiter(c.ec2).Wait(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{iid}}, 10*time.Minute); err != nil {
		return err
	}
	io, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{iid}})
	if err != nil {
		return err
	}
	host := aws.ToString(io.Reservations[0].Instances[0].PrivateDnsName)
	st.ok(t, fmt.Sprintf("%s %s %s", iid, o.proxyType, host))

	// 8. Ready
	t = st.begin("Waiting for the change stream")
	sd, err := waitReady(ctx, c, iid, o)
	if err != nil {
		return err
	}
	st.ok(t, fmt.Sprintf("%d tables cacheable of %d, applied LSN %s", sd.TablesCachable, sd.TablesKnown, sd.AppliedLSN))

	fmt.Printf("\n\033[1mValkey read replica %s is ready\033[0m  (%s total)\n\n", o.name, time.Since(st.start).Round(time.Second))
	fmt.Printf("  Endpoint   %s:5432\n", host)
	fmt.Printf("  Connect    postgres://<user>@%s:5432/%s?sslmode=require\n", host, o.dbName)
	fmt.Printf("  Freshness  %s\n", freshnessLine(o.maxStale))
	if !sd.DDLTrigger {
		fmt.Printf("  Schema     no DDL event trigger (it needs superuser): schema changes are found by polling every %s,\n", cdc.CatalogEveryDegraded)
		fmt.Printf("             so for up to that long results can have the old shape. To fix, a superuser runs\n")
		fmt.Printf("             valkey-pg install-ddl-trigger --upstream %s:%d --db %s once\n", src.host, src.port, o.dbName)
	}
	fmt.Printf("\n  Swap this in wherever you use your read replica endpoint. Writes can keep going to the primary,\n")
	fmt.Printf("  or through this endpoint (it forwards them and keeps read-your-writes per connection).\n")
	fmt.Printf("\n  valkey-pg status --name %s     valkey-pg remove --name %s\n\n", o.name, o.name)
	return nil
}

// ensureLogicalReplication turns on rds.logical_replication on an RDS DB
// instance or Aurora cluster, rebooting only with approval.
func ensureLogicalReplication(ctx context.Context, c *clients, src *pgSource, o *addOpts, st *steps, t time.Time) error {
	cluster := src.kind == kindAuroraCluster
	pg := src.paramGroup
	var val string
	var err error
	if cluster {
		val, err = clusterParam(ctx, c.rds, pg, "rds.logical_replication")
	} else {
		val, err = dbParam(ctx, c.rds, pg, "rds.logical_replication")
	}
	if err != nil {
		return err
	}
	if val == "1" && src.applyStatus == "in-sync" {
		st.ok(t, "already on")
		return nil
	}
	if val == "1" {
		// Set but not applied, or the group has other pending changes:
		// a reboot applies every pending parameter change, not only ours.
		who := "the group"
		if cluster {
			who = "writer " + src.writer
		}
		fmt.Printf("\n      rds.logical_replication is 1 in %q, but %s reports %q.\n", pg, who, src.applyStatus)
		fmt.Printf("      A reboot applies every pending parameter change in that group, not only this one.\n")
	}
	fmt.Println()
	fmt.Printf("\n      \033[33mLogical replication is off on %s.\033[0m The Valkey replica keeps itself fresh\n", src.id)
	fmt.Printf("      from the primary's change stream, which needs rds.logical_replication=1.\n")
	if cluster {
		fmt.Printf("      This sets it in DB cluster parameter group %q and \033[1mreboots writer %s\033[0m\n", pg, src.writer)
		fmt.Printf("      (typically 1-3 minutes during which the cluster endpoint rejects connections).\n")
		fmt.Printf("      Readers stay up on Aurora versions with read availability. Other clusters\n")
		fmt.Printf("      using %q get the change at their next reboot.\n\n", pg)
		if strings.HasPrefix(pg, "default.") {
			return fmt.Errorf("%s uses default DB cluster parameter group %s, which can't be modified: create a custom DB cluster parameter group, attach it, then re-run", src.id, pg)
		}
	} else {
		fmt.Printf("      This sets it in parameter group %q and \033[1mreboots %s\033[0m\n", pg, src.id)
		fmt.Printf("      (typically 1-3 minutes during which the primary rejects connections).\n")
		fmt.Printf("      Other instances using %q get the change at their next reboot.\n\n", pg)
		if strings.HasPrefix(pg, "default.") {
			return fmt.Errorf("%s uses default parameter group %s, which can't be modified: create a custom group, attach it, then re-run", src.id, pg)
		}
	}
	switch {
	case o.yes && !o.allowReboot:
		return errors.New("the primary needs a reboot: re-run with --allow-reboot to approve it, or without --yes to be asked")
	case !o.yes && !confirm("      Change the parameter and reboot now?"):
		return errors.New("aborted: logical replication is required")
	}
	if val != "1" {
		in := []rdst.Parameter{{ParameterName: aws.String("rds.logical_replication"), ParameterValue: aws.String("1"), ApplyMethod: rdst.ApplyMethodPendingReboot}}
		if cluster {
			_, err = c.rds.ModifyDBClusterParameterGroup(ctx, &rds.ModifyDBClusterParameterGroupInput{DBClusterParameterGroupName: aws.String(pg), Parameters: in})
		} else {
			_, err = c.rds.ModifyDBParameterGroup(ctx, &rds.ModifyDBParameterGroupInput{DBParameterGroupName: aws.String(pg), Parameters: in})
		}
		if err != nil {
			return err
		}
		if cluster {
			// A reboot before the writer sees the change would not apply it.
			_, _ = waitWriterParamStatus(ctx, c, src, "pending-reboot", 2*time.Minute)
		} else {
			time.Sleep(5 * time.Second)
		}
	}
	t2 := time.Now()
	fmt.Printf("      rebooting %s ... ", src.writer)
	// A parameter change can put the instance in "modifying" for a moment.
	if err := rds.NewDBInstanceAvailableWaiter(c.rds).Wait(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(src.writer)}, 20*time.Minute); err != nil {
		return err
	}
	if _, err := c.rds.RebootDBInstance(ctx, &rds.RebootDBInstanceInput{DBInstanceIdentifier: aws.String(src.writer)}); err != nil {
		return err
	}
	time.Sleep(20 * time.Second)
	if err := rds.NewDBInstanceAvailableWaiter(c.rds).Wait(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(src.writer)}, 20*time.Minute); err != nil {
		return err
	}
	if cluster {
		if s, err := waitWriterParamStatus(ctx, c, src, "in-sync", 5*time.Minute); err != nil || s != "in-sync" {
			return fmt.Errorf("writer %s still reports %q for %s after the reboot (%v): check the cluster, then re-run", src.writer, s, pg, err)
		}
	}
	fmt.Printf("\033[32m✓\033[0m back after %s\n", time.Since(t2).Round(time.Second))
	return nil
}

// waitWriterParamStatus polls the writer's DB cluster parameter group status
// until it reads want or the timeout passes, and returns the last status seen.
func waitWriterParamStatus(ctx context.Context, c *clients, src *pgSource, want string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		co, err := c.rds.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{DBClusterIdentifier: aws.String(src.id)})
		if err != nil {
			return last, err
		}
		for _, m := range co.DBClusters[0].DBClusterMembers {
			if aws.ToString(m.DBInstanceIdentifier) == src.writer {
				last = aws.ToString(m.DBClusterParameterGroupStatus)
			}
		}
		if last == want || time.Now().After(deadline) {
			return last, nil
		}
		time.Sleep(5 * time.Second)
	}
}

// printUpstreamNeeds lists what an --upstream primary must already have:
// valkey-pg can't read or change its settings from the operator's machine.
func printUpstreamNeeds(o *addOpts) {
	fmt.Printf("\n      valkey-pg never changes settings on %s and never restarts it. Step 8 needs:\n", o.upstream)
	fmt.Printf("        - wal_level=logical (changing it takes a PostgreSQL restart)\n")
	fmt.Printf("        - the role in %s with REPLICATION and CREATE on database %s\n", o.dbSecret, o.dbName)
	fmt.Printf("        - optionally superuser for that role, or valkey-pg install-ddl-trigger run once as a superuser, for the\n")
	fmt.Printf("          DDL event trigger that flushes the cache on schema changes (without it valkey-pg polls every %s)\n", cdc.CatalogEveryDegraded)
	fmt.Printf("        - TLS that verifies against %s for host %s\n", caLabel(o.upstreamCA), o.upHost)
	fmt.Printf("      If one is missing, step 8 stops and names it.\n")
}

func caLabel(ca string) string {
	if ca == "system" {
		return "the system roots"
	}
	return ca
}

// waitReady polls the proxy's status until the change stream runs. A blocker
// seen twice in a row stops the wait early: those need a fix on the primary.
func waitReady(ctx context.Context, c *clients, iid string, o *addOpts) (statusDoc, error) {
	var sd statusDoc
	deadline := time.Now().Add(10 * time.Minute)
	seen := ""
	for {
		sd = statusDoc{}
		out, err := ssmRun(ctx, c, iid, []string{"curl -s --max-time 2 localhost:9187/status"}, 60*time.Second)
		if err == nil && json.Unmarshal([]byte(out), &sd) == nil {
			if sd.Ready {
				return sd, nil
			}
			if b := sd.CDCBlocker; b != "" && b != cdc.BlockerUnreachable && b == seen {
				return sd, notReady(ctx, c, iid, o, b, 10)
			}
			seen = sd.CDCBlocker
		}
		if time.Now().After(deadline) {
			return sd, notReady(ctx, c, iid, o, sd.CDCBlocker, 30)
		}
		time.Sleep(10 * time.Second)
	}
}

func notReady(ctx context.Context, c *clients, iid string, o *addOpts, blocker string, lines int) error {
	logs, _ := ssmRun(ctx, c, iid, []string{fmt.Sprintf("journalctl -u valkey-pg --no-pager -n %d; tail -20 /var/log/cloud-init-output.log", lines)}, 60*time.Second)
	if blocker == "" {
		return fmt.Errorf("proxy did not become ready; last logs:\n%s", logs)
	}
	return fmt.Errorf("proxy did not become ready: %s\n"+
		"  The proxy keeps retrying, so after the fix `valkey-pg status --name %s` shows ready.\n"+
		"  To undo everything instead, run `valkey-pg remove --name %s`. Last logs:\n%s",
		cdc.Hint(blocker), o.name, o.name, logs)
}

func freshnessLine(d time.Duration) string {
	if d <= 0 {
		return "invalidate on every commit (results lag the primary by the change-stream delay, typically ms)"
	}
	return fmt.Sprintf("results may lag the primary by up to %s (+ change-stream delay); a connection that writes through valkey-pg reads its own writes", d)
}

// putArtifact uploads b and returns its SHA-256, which user-data checks.
func putArtifact(ctx context.Context, c *clients, bucket, key, account string, b []byte) (string, error) {
	sum := sha256.Sum256(b)
	_, err := c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(b), ExpectedBucketOwner: aws.String(account)})
	return hex.EncodeToString(sum[:]), err
}

// How the proxy host gets the CA bundle that verifies the upstream.
const (
	caRDS    = "rds"    // the RDS global bundle, downloaded on the host
	caFile   = "file"   // --upstream-ca, uploaded next to the binary and checksum-verified
	caSystem = "system" // the host's system roots (public CAs)
)

type caFetch struct {
	mode, key, sha string
}

func caFor(kind sourceKind, pemFile []byte, replica string) caFetch {
	switch {
	case kind != kindUpstream:
		return caFetch{mode: caRDS}
	case pemFile != nil:
		return caFetch{mode: caFile, key: "valkey-pg/" + replica + "/upstream-ca.pem"}
	}
	return caFetch{mode: caSystem}
}

// path is the --upstream-ca value for valkey-pg serve.
func (c caFetch) path() string {
	switch c.mode {
	case caRDS:
		return "/opt/valkey-pg/rds-ca.pem"
	case caFile:
		return "/opt/valkey-pg/upstream-ca.pem"
	}
	return "system"
}

func serveArgs(pub, host string, port int32, ca, db, dbSecret, valkey, valkeySecret string, ttl, maxStale time.Duration, l1mb int, region string) string {
	return fmt.Sprintf("--publication %s --listen 0.0.0.0:5432 --status-listen 0.0.0.0:9187 --upstream %s:%d --upstream-ca %s --db %s --db-secret-arn %s --valkey %s:6379 --valkey-tls --valkey-secret-arn %s --ttl %s --max-staleness %s --l1-mb %d --region %s",
		pub, host, port, ca, db, dbSecret, valkey, valkeySecret, ttl, maxStale, l1mb, region)
}

// fetchCAScript puts the CA bundle that verifies the upstream on the host:
// the RDS global bundle, or the --upstream-ca file checked against its SHA-256.
func fetchCAScript(bucket, region, account string, ca caFetch) string {
	switch ca.mode {
	case caRDS:
		return "curl -fsSL --retry 10 -o /opt/valkey-pg/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem\n"
	case caFile:
		return fmt.Sprintf(`for i in $(seq 1 30); do aws s3api get-object --bucket %[1]s --key %[2]s --expected-bucket-owner %[4]s --region %[3]s /opt/valkey-pg/upstream-ca.pem >/dev/null && break || sleep 5; done
echo "%[5]s  /opt/valkey-pg/upstream-ca.pem" | sha256sum -c -
chmod 644 /opt/valkey-pg/upstream-ca.pem
`, bucket, ca.key, region, account, ca.sha)
	}
	return ""
}

func userData(bucket, key, region, account, sha, serveArgs string, ca caFetch) string {
	return fmt.Sprintf(`#!/bin/bash
set -euxo pipefail
mkdir -p /opt/valkey-pg
for i in $(seq 1 30); do aws s3api get-object --bucket %[1]s --key %[2]s --expected-bucket-owner %[5]s --region %[3]s /opt/valkey-pg/valkey-pg >/dev/null && break || sleep 5; done
echo "%[6]s  /opt/valkey-pg/valkey-pg" | sha256sum -c -
chmod 755 /opt/valkey-pg/valkey-pg
%[7]scat >/etc/sysctl.d/90-valkey-pg.conf <<'EOF'
net.core.somaxconn = 4096
net.ipv4.tcp_max_syn_backlog = 4096
net.ipv4.ip_local_port_range = 10000 65000
EOF
sysctl --system
cat >/etc/systemd/system/valkey-pg.service <<'EOF'
[Unit]
Description=valkey-pg Valkey read replica for PostgreSQL
After=network-online.target
Wants=network-online.target
[Service]
Environment=AWS_REGION=%[3]s
Environment=GOMAXPROCS=0
ExecStart=/opt/valkey-pg/valkey-pg serve %[4]s
Restart=always
RestartSec=2
LimitNOFILE=1048576
DynamicUser=yes
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now valkey-pg
`, bucket, key, region, serveArgs, account, sha, fetchCAScript(bucket, region, account, ca))
}

// ---------- valkey-pg status ----------

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	name := fs.String("name", "", "replica name")
	region := fs.String("region", os.Getenv("AWS_REGION"), "AWS region")
	asJSON := fs.Bool("json", false, "print the raw status document")
	_ = fs.Parse(args)
	ctx := context.Background()
	c, err := newClients(ctx, *region)
	if err != nil {
		return err
	}
	inst, err := findInstance(ctx, c, *name)
	if err != nil {
		return err
	}
	iid := aws.ToString(inst.InstanceId)
	out, err := ssmRun(ctx, c, iid, []string{"curl -s --max-time 2 localhost:9187/status"}, 60*time.Second)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(out)
		return nil
	}
	var d statusDoc
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		return fmt.Errorf("status: %w: %s", err, out)
	}
	h, m := d.Counters["hits"], d.Counters["misses"]
	var bypass int64
	type kv struct {
		k string
		v int64
	}
	var reasons []kv
	for k, v := range d.Counters {
		if strings.HasPrefix(k, "bypass:") {
			bypass += v
			reasons = append(reasons, kv{strings.TrimPrefix(k, "bypass:"), v})
		}
	}
	sort.Slice(reasons, func(i, j int) bool { return reasons[i].v > reasons[j].v })
	total := h + m + bypass
	pct := func(x int64) string {
		if total == 0 {
			return "-"
		}
		return fmt.Sprintf("%.1f%%", 100*float64(x)/float64(total))
	}
	state := "\033[32mready\033[0m"
	if !d.Ready {
		state = "\033[31mnot ready (all reads forwarded to primary)\033[0m"
	}
	fmt.Printf("\n  %s  %s  source=%s\n", *name, state, replicaFromTags(inst.Tags).label())
	if !d.Ready && d.CDCBlocker != "" {
		fmt.Printf("  blocked         %s\n", cdc.Hint(d.CDCBlocker))
	}
	fmt.Printf("  endpoint        %s:5432\n", aws.ToString(inst.PrivateDnsName))
	fmt.Printf("  sessions        %d\n", d.Sessions)
	fmt.Printf("  reads           %d  hit %s  miss %s  bypass %s\n", total, pct(h), pct(m), pct(bypass))
	for i, r := range reasons {
		if i == 5 {
			break
		}
		fmt.Printf("                    bypass %-24s %d\n", r.k, r.v)
	}
	if lag, ok := d.CDCLag.(map[string]any); ok {
		fmt.Printf("  change stream   lag p50 %.1f ms  p99 %.1f ms  last commit %.1fs ago  lsn %s\n", lag["p50_ms"], lag["p99_ms"], d.LastCommitAgo, d.AppliedLSN)
	}
	if hl, ok := d.HitLatency.(map[string]any); ok {
		fmt.Printf("  hit latency     p50 %.3f ms  p99 %.3f ms (inside proxy)\n", hl["p50_ms"], hl["p99_ms"])
	}
	fmt.Printf("  tables          %d cacheable of %d\n", d.TablesCachable, d.TablesKnown)
	if d.Ready {
		trig := "active, flushes the cache in the DDL's transaction"
		if !d.DDLTrigger {
			trig = fmt.Sprintf("missing, schema changes found by polling every %s (valkey-pg install-ddl-trigger as a superuser fixes it)", cdc.CatalogEveryDegraded)
		}
		fmt.Printf("  ddl trigger     %s\n", trig)
	}
	fmt.Printf("  valkey memory   %s\n\n", d.ValkeyMemory)
	return nil
}

// ---------- valkey-pg remove ----------

func cmdRemove(args []string) error {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	name := fs.String("name", "", "replica name")
	yes := fs.Bool("yes", false, "don't prompt")
	region := fs.String("region", os.Getenv("AWS_REGION"), "AWS region")
	_ = fs.Parse(args)
	if !nameRe.MatchString(*name) {
		return fmt.Errorf("--name must match %s", nameRe)
	}
	ctx := context.Background()
	c, err := newClients(ctx, *region)
	if err != nil {
		return err
	}
	inst, _ := findInstance(ctx, c, *name)
	var sgs []ec2t.SecurityGroup
	if out, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2t.Filter{{Name: aws.String("tag:valkey-pg-replica"), Values: []string{*name}}}}); err == nil {
		sgs = out.SecurityGroups
	}
	tagSets := [][]ec2t.Tag{}
	if inst != nil {
		tagSets = append(tagSets, inst.Tags)
	}
	for _, g := range sgs {
		tagSets = append(tagSets, g.Tags)
	}
	rs := replicaFromTags(tagSets...)
	fmt.Printf("\nThis deletes Valkey replica %s:\n", *name)
	if inst != nil {
		fmt.Printf("  - EC2 proxy %s\n", aws.ToString(inst.InstanceId))
	}
	fmt.Printf("  - ElastiCache replication group %s and subnet group valkey-pg-%s\n", *name, *name)
	for _, g := range sgs {
		fmt.Printf("  - security group %s (%s)\n", aws.ToString(g.GroupId), aws.ToString(g.GroupName))
	}
	fmt.Printf("  - IAM role/profile valkey-pg-%s-proxy, secret valkey-pg/%s/valkey\n", *name, *name)
	fmt.Printf("  Only resources tagged valkey-pg-replica=%s are deleted.\n", *name)
	switch {
	case rs.kind != kindUpstream:
		fmt.Printf("  - on the primary: publication %s, the SG rule for the proxy, and (if no other valkey-pg replica remains) event trigger valkey_pg_ddl and schema valkey_pg\n", publicationName(*name))
		fmt.Printf("  The primary itself, its data, and rds.logical_replication are left as they are.\n\n")
	case rs.sourceSG != "":
		fmt.Printf("  - on the primary: publication %s, the proxy's rule in %s, and (if no other valkey-pg replica remains) event trigger valkey_pg_ddl and schema valkey_pg\n", publicationName(*name), rs.sourceSG)
		fmt.Printf("  The primary itself, its data, and wal_level are left as they are.\n\n")
	default:
		fmt.Printf("  - on the primary: publication %s, and (if no other valkey-pg replica remains) event trigger valkey_pg_ddl and schema valkey_pg\n", publicationName(*name))
		fmt.Printf("  The primary itself, its data, wal_level and any network rule you added for the proxy are left as they are.\n\n")
	}
	if !*yes && !confirm("Delete these?") {
		return errors.New("aborted")
	}
	st := &steps{total: 5, start: time.Now()}
	var proxySG string
	for _, g := range sgs {
		if strings.HasSuffix(aws.ToString(g.GroupName), "-proxy") {
			proxySG = aws.ToString(g.GroupId)
		}
	}

	t := st.begin("Cleaning up the primary")
	if inst != nil && inst.State != nil && inst.State.Name == ec2t.InstanceStateNameRunning {
		// Arguments come from the unit file valkey-pg wrote, never from tags.
		cmd := "/opt/valkey-pg/valkey-pg dbclean --from-unit /etc/systemd/system/valkey-pg.service"
		if out, err := ssmRun(ctx, c, aws.ToString(inst.InstanceId), []string{"systemctl stop valkey-pg || true", cmd}, 120*time.Second); err != nil {
			fmt.Printf("\n      warning: %v %s\n", err, out)
		}
	}
	if proxySG != "" && rs.id != "" {
		groups, port := sourceRuleTargets(ctx, c, rs)
		for _, g := range groups {
			_, _ = c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: aws.String(g),
				IpPermissions: []ec2t.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(port), ToPort: aws.Int32(port), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(proxySG)}}}}})
		}
	}
	if inst == nil {
		fmt.Printf("\n      no running proxy host: if publication %s still exists on the primary, run\n", publicationName(*name))
		fmt.Printf("      `valkey-pg dbclean --publication %s ...` from a host that can reach it.\n", publicationName(*name))
	}
	st.ok(t, "")

	t = st.begin("Terminating proxy host")
	if inst != nil {
		iid := aws.ToString(inst.InstanceId)
		if _, err := c.ec2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{iid}}); err == nil {
			_ = ec2.NewInstanceTerminatedWaiter(c.ec2).Wait(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{iid}}, 10*time.Minute)
		}
		if b := tagVal(inst.Tags, "valkey-pg-bucket"); b != "" {
			_, _ = c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b), Key: aws.String("valkey-pg/" + *name + "/valkey-pg")})
			if rs.kind == kindUpstream {
				_, _ = c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b), Key: aws.String(caFor(kindUpstream, []byte{}, *name).key)})
			}
		}
	}
	st.ok(t, "")

	t = st.begin("Deleting Valkey")
	// Only delete ElastiCache resources valkey-pg tagged as this replica's.
	var skipped []string
	if rg, err := c.ec.DescribeReplicationGroups(ctx, &elasticache.DescribeReplicationGroupsInput{ReplicationGroupId: name}); err == nil && len(rg.ReplicationGroups) > 0 {
		if ownedEC(ctx, c, aws.ToString(rg.ReplicationGroups[0].ARN), *name) {
			if _, err := c.ec.DeleteReplicationGroup(ctx, &elasticache.DeleteReplicationGroupInput{ReplicationGroupId: name}); err == nil {
				_ = elasticache.NewReplicationGroupDeletedWaiter(c.ec).Wait(ctx, &elasticache.DescribeReplicationGroupsInput{ReplicationGroupId: name}, 30*time.Minute)
			}
		} else {
			skipped = append(skipped, "replication group "+*name+" (not tagged valkey-pg-replica="+*name+")")
		}
	}
	if sg, err := c.ec.DescribeCacheSubnetGroups(ctx, &elasticache.DescribeCacheSubnetGroupsInput{CacheSubnetGroupName: aws.String("valkey-pg-" + *name)}); err == nil && len(sg.CacheSubnetGroups) > 0 {
		if ownedEC(ctx, c, aws.ToString(sg.CacheSubnetGroups[0].ARN), *name) {
			_, _ = c.ec.DeleteCacheSubnetGroup(ctx, &elasticache.DeleteCacheSubnetGroupInput{CacheSubnetGroupName: aws.String("valkey-pg-" + *name)})
		} else {
			skipped = append(skipped, "cache subnet group valkey-pg-"+*name)
		}
	}
	st.ok(t, strings.Join(skipped, "; "))

	t = st.begin("Deleting security groups, IAM, secret")
	for _, g := range sgs { // valkey SG references proxy SG: drop rules first
		if len(g.IpPermissions) > 0 {
			_, _ = c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: g.GroupId, IpPermissions: g.IpPermissions})
		}
	}
	for _, g := range sgs {
		for i := 0; i < 10; i++ {
			if _, err := c.ec2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: g.GroupId}); err == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
	}
	var leftover []string
	switch owned, found := ownedRole(ctx, c, "valkey-pg-"+*name+"-proxy", *name); {
	case owned:
		deleteProxyRole(ctx, c, "valkey-pg-"+*name+"-proxy")
	case found:
		leftover = append(leftover, "IAM role valkey-pg-"+*name+"-proxy kept (not tagged valkey-pg-replica="+*name+")")
	}
	secretID := "valkey-pg/" + *name + "/valkey"
	if ds, err := c.sm.DescribeSecret(ctx, &secretsmanager.DescribeSecretInput{SecretId: aws.String(secretID)}); err == nil {
		owned := false
		for _, tg := range ds.Tags {
			owned = owned || (aws.ToString(tg.Key) == "valkey-pg-replica" && aws.ToString(tg.Value) == *name)
		}
		if owned {
			// The token only protects the cache deleted above; nothing to recover.
			_, _ = c.sm.DeleteSecret(ctx, &secretsmanager.DeleteSecretInput{SecretId: aws.String(secretID), ForceDeleteWithoutRecovery: aws.Bool(true)})
		} else {
			leftover = append(leftover, "secret "+secretID+" (not tagged)")
		}
	}
	st.ok(t, strings.Join(leftover, "; "))
	t = st.begin("Done")
	st.ok(t, fmt.Sprintf("removed in %s", time.Since(st.start).Round(time.Second)))
	return nil
}

// sourceRuleTargets finds the security groups that hold the proxy's ingress
// rule and the port it opens, from the source the replica was added to.
func sourceRuleTargets(ctx context.Context, c *clients, rs replicaSource) ([]string, int32) {
	var groups []string
	switch rs.kind {
	case kindUpstream:
		if rs.sourceSG == "" {
			return nil, 0
		}
		if _, port, err := splitUpstream(rs.id); err == nil {
			return []string{rs.sourceSG}, port
		}
	case kindAuroraCluster:
		if co, err := c.rds.DescribeDBClusters(ctx, &rds.DescribeDBClustersInput{DBClusterIdentifier: aws.String(rs.id)}); err == nil && len(co.DBClusters) > 0 {
			for _, g := range co.DBClusters[0].VpcSecurityGroups {
				groups = append(groups, aws.ToString(g.VpcSecurityGroupId))
			}
			return groups, aws.ToInt32(co.DBClusters[0].Port)
		}
	default:
		if dbo, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(rs.id)}); err == nil && len(dbo.DBInstances) > 0 {
			db := dbo.DBInstances[0]
			for _, g := range db.VpcSecurityGroups {
				groups = append(groups, aws.ToString(g.VpcSecurityGroupId))
			}
			if db.Endpoint != nil {
				return groups, aws.ToInt32(db.Endpoint.Port)
			}
		}
	}
	return nil, 0
}

// publicationName gives every replica its own publication, so removing one
// replica never touches another one attached to the same database.
func publicationName(replica string) string {
	return "valkey_pg_" + strings.ReplaceAll(replica, "-", "_")
}

// ---------- helpers ----------

func dbParam(ctx context.Context, api rds.DescribeDBParametersAPIClient, group, name string) (string, error) {
	p := rds.NewDescribeDBParametersPaginator(api, &rds.DescribeDBParametersInput{DBParameterGroupName: aws.String(group)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "", err
		}
		for _, prm := range page.Parameters {
			if aws.ToString(prm.ParameterName) == name {
				return aws.ToString(prm.ParameterValue), nil
			}
		}
	}
	return "", nil
}

func clusterParam(ctx context.Context, api rds.DescribeDBClusterParametersAPIClient, group, name string) (string, error) {
	p := rds.NewDescribeDBClusterParametersPaginator(api, &rds.DescribeDBClusterParametersInput{DBClusterParameterGroupName: aws.String(group)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "", err
		}
		for _, prm := range page.Parameters {
			if aws.ToString(prm.ParameterName) == name {
				return aws.ToString(prm.ParameterValue), nil
			}
		}
	}
	return "", nil
}

func sgSourcesOn(ctx context.Context, c *clients, sgs []string, port int32) ([]string, error) {
	out, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: sgs})
	if err != nil {
		return nil, err
	}
	ownedByValkeyPG := map[string]bool{} // other valkey-pg proxies reach the primary too; they are not clients
	if tagged, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2t.Filter{{Name: aws.String("tag-key"), Values: []string{"valkey-pg-replica"}}}}); err == nil {
		for _, g := range tagged.SecurityGroups {
			ownedByValkeyPG[aws.ToString(g.GroupId)] = true
		}
	}
	seen := map[string]bool{}
	var res []string
	for _, g := range out.SecurityGroups {
		for _, p := range g.IpPermissions {
			if p.FromPort == nil || aws.ToInt32(p.FromPort) > port || aws.ToInt32(p.ToPort) < port {
				continue
			}
			for _, pair := range p.UserIdGroupPairs {
				id := aws.ToString(pair.GroupId)
				if !seen[id] && !ownedByValkeyPG[id] {
					seen[id] = true
					res = append(res, id)
				}
			}
		}
	}
	return res, nil
}

func createSG(ctx context.Context, c *clients, vpc, name, desc, replica, source string, extra ...ec2t.Tag) (string, error) {
	tags := append([]ec2t.Tag{tag("Name", name), tag("valkey-pg-replica", replica), tag("valkey-pg-source", source), tag("project", "valkey-pg")}, extra...)
	out, err := c.ec2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String(name), Description: aws.String(desc), VpcId: aws.String(vpc),
		TagSpecifications: []ec2t.TagSpecification{{ResourceType: ec2t.ResourceTypeSecurityGroup, Tags: tags}},
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.GroupId), nil
}

func allowFromSG(ctx context.Context, c *clients, target, source string, port int32, desc string) error {
	_, err := c.ec2.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{GroupId: aws.String(target),
		IpPermissions: []ec2t.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(port), ToPort: aws.Int32(port),
			UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(source), Description: aws.String(desc)}}}}})
	if err != nil && strings.Contains(err.Error(), "Duplicate") {
		return nil
	}
	return err
}

func latestValkey(ctx context.Context, c *clients) (string, error) {
	out, err := c.ec.DescribeCacheEngineVersions(ctx, &elasticache.DescribeCacheEngineVersionsInput{Engine: aws.String("valkey")})
	if err != nil {
		return "", err
	}
	best := ""
	for _, v := range out.CacheEngineVersions {
		ev := aws.ToString(v.EngineVersion)
		if versionLess(best, ev) {
			best = ev
		}
	}
	if best == "" {
		return "", errors.New("no valkey engine versions available")
	}
	return best, nil
}

func versionLess(a, b string) bool {
	if a == "" {
		return true
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		var x, y int
		fmt.Sscan(pa[i], &x)
		fmt.Sscan(pb[i], &y)
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

func randToken(n int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	b := make([]byte, n)
	for i := range b {
		x, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b[i] = alphabet[x.Int64()]
	}
	return string(b)
}

func splitNonEmpty(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func tagVal(tags []ec2t.Tag, k string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == k {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

func findInstance(ctx context.Context, c *clients, name string) (*ec2t.Instance, error) {
	out, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{Filters: []ec2t.Filter{
		{Name: aws.String("tag:valkey-pg-replica"), Values: []string{name}},
		{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
	}})
	if err != nil {
		return nil, err
	}
	for _, r := range out.Reservations {
		for i := range r.Instances {
			return &r.Instances[i], nil
		}
	}
	return nil, fmt.Errorf("no running Valkey replica named %q", name)
}

func ssmRun(ctx context.Context, c *clients, iid string, cmds []string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var cmdID string
	for {
		out, err := c.ssm.SendCommand(ctx, &ssm.SendCommandInput{
			DocumentName: aws.String("AWS-RunShellScript"), InstanceIds: []string{iid},
			Parameters: map[string][]string{"commands": cmds}, TimeoutSeconds: aws.Int32(int32(timeout.Seconds())),
		})
		if err == nil {
			cmdID = aws.ToString(out.Command.CommandId)
			break
		}
		if !strings.Contains(err.Error(), "InvalidInstanceId") || time.Now().After(deadline) {
			return "", err
		}
		time.Sleep(5 * time.Second) // SSM agent not registered yet
	}
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
		inv, err := c.ssm.GetCommandInvocation(ctx, &ssm.GetCommandInvocationInput{CommandId: aws.String(cmdID), InstanceId: aws.String(iid)})
		if err != nil {
			continue
		}
		switch inv.Status {
		case "Success":
			return aws.ToString(inv.StandardOutputContent), nil
		case "Failed", "Cancelled", "TimedOut":
			return aws.ToString(inv.StandardOutputContent) + aws.ToString(inv.StandardErrorContent), fmt.Errorf("ssm command %s", inv.Status)
		}
	}
	return "", errors.New("ssm command timed out")
}

// ownedEC reports whether an ElastiCache resource carries valkey-pg-replica=<name>.
func ownedEC(ctx context.Context, c *clients, arn, name string) bool {
	out, err := c.ec.ListTagsForResource(ctx, &elasticache.ListTagsForResourceInput{ResourceName: aws.String(arn)})
	if err != nil {
		return false
	}
	for _, t := range out.TagList {
		if aws.ToString(t.Key) == "valkey-pg-replica" && aws.ToString(t.Value) == name {
			return true
		}
	}
	return false
}

// ownedRole reports whether the role exists and whether it carries valkey-pg-replica=<name>.
func ownedRole(ctx context.Context, c *clients, role, name string) (owned, found bool) {
	out, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
	if err != nil {
		return false, false
	}
	for _, t := range out.Role.Tags {
		if aws.ToString(t.Key) == "valkey-pg-replica" && aws.ToString(t.Value) == name {
			return true, true
		}
	}
	return false, true
}

// reuseDeletedSecret restores a valkey-pg-owned secret that is pending deletion and
// gives it a new value. Secrets not tagged for this replica are left alone.
func reuseDeletedSecret(ctx context.Context, c *clients, id, replica, value string) (*secretsmanager.CreateSecretOutput, error) {
	ds, err := c.sm.DescribeSecret(ctx, &secretsmanager.DescribeSecretInput{SecretId: aws.String(id)})
	if err != nil {
		return nil, err
	}
	owned := false
	for _, t := range ds.Tags {
		owned = owned || (aws.ToString(t.Key) == "valkey-pg-replica" && aws.ToString(t.Value) == replica)
	}
	if !owned {
		return nil, fmt.Errorf("secret %s is pending deletion and not tagged valkey-pg-replica=%s; pick another --name", id, replica)
	}
	if _, err := c.sm.RestoreSecret(ctx, &secretsmanager.RestoreSecretInput{SecretId: aws.String(id)}); err != nil {
		return nil, err
	}
	if _, err := c.sm.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{SecretId: aws.String(id), SecretString: aws.String(value)}); err != nil {
		return nil, err
	}
	return &secretsmanager.CreateSecretOutput{ARN: ds.ARN, Name: ds.Name}, nil
}

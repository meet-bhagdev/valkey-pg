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
	secretArnRe = regexp.MustCompile(`^arn:aws[a-z-]*:secretsmanager:[a-z0-9-]+:[0-9]{12}:secret:[A-Za-z0-9/_+=.@!-]+$`)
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
	source := fs.String("source", "", "RDS PostgreSQL primary (DB instance identifier)")
	name := fs.String("name", "", "replica name (default <source>-valkey)")
	dbSecret := fs.String("db-secret-arn", "", "Secrets Manager secret {username,password} for a role with rds_replication (default: the instance's RDS-managed master secret)")
	dbName := fs.String("db", "", "database to serve (default: the instance's DBName)")
	nodeType := fs.String("node-type", "cache.r8g.xlarge", "ElastiCache node type")
	vkVersion := fs.String("valkey-version", "", "Valkey engine version (default: latest)")
	proxyType := fs.String("proxy-instance-type", "c8g.2xlarge", "EC2 instance type for the proxy")
	clientSGs := fs.String("client-sg", "", "comma-separated security groups allowed to connect (default: whoever can reach the primary on 5432)")
	bucket := fs.String("artifact-bucket", "", "S3 bucket for the valkey-pg binary (default: a private valkey-pg-artifacts-<account>-<region> bucket, created if missing)")
	binary := fs.String("binary", "dist/valkey-pg-linux-arm64", "linux/arm64 valkey-pg binary to deploy")
	maxStale := fs.Duration("max-staleness", 2*time.Second, "freshness window: each table's cached results refresh at most this often; a connection that writes through valkey-pg reads its own writes (0 = invalidate on every commit)")
	ttl := fs.Duration("ttl", 10*time.Minute, "backstop TTL for cached results")
	l1mb := fs.Int("l1-mb", 0, "optional in-process cache tier (MB)")
	yes := fs.Bool("yes", false, "don't ask before creating resources (listed before anything is created)")
	allowReboot := fs.Bool("allow-reboot", false, "with --yes: allow setting rds.logical_replication and rebooting the primary without a prompt")
	region := fs.String("region", os.Getenv("AWS_REGION"), "AWS region")
	_ = fs.Parse(args)
	if *source == "" {
		return errors.New("--source is required")
	}
	if *name == "" {
		*name = *source + "-valkey"
	}
	if !nameRe.MatchString(*name) {
		return fmt.Errorf("--name must match %s", nameRe)
	}
	for _, v := range []struct {
		what, val string
		re        *regexp.Regexp
	}{{"--source", *source, dbInstRe}, {"--node-type", *nodeType, typeRe}, {"--proxy-instance-type", *proxyType, typeRe}} {
		if err := check(v.what, v.val, v.re); err != nil {
			return err
		}
	}
	ctx := context.Background()
	c, err := newClients(ctx, *region)
	if err != nil {
		return err
	}
	account, err := callerAccount(ctx, c)
	if err != nil {
		return err
	}
	if _, err := os.Stat(*binary); err != nil {
		return fmt.Errorf("binary %s: %w (build with: make dist)", *binary, err)
	}

	fmt.Printf("\nAdding Valkey read replica \033[1m%s\033[0m to RDS primary \033[1m%s\033[0m (%s)\n\n", *name, *source, c.region)
	if *bucket != "" {
		if err := check("--artifact-bucket", *bucket, bucketRe); err != nil {
			return err
		}
		if _, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket, ExpectedBucketOwner: aws.String(account)}); err != nil {
			return fmt.Errorf("--artifact-bucket %s is not in account %s: %w", *bucket, account, err)
		}
	}
	st := &steps{total: 8, start: time.Now()}

	// 1. Source
	t := st.begin("Inspecting source")
	dbo, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: source})
	if err != nil {
		return err
	}
	db := dbo.DBInstances[0]
	if aws.ToString(db.Engine) != "postgres" {
		return fmt.Errorf("%s is %s; valkey-pg supports RDS for PostgreSQL", *source, aws.ToString(db.Engine))
	}
	if db.ReadReplicaSourceDBInstanceIdentifier != nil {
		return fmt.Errorf("%s is itself a read replica; point --source at the primary", *source)
	}
	if *dbName == "" {
		*dbName = aws.ToString(db.DBName)
	}
	if *dbSecret == "" {
		if db.MasterUserSecret == nil {
			return errors.New("--db-secret-arn is required (instance has no RDS-managed master secret)")
		}
		*dbSecret = aws.ToString(db.MasterUserSecret.SecretArn)
	}
	if err := check("--db", *dbName, identRe); err != nil {
		return err
	}
	if err := check("--db-secret-arn", *dbSecret, secretArnRe); err != nil {
		return err
	}
	if err := check("primary endpoint", aws.ToString(db.Endpoint.Address), hostRe); err != nil {
		return err
	}
	vpcID := aws.ToString(db.DBSubnetGroup.VpcId)
	az := aws.ToString(db.AvailabilityZone)
	var subnets []string
	var azSubnet string
	for _, sn := range db.DBSubnetGroup.Subnets {
		subnets = append(subnets, aws.ToString(sn.SubnetIdentifier))
		if aws.ToString(sn.SubnetAvailabilityZone.Name) == az && azSubnet == "" {
			azSubnet = aws.ToString(sn.SubnetIdentifier)
		}
	}
	var dbSGs []string
	for _, g := range db.VpcSecurityGroups {
		dbSGs = append(dbSGs, aws.ToString(g.VpcSecurityGroupId))
	}
	st.ok(t, fmt.Sprintf("postgres %s, %s, %s, db=%s", aws.ToString(db.EngineVersion), aws.ToString(db.DBInstanceClass), az, *dbName))

	// 2. Logical replication
	t = st.begin("Checking logical replication")
	pg := aws.ToString(db.DBParameterGroups[0].DBParameterGroupName)
	val, err := dbParam(ctx, c, pg, "rds.logical_replication")
	if err != nil {
		return err
	}
	applied := aws.ToString(db.DBParameterGroups[0].ParameterApplyStatus) == "in-sync"
	if val == "1" && applied {
		st.ok(t, "already on")
	} else {
		if val == "1" {
			// Set but not applied, or the group has other pending changes:
			// a reboot applies every pending change, not only ours.
			fmt.Printf("\n      rds.logical_replication is 1 in %q, but the group reports %q.\n", pg, aws.ToString(db.DBParameterGroups[0].ParameterApplyStatus))
			fmt.Printf("      A reboot applies every pending parameter change in that group, not only this one.\n")
		}
		fmt.Println()
		fmt.Printf("\n      \033[33mLogical replication is off on %s.\033[0m The Valkey replica keeps itself fresh\n", *source)
		fmt.Printf("      from the primary's change stream, which needs rds.logical_replication=1.\n")
		fmt.Printf("      This sets it in parameter group %q and \033[1mreboots %s\033[0m\n", pg, *source)
		fmt.Printf("      (typically 1-3 minutes during which the primary rejects connections).\n")
		fmt.Printf("      Other instances using %q get the change at their next reboot.\n\n", pg)
		if strings.HasPrefix(pg, "default.") {
			return fmt.Errorf("%s uses default parameter group %s, which can't be modified: create a custom group, attach it, then re-run", *source, pg)
		}
		switch {
		case *yes && !*allowReboot:
			return errors.New("the primary needs a reboot: re-run with --allow-reboot to approve it, or without --yes to be asked")
		case !*yes && !confirm("      Change the parameter and reboot now?"):
			return errors.New("aborted: logical replication is required")
		}
		if val != "1" {
			_, err = c.rds.ModifyDBParameterGroup(ctx, &rds.ModifyDBParameterGroupInput{
				DBParameterGroupName: aws.String(pg),
				Parameters:           []rdst.Parameter{{ParameterName: aws.String("rds.logical_replication"), ParameterValue: aws.String("1"), ApplyMethod: rdst.ApplyMethodPendingReboot}},
			})
			if err != nil {
				return err
			}
			time.Sleep(5 * time.Second)
		}
		t2 := time.Now()
		fmt.Printf("      rebooting %s ... ", *source)
		// A parameter change can put the instance in "modifying" for a moment.
		if err := rds.NewDBInstanceAvailableWaiter(c.rds).Wait(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: source}, 20*time.Minute); err != nil {
			return err
		}
		if _, err := c.rds.RebootDBInstance(ctx, &rds.RebootDBInstanceInput{DBInstanceIdentifier: source}); err != nil {
			return err
		}
		time.Sleep(20 * time.Second)
		if err := rds.NewDBInstanceAvailableWaiter(c.rds).Wait(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: source}, 20*time.Minute); err != nil {
			return err
		}
		fmt.Printf("\033[32m✓\033[0m back after %s\n", time.Since(t2).Round(time.Second))
	}

	// Nothing billable exists yet: list what will be created and ask.
	autoBucket := *bucket == ""
	bucketLine := *bucket
	if autoBucket {
		*bucket = artifactBucketName(account, c.region) // created at step 6, after approval
		bucketLine = *bucket + " (private, created if missing)"
	}
	fmt.Printf("\n      This creates, tagged valkey-pg-replica=%s:\n", *name)
	fmt.Printf("        - ElastiCache for Valkey %s, one node, TLS + AUTH, in %s\n", *nodeType, aws.ToString(db.AvailabilityZone))
	fmt.Printf("        - EC2 %s proxy host (no public IP), two security groups, an IAM role\n", *proxyType)
	fmt.Printf("        - Secrets Manager secret valkey-pg/%s/valkey, S3 bucket %s\n", *name, bucketLine)
	fmt.Printf("        - on %s: one security-group rule, publication %s, event trigger valkey_pg_ddl, schema valkey_pg\n\n", *source, publicationName(*name))
	if !*yes && !confirm("      Create these resources?") {
		return errors.New("aborted")
	}

	// 3. Network
	if existing, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2t.Filter{
		{Name: aws.String("tag:valkey-pg-replica"), Values: []string{*name}}}}); err == nil && len(existing.SecurityGroups) > 0 {
		return fmt.Errorf("a replica named %s already exists or was partly created; run `valkey-pg remove --name %s` first", *name, *name)
	}
	dbPort := aws.ToInt32(db.Endpoint.Port)
	t = st.begin("Creating security groups")
	if *clientSGs == "" {
		srcs, err := sgSourcesOn(ctx, c, dbSGs, dbPort)
		if err != nil {
			return err
		}
		*clientSGs = strings.Join(srcs, ",")
	}
	clients := splitNonEmpty(*clientSGs)
	if len(clients) == 0 {
		return errors.New("no client security groups found; pass --client-sg")
	}
	for _, g := range clients {
		if err := check("--client-sg", g, sgRe); err != nil {
			return err
		}
	}
	proxySG, err := createSG(ctx, c, vpcID, "valkey-pg-"+*name+"-proxy", "valkey-pg Valkey replica proxy: Postgres wire protocol from app SGs only", *name, *source)
	if err != nil {
		return err
	}
	valkeySG, err := createSG(ctx, c, vpcID, "valkey-pg-"+*name+"-valkey", "valkey-pg Valkey cache: only the valkey-pg proxy", *name, *source)
	if err != nil {
		return err
	}
	var perms []ec2t.IpPermission
	for _, src := range clients {
		perms = append(perms,
			ec2t.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(5432), ToPort: aws.Int32(5432), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(src), Description: aws.String("app clients")}}},
			ec2t.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(9187), ToPort: aws.Int32(9187), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(src), Description: aws.String("valkey-pg status (metrics only)")}}})
	}
	if _, err := c.ec2.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{GroupId: aws.String(proxySG), IpPermissions: perms}); err != nil {
		return err
	}
	if err := allowFromSG(ctx, c, valkeySG, proxySG, 6379, "valkey-pg proxy"); err != nil {
		return err
	}
	if err := allowFromSG(ctx, c, dbSGs[0], proxySG, dbPort, "valkey-pg replica "+*name); err != nil {
		return err
	}
	st.ok(t, fmt.Sprintf("proxy %s (from %s), valkey %s, primary SG %s += proxy", proxySG, strings.Join(clients, ","), valkeySG, dbSGs[0]))

	// 4. Valkey
	t = st.begin("Creating ElastiCache for Valkey (TLS + AUTH)")
	if *vkVersion == "" {
		*vkVersion, err = latestValkey(ctx, c)
		if err != nil {
			return err
		}
	}
	token := randToken(40)
	secretName := "valkey-pg/" + *name + "/valkey"
	secretValue := fmt.Sprintf(`{"password":%q}`, token)
	sec, err := c.sm.CreateSecret(ctx, &secretsmanager.CreateSecretInput{
		Name:         aws.String(secretName),
		Description:  aws.String("valkey-pg replica " + *name + ": Valkey AUTH token"),
		SecretString: aws.String(secretValue),
		Tags:         []smt.Tag{{Key: aws.String("valkey-pg-replica"), Value: name}, {Key: aws.String("project"), Value: aws.String("valkey-pg")}},
	})
	if err != nil && strings.Contains(err.Error(), "scheduled for deletion") {
		// Left in its recovery window by an earlier remove: reuse it if it is ours.
		sec, err = reuseDeletedSecret(ctx, c, secretName, *name, secretValue)
	}
	if err != nil {
		return err
	}
	rgID := *name
	ectags := []ect.Tag{{Key: aws.String("valkey-pg-replica"), Value: name}, {Key: aws.String("project"), Value: aws.String("valkey-pg")}}
	_, err = c.ec.CreateCacheSubnetGroup(ctx, &elasticache.CreateCacheSubnetGroupInput{
		CacheSubnetGroupName: aws.String("valkey-pg-" + *name), CacheSubnetGroupDescription: aws.String("valkey-pg " + *name), SubnetIds: subnets, Tags: ectags,
	})
	if err != nil {
		return err
	}
	_, err = c.ec.CreateReplicationGroup(ctx, &elasticache.CreateReplicationGroupInput{
		ReplicationGroupId:          aws.String(rgID),
		ReplicationGroupDescription: aws.String("valkey-pg Valkey read replica for " + *source),
		Engine:                      aws.String("valkey"),
		EngineVersion:               vkVersion,
		CacheNodeType:               nodeType,
		NumCacheClusters:            aws.Int32(1),
		CacheSubnetGroupName:        aws.String("valkey-pg-" + *name),
		SecurityGroupIds:            []string{valkeySG},
		PreferredCacheClusterAZs:    []string{az},
		TransitEncryptionEnabled:    aws.Bool(true),
		AtRestEncryptionEnabled:     aws.Bool(true),
		AuthToken:                   aws.String(token),
		Tags:                        ectags,
	})
	if err != nil {
		return err
	}

	// 5. IAM (in parallel with cache creation)
	roleName := "valkey-pg-" + *name + "-proxy"
	if err := createProxyRole(ctx, c, roleName, *name, []string{*dbSecret, aws.ToString(sec.ARN)}, *bucket, account); err != nil {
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
	st.ok(t, fmt.Sprintf("valkey %s %s", *vkVersion, *nodeType))
	t = st.begin("Created IAM role for the proxy")
	st.ok(t, roleName+" (SSM, read 2 secrets, read binary)")

	// 6. Binary
	if autoBucket {
		if _, err = ensureArtifactBucket(ctx, c, account); err != nil {
			return fmt.Errorf("artifact bucket: %w", err)
		}
	}
	t = st.begin("Uploading valkey-pg binary")
	key := "valkey-pg/" + *name + "/valkey-pg"
	bin, err := os.ReadFile(*binary)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(bin)
	binSHA := hex.EncodeToString(sum[:])
	_, err = c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(key), Body: bytes.NewReader(bin), ExpectedBucketOwner: aws.String(account)})
	if err != nil {
		return err
	}
	st.ok(t, fmt.Sprintf("s3://%s/%s", *bucket, key))

	// 7. Proxy host
	t = st.begin("Launching proxy host")
	ami, err := c.ssm.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64")})
	if err != nil {
		return err
	}
	// The proxy host has no public IP and sits in a private subnet; its security
	// group admits 5432/9187 only from the client security groups above.
	serveArgs := fmt.Sprintf("--publication %s --listen 0.0.0.0:5432 --status-listen 0.0.0.0:9187 --upstream %s:%d --upstream-ca /opt/valkey-pg/rds-ca.pem --db %s --db-secret-arn %s --valkey %s:6379 --valkey-tls --valkey-secret-arn %s --ttl %s --max-staleness %s --l1-mb %d --region %s",
		publicationName(*name), aws.ToString(db.Endpoint.Address), aws.ToInt32(db.Endpoint.Port), *dbName, *dbSecret, vkEndpoint, aws.ToString(sec.ARN), ttl, maxStale, *l1mb, c.region)
	ud := userData(*bucket, key, c.region, account, binSHA, serveArgs)
	var inst *ec2.RunInstancesOutput
	for attempt := 0; attempt < 10; attempt++ { // instance profile propagation is eventually consistent
		inst, err = c.ec2.RunInstances(ctx, &ec2.RunInstancesInput{
			ImageId: ami.Parameter.Value, InstanceType: ec2t.InstanceType(*proxyType), MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
			NetworkInterfaces: []ec2t.InstanceNetworkInterfaceSpecification{{DeviceIndex: aws.Int32(0), SubnetId: aws.String(azSubnet),
				Groups: []string{proxySG}, AssociatePublicIpAddress: aws.Bool(false), DeleteOnTermination: aws.Bool(true)}},
			IamInstanceProfile: &ec2t.IamInstanceProfileSpecification{Name: aws.String(roleName)},
			MetadataOptions:    &ec2t.InstanceMetadataOptionsRequest{HttpTokens: ec2t.HttpTokensStateRequired},
			Monitoring:         &ec2t.RunInstancesMonitoringEnabled{Enabled: aws.Bool(true)},
			UserData:           aws.String(base64.StdEncoding.EncodeToString([]byte(ud))),
			BlockDeviceMappings: []ec2t.BlockDeviceMapping{{DeviceName: aws.String("/dev/xvda"),
				Ebs: &ec2t.EbsBlockDevice{VolumeSize: aws.Int32(20), VolumeType: ec2t.VolumeTypeGp3, Encrypted: aws.Bool(true)}}},
			TagSpecifications: []ec2t.TagSpecification{{ResourceType: ec2t.ResourceTypeInstance, Tags: []ec2t.Tag{
				tag("Name", "valkey-pg-"+*name), tag("valkey-pg-replica", *name), tag("valkey-pg-source", *source), tag("project", "valkey-pg"),
				tag("valkey-pg-db", *dbName), tag("valkey-pg-db-secret", *dbSecret), tag("valkey-pg-bucket", *bucket)}}},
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
	st.ok(t, fmt.Sprintf("%s %s %s", iid, *proxyType, host))

	// 8. Ready
	t = st.begin("Waiting for the change stream")
	var sd statusDoc
	deadline := time.Now().Add(10 * time.Minute)
	for {
		out, err := ssmRun(ctx, c, iid, []string{"curl -s --max-time 2 localhost:9187/status"}, 60*time.Second)
		if err == nil && json.Unmarshal([]byte(out), &sd) == nil && sd.Ready {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := ssmRun(ctx, c, iid, []string{"journalctl -u valkey-pg --no-pager -n 30; tail -20 /var/log/cloud-init-output.log"}, 60*time.Second)
			return fmt.Errorf("proxy did not become ready; last logs:\n%s", logs)
		}
		time.Sleep(10 * time.Second)
	}
	st.ok(t, fmt.Sprintf("%d tables cacheable of %d, applied LSN %s", sd.TablesCachable, sd.TablesKnown, sd.AppliedLSN))

	fmt.Printf("\n\033[1mValkey read replica %s is ready\033[0m  (%s total)\n\n", *name, time.Since(st.start).Round(time.Second))
	fmt.Printf("  Endpoint   %s:5432\n", host)
	fmt.Printf("  Connect    postgres://<user>@%s:5432/%s?sslmode=require\n", host, *dbName)
	fmt.Printf("  Freshness  %s\n", freshnessLine(*maxStale))
	fmt.Printf("\n  Swap this in wherever you use your read replica endpoint. Writes can keep going to the primary,\n")
	fmt.Printf("  or through this endpoint (it forwards them and keeps read-your-writes per connection).\n")
	fmt.Printf("\n  valkey-pg status --name %s     valkey-pg remove --name %s\n\n", *name, *name)
	return nil
}

func freshnessLine(d time.Duration) string {
	if d <= 0 {
		return "invalidate on every commit (results lag the primary by the change-stream delay, typically ms)"
	}
	return fmt.Sprintf("results may lag the primary by up to %s (+ change-stream delay); a connection that writes through valkey-pg reads its own writes", d)
}

func userData(bucket, key, region, account, sha, serveArgs string) string {
	return fmt.Sprintf(`#!/bin/bash
set -euxo pipefail
mkdir -p /opt/valkey-pg
for i in $(seq 1 30); do aws s3api get-object --bucket %[1]s --key %[2]s --expected-bucket-owner %[5]s --region %[3]s /opt/valkey-pg/valkey-pg >/dev/null && break || sleep 5; done
echo "%[6]s  /opt/valkey-pg/valkey-pg" | sha256sum -c -
chmod 755 /opt/valkey-pg/valkey-pg
curl -fsSL --retry 10 -o /opt/valkey-pg/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem
cat >/etc/sysctl.d/90-valkey-pg.conf <<'EOF'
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
`, bucket, key, region, serveArgs, account, sha)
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
	fmt.Printf("\n  %s  %s  source=%s\n", *name, state, tagVal(inst.Tags, "valkey-pg-source"))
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
	sgs, _ := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2t.Filter{{Name: aws.String("tag:valkey-pg-replica"), Values: []string{*name}}}})
	fmt.Printf("\nThis deletes Valkey replica %s:\n", *name)
	if inst != nil {
		fmt.Printf("  - EC2 proxy %s\n", aws.ToString(inst.InstanceId))
	}
	fmt.Printf("  - ElastiCache replication group %s and subnet group valkey-pg-%s\n", *name, *name)
	for _, g := range sgs.SecurityGroups {
		fmt.Printf("  - security group %s (%s)\n", aws.ToString(g.GroupId), aws.ToString(g.GroupName))
	}
	fmt.Printf("  - IAM role/profile valkey-pg-%s-proxy, secret valkey-pg/%s/valkey\n", *name, *name)
	fmt.Printf("  Only resources tagged valkey-pg-replica=%s are deleted.\n", *name)
	fmt.Printf("  - on the primary: publication %s, the SG rule for the proxy, and (if no other valkey-pg replica remains) event trigger valkey_pg_ddl and schema valkey_pg\n", publicationName(*name))
	fmt.Printf("  The primary itself, its data, and rds.logical_replication are left as they are.\n\n")
	if !*yes && !confirm("Delete these?") {
		return errors.New("aborted")
	}
	st := &steps{total: 5, start: time.Now()}
	var proxySG string
	for _, g := range sgs.SecurityGroups {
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
	src := ""
	if inst != nil {
		src = tagVal(inst.Tags, "valkey-pg-source")
	}
	for _, g := range sgs.SecurityGroups {
		if src == "" {
			src = tagVal(g.Tags, "valkey-pg-source")
		}
	}
	if proxySG != "" && src != "" {
		if dbo, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(src)}); err == nil {
			db := dbo.DBInstances[0]
			port := aws.ToInt32(db.Endpoint.Port)
			for _, g := range db.VpcSecurityGroups {
				_, _ = c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: g.VpcSecurityGroupId,
					IpPermissions: []ec2t.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(port), ToPort: aws.Int32(port), UserIdGroupPairs: []ec2t.UserIdGroupPair{{GroupId: aws.String(proxySG)}}}}})
			}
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
	for _, g := range sgs.SecurityGroups { // valkey SG references proxy SG: drop rules first
		if len(g.IpPermissions) > 0 {
			_, _ = c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: g.GroupId, IpPermissions: g.IpPermissions})
		}
	}
	for _, g := range sgs.SecurityGroups {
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

// publicationName gives every replica its own publication, so removing one
// replica never touches another one attached to the same database.
func publicationName(replica string) string {
	return "valkey_pg_" + strings.ReplaceAll(replica, "-", "_")
}

// ---------- helpers ----------

func dbParam(ctx context.Context, c *clients, group, name string) (string, error) {
	p := rds.NewDescribeDBParametersPaginator(c.rds, &rds.DescribeDBParametersInput{DBParameterGroupName: aws.String(group)})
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

func createSG(ctx context.Context, c *clients, vpc, name, desc, replica, source string) (string, error) {
	out, err := c.ec2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String(name), Description: aws.String(desc), VpcId: aws.String(vpc),
		TagSpecifications: []ec2t.TagSpecification{{ResourceType: ec2t.ResourceTypeSecurityGroup, Tags: []ec2t.Tag{tag("Name", name), tag("valkey-pg-replica", replica), tag("valkey-pg-source", source), tag("project", "valkey-pg")}}},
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

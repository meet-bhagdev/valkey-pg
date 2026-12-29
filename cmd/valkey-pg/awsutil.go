package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamt "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3t "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
)

func createProxyRole(ctx context.Context, c *clients, roleName, replica string, secretARNs []string, bucket, account string) error {
	trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	tags := []iamt.Tag{{Key: aws.String("valkey-pg-replica"), Value: aws.String(replica)}, {Key: aws.String("project"), Value: aws.String("valkey-pg")}}
	if _, err := c.iam.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String(roleName), AssumeRolePolicyDocument: aws.String(trust), Tags: tags,
		Description: aws.String("valkey-pg Valkey replica proxy host")}); err != nil {
		return err
	}
	if _, err := c.iam.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String(roleName), PolicyArn: aws.String("arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore")}); err != nil {
		return err
	}
	b, _ := json.Marshal(proxyPolicy(replica, secretARNs, bucket, account))
	if _, err := c.iam.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String(roleName), PolicyName: aws.String("valkey-pg-proxy"), PolicyDocument: aws.String(string(b))}); err != nil {
		return err
	}
	if _, err := c.iam.CreateInstanceProfile(ctx, &iam.CreateInstanceProfileInput{InstanceProfileName: aws.String(roleName), Tags: tags}); err != nil {
		return err
	}
	_, err := c.iam.AddRoleToInstanceProfile(ctx, &iam.AddRoleToInstanceProfileInput{InstanceProfileName: aws.String(roleName), RoleName: aws.String(roleName)})
	return err
}

// proxyPolicy lets the proxy host read its two secrets and, when add uploaded
// a binary or a CA bundle, its own prefix in the artifact bucket. With --image
// and no bundle there is no bucket and no S3 access.
func proxyPolicy(replica string, secretARNs []string, bucket, account string) map[string]any {
	st := []any{map[string]any{"Effect": "Allow", "Action": "secretsmanager:GetSecretValue", "Resource": secretARNs}}
	if bucket != "" {
		st = append(st, map[string]any{"Effect": "Allow", "Action": "s3:GetObject", "Resource": fmt.Sprintf("arn:aws:s3:::%s/valkey-pg/%s/*", bucket, replica),
			"Condition": map[string]any{"StringEquals": map[string]any{"s3:ResourceAccount": account}}})
	}
	return map[string]any{"Version": "2012-10-17", "Statement": st}
}

func deleteProxyRole(ctx context.Context, c *clients, roleName string) {
	_, _ = c.iam.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: aws.String(roleName), RoleName: aws.String(roleName)})
	_, _ = c.iam.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: aws.String(roleName)})
	_, _ = c.iam.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(roleName), PolicyName: aws.String("valkey-pg-proxy")})
	_, _ = c.iam.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(roleName), PolicyArn: aws.String("arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore")})
	_, _ = c.iam.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(roleName)})
}

// dbFlags are the shared "how to reach the primary" flags.
type dbFlags struct {
	upstream, ca, db, user, passEnv, secret, region *string
	tlsMode                                         *string
}

func addDBFlags(fs *flag.FlagSet) dbFlags {
	return dbFlags{
		upstream: fs.String("upstream", "", "primary host:port"),
		tlsMode:  fs.String("upstream-tls", "verify-full", "verify-full | disable"),
		ca:       fs.String("upstream-ca", "", "PEM bundle that signed the primary's certificate, or system for the host's roots (default system)"),
		db:       fs.String("db", "postgres", "database"),
		user:     fs.String("db-user", "", "role"),
		passEnv:  fs.String("db-password-env", "VALKEY_PG_DB_PASSWORD", "env var holding the password"),
		secret:   fs.String("db-secret-arn", "", "Secrets Manager secret {username,password}"),
		region:   fs.String("region", os.Getenv("AWS_REGION"), "AWS region"),
	}
}

func (f dbFlags) config(ctx context.Context) (cdc.PGConfig, error) {
	if *f.upstream == "" {
		return cdc.PGConfig{}, errors.New("--upstream is required")
	}
	user, pass := *f.user, os.Getenv(*f.passEnv)
	if *f.secret != "" {
		s, err := getSecretJSON(ctx, *f.region, *f.secret)
		if err != nil {
			return cdc.PGConfig{}, err
		}
		user, pass = s["username"], s["password"]
	}
	host, ps, err := net.SplitHostPort(*f.upstream)
	if err != nil {
		return cdc.PGConfig{}, err
	}
	port, _ := strconv.Atoi(ps)
	t, err := upstreamTLSConfig(*f.tlsMode, host, *f.ca)
	if err != nil {
		return cdc.PGConfig{}, err
	}
	return cdc.PGConfig{Host: host, Port: port, User: user, Password: pass, Database: *f.db, TLS: t}, nil
}

func cmdDBClean(args []string) error {
	fs := flag.NewFlagSet("dbclean", flag.ExitOnError)
	f := addDBFlags(fs)
	pub := fs.String("publication", "valkey_pg_pub", "publication name")
	unit := fs.String("from-unit", "", "read connection flags from this valkey-pg systemd unit file")
	_ = fs.Parse(args)
	if *unit != "" {
		b, err := os.ReadFile(*unit)
		if err != nil {
			return err
		}
		unitFlags(string(b), map[string]*string{"--upstream": f.upstream, "--upstream-ca": f.ca, "--db": f.db, "--db-secret-arn": f.secret, "--region": f.region, "--publication": pub})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := f.config(ctx)
	if err != nil {
		return err
	}
	if err := cdc.Teardown(ctx, cfg, *pub); err != nil {
		return err
	}
	fmt.Println("primary cleaned: publication, event trigger, valkey-pg schema, stray slots")
	return nil
}

// unitFlags sets want from the serve flags on the ExecStart line of a unit
// that add wrote, whether it runs the binary or docker run with the image.
func unitFlags(unit string, want map[string]*string) {
	for _, line := range strings.Split(unit, "\n") {
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
		for i := 0; i+1 < len(fields); i++ {
			if p, ok := want[fields[i]]; ok {
				*p = fields[i+1]
			}
		}
	}
}

// ensureArtifactBucket returns a private bucket for the proxy binary, creating
// it if needed: Block Public Access on, SSE-S3, TLS-only, owner-enforced.
func callerAccount(ctx context.Context, c *clients) (string, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(c.region))
	if err != nil {
		return "", err
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(id.Account), nil
}

func ensureArtifactBucket(ctx context.Context, c *clients, account string) (string, error) {
	name := artifactBucketName(account, c.region)
	// ExpectedBucketOwner: a bucket with this name in someone else's account
	// must never receive (or serve) our binary.
	if _, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(name), ExpectedBucketOwner: aws.String(account)}); err == nil {
		return name, nil
	}
	in := &s3.CreateBucketInput{Bucket: aws.String(name), ObjectOwnership: s3t.ObjectOwnershipBucketOwnerEnforced}
	if c.region != "us-east-1" {
		in.CreateBucketConfiguration = &s3t.CreateBucketConfiguration{LocationConstraint: s3t.BucketLocationConstraint(c.region)}
	}
	if _, err := c.s3.CreateBucket(ctx, in); err != nil {
		return "", fmt.Errorf("create %s (if it exists in another account, pass --artifact-bucket): %w", name, err)
	}
	if _, err := c.s3.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{Bucket: aws.String(name),
		PublicAccessBlockConfiguration: &s3t.PublicAccessBlockConfiguration{BlockPublicAcls: aws.Bool(true), BlockPublicPolicy: aws.Bool(true),
			IgnorePublicAcls: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true)}}); err != nil {
		return "", err
	}
	if _, err := c.s3.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String(name),
		ServerSideEncryptionConfiguration: &s3t.ServerSideEncryptionConfiguration{Rules: []s3t.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3t.ServerSideEncryptionByDefault{SSEAlgorithm: s3t.ServerSideEncryptionAes256}}}}}); err != nil {
		return "", err
	}
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Sid":"DenyInsecureTransport","Effect":"Deny","Principal":"*","Action":"s3:*","Resource":["arn:aws:s3:::%[1]s","arn:aws:s3:::%[1]s/*"],"Condition":{"Bool":{"aws:SecureTransport":"false"}}}]}`, name)
	if _, err := c.s3.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(name), Policy: aws.String(policy)}); err != nil {
		return "", err
	}
	_, _ = c.s3.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(name),
		Tagging: &s3t.Tagging{TagSet: []s3t.Tag{{Key: aws.String("project"), Value: aws.String("valkey-pg")}}}})
	fmt.Printf("  created private artifact bucket %s\n", name)
	return name, nil
}

func artifactBucketName(account, region string) string {
	return fmt.Sprintf("valkey-pg-artifacts-%s-%s", account, region)
}

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	testDigest = "sha256:4d2c6a3f1e0b9a8c7d6e5f4a3b2c1d0e9f8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c"
	pinnedImg  = imageRepo + "@" + testDigest
)

func TestDefaultImage(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "dev"
	if d := defaultImage(); d != "" {
		t.Errorf("dev build: default image %q, want none (upload --binary)", d)
	}
	version = "v1.2.3"
	if d := defaultImage(); d != "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3" {
		t.Errorf("release build: default image %q", d)
	}
}

func TestParseImage(t *testing.T) {
	good := map[string]imageRef{
		"ghcr.io/meet-bhagdev/valkey-pg:v1.2.3":                       {"ghcr.io", "meet-bhagdev/valkey-pg", "v1.2.3", ""},
		"ghcr.io/meet-bhagdev/valkey-pg@" + testDigest:                {"ghcr.io", "meet-bhagdev/valkey-pg", "", testDigest},
		"ghcr.io/meet-bhagdev/valkey-pg:v1.2.3@" + testDigest:         {"ghcr.io", "meet-bhagdev/valkey-pg", "v1.2.3", testDigest},
		"123456789012.dkr.ecr.us-east-1.amazonaws.com/valkey-pg:v1.0": {"123456789012.dkr.ecr.us-east-1.amazonaws.com", "valkey-pg", "v1.0", ""},
		"registry.example.com:5000/team/valkey_pg:1.0.0-rc.1":         {"registry.example.com:5000", "team/valkey_pg", "1.0.0-rc.1", ""},
	}
	for s, want := range good {
		if r, err := parseImage(s); err != nil || r != want {
			t.Errorf("parseImage(%q) = %+v, %v", s, r, err)
		}
	}
	for _, s := range []string{
		"", "valkey-pg:v1", "meet-bhagdev/valkey-pg:v1", // no registry host
		"ghcr.io/meet-bhagdev/valkey-pg",                       // neither tag nor digest
		"ghcr.io/Meet-Bhagdev/valkey-pg:v1",                    // uppercase path
		"ghcr.io/meet-bhagdev/valkey-pg:v1;reboot",             // shell
		"ghcr.io/meet-bhagdev/valkey-pg:v1 --privileged",       // a second argument
		"ghcr.io/meet-bhagdev/valkey-pg:$(id)",                 // substitution
		"ghcr.io/meet-bhagdev/valkey-pg:v1\nExecStart=/bin/sh", // a new unit line
		"ghcr.io/meet-bhagdev/valkey-pg@sha256:abc",            // short digest
		"ghcr.io/meet-bhagdev/valkey-pg@sha512:" + strings.Repeat("a", 128),
		"-ghcr.io/meet-bhagdev/valkey-pg:v1", // flag-like
		"ghcr.io/meet-bhagdev/valkey-pg:" + strings.Repeat("a", 129),
		"ghcr.io/" + strings.Repeat("a", 250) + ":v1",
	} {
		if _, err := parseImage(s); err == nil {
			t.Errorf("parseImage(%q) accepted", s)
		}
	}
}

// fakeGHCR serves the anonymous token and manifest endpoints the way ghcr.io does.
func fakeGHCR(t *testing.T, contentType string) (registry, *[]string) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:meet-bhagdev/valkey-pg:pull" {
				http.Error(w, "bad scope", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "anon-test-token"})
		case r.URL.Path == "/v2/meet-bhagdev/valkey-pg/manifests/v1.2.3" || r.URL.Path == "/v2/meet-bhagdev/valkey-pg/manifests/"+testDigest:
			if r.Method != http.MethodHead || r.Header.Get("Authorization") != "Bearer anon-test-token" ||
				!strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Docker-Content-Digest", testDigest)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return registry{base: srv.URL, http: srv.Client()}, &seen
}

func TestResolveImage(t *testing.T) {
	ctx := context.Background()
	g, seen := fakeGHCR(t, "application/vnd.oci.image.index.v1+json")
	for _, in := range []string{"ghcr.io/meet-bhagdev/valkey-pg:v1.2.3", "ghcr.io/meet-bhagdev/valkey-pg@" + testDigest, "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3@" + testDigest} {
		got, err := resolveImage(ctx, g, in)
		if err != nil || got != pinnedImg {
			t.Errorf("resolveImage(%q) = %q, %v", in, got, err)
		}
	}
	if (*seen)[0] != "GET /token?scope=repository:meet-bhagdev/valkey-pg:pull" || (*seen)[1] != "HEAD /v2/meet-bhagdev/valkey-pg/manifests/v1.2.3" {
		t.Errorf("requests: %v", *seen)
	}
	for in, want := range map[string]string{
		"ghcr.io/meet-bhagdev/valkey-pg:v9.9.9":                            "not found; images are published only for version tags",
		"ghcr.io/meet-bhagdev/valkey-pg@sha256:" + strings.Repeat("0", 64): "not found",
		"ghcr.io/other/valkey-pg:v1.2.3":                                   "pull token",
		"registry.example.com/valkey-pg:v1.2.3":                            "pin it by digest",
		"valkey-pg:v1.2.3":                                                 "invalid --image",
	} {
		if _, err := resolveImage(ctx, g, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("resolveImage(%q) = %v, want %q", in, err, want)
		}
	}
	// Another registry is fine when the reference already carries its digest.
	if got, err := resolveImage(ctx, g, "registry.example.com/valkey-pg:v1@"+testDigest); err != nil || got != "registry.example.com/valkey-pg@"+testDigest {
		t.Errorf("pinned on another registry: %q, %v", got, err)
	}
	single, _ := fakeGHCR(t, "application/vnd.oci.image.manifest.v1+json")
	if _, err := resolveImage(ctx, single, "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3"); err == nil || !strings.Contains(err.Error(), "not a multi-platform image index") {
		t.Errorf("single-platform manifest: %v", err)
	}
}

func TestResolveImageBadDigestHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:abc; reboot")
	}))
	defer srv.Close()
	if _, err := resolveImage(context.Background(), registry{base: srv.URL, http: srv.Client()}, "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3"); err == nil || !strings.Contains(err.Error(), "registry returned digest") {
		t.Errorf("bad digest header: %v", err)
	}
}

func TestImageModeFlags(t *testing.T) {
	src := func(f func(*addOpts)) *addOpts {
		o := &addOpts{source: "orders-db", nodeType: "cache.r8g.xlarge", proxyType: "c8g.2xlarge", binary: "dist/valkey-pg-linux-arm64"}
		f(o)
		return o
	}
	cases := []struct {
		name, want, image string
		o                 *addOpts
	}{
		{"release default", "", "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3", src(func(o *addOpts) { o.image = "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3" })},
		{"dev default uploads the binary", "", "", src(func(o *addOpts) {})},
		{"explicit binary wins over the default", "", "", src(func(o *addOpts) { o.image = "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3"; o.binarySet = true })},
		{"explicit empty image", "", "", src(func(o *addOpts) { o.image = ""; o.imageSet = true; o.binarySet = true })},
		{"both", "use --image or --binary, not both", "", src(func(o *addOpts) {
			o.image = "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3"
			o.imageSet, o.binarySet = true, true
		})},
		{"bad image", "invalid --image", "", src(func(o *addOpts) { o.image = "ghcr.io/x/y:v1;reboot"; o.imageSet = true })},
		{"bucket without a CA file", "--artifact-bucket is only used with --binary or an --upstream-ca file", "", src(func(o *addOpts) {
			o.image = "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3"
			o.bucket = "my-artifacts"
		})},
		{"bucket with --binary", "", "", src(func(o *addOpts) { o.bucket = "my-artifacts" })},
	}
	for _, c := range cases {
		err := c.o.validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		case c.want == "" && c.o.image != c.image:
			t.Errorf("%s: image %q, want %q", c.name, c.o.image, c.image)
		}
	}
	// With an --upstream-ca file, the bucket carries the bundle.
	dir := t.TempDir()
	caPath := dir + "/ca.pem"
	if err := os.WriteFile(caPath, testCA(t), 0o600); err != nil {
		t.Fatal(err)
	}
	o := upstreamOpts()
	o.image, o.upstreamCA, o.bucket = "ghcr.io/meet-bhagdev/valkey-pg:v1.2.3", caPath, "my-artifacts"
	if err := o.validate(); err != nil {
		t.Errorf("image + CA file + bucket: %v", err)
	}
}

// ---------- image-mode user-data ----------

func TestUserDataImageRDSInstance(t *testing.T) {
	golden, err := os.ReadFile("testdata/userdata-image-rds-instance.golden")
	if err != nil {
		t.Fatal(err)
	}
	ca := caFor(kindRDSInstance, nil, "orders-db-valkey")
	args := serveArgs(publicationName("orders-db-valkey"), "orders-db.abc123xyz.us-east-1.rds.amazonaws.com", 5432, ca.path(), "shop", userSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	ud := imageUserData(pinnedImg, "", "us-east-1", acct, args, ca)
	if ud != string(golden) {
		t.Errorf("image user-data changed:\n%s", ud)
	}
	for _, bad := range []string{"s3api", "sha256sum", "DynamicUser", ":latest", "--privileged", "--publish", "--cap-add"} {
		if strings.Contains(ud, bad) {
			t.Errorf("image user-data contains %q", bad)
		}
	}
	for _, line := range strings.Split(ud, "\n") {
		if strings.Contains(line, "docker run") && (strings.Contains(line, " -p ") || !strings.Contains(line, "--read-only --cap-drop ALL --security-opt no-new-privileges")) {
			t.Errorf("docker run line publishes a port or drops a safeguard: %s", line)
		}
	}
	// The pull and the CA bundle come before the service that needs them.
	if strings.Index(ud, "docker image inspect") > strings.Index(ud, "systemctl enable --now valkey-pg") ||
		strings.Index(ud, "rds-ca.pem https://") > strings.Index(ud, "systemctl enable --now valkey-pg") {
		t.Error("the image or CA bundle arrives after the service starts")
	}
}

func TestUserDataImageUpstream(t *testing.T) {
	ca := caFor(kindUpstream, []byte("pem"), "shop-valkey")
	ca.sha = strings.Repeat("ab", 32)
	args := serveArgs(publicationName("shop-valkey"), "10.20.3.40", 6432, ca.path(), "shop", userSecret, vk, vkSec, time.Minute, 0, 64, "us-east-1")
	ud := imageUserData(pinnedImg, bucket, "us-east-1", acct, args, ca)
	for _, want := range []string{
		"aws s3api get-object --bucket " + bucket + " --key valkey-pg/shop-valkey/upstream-ca.pem --expected-bucket-owner " + acct,
		"echo \"" + ca.sha + "  /opt/valkey-pg/upstream-ca.pem\" | sha256sum -c -\n",
		"-v /opt/valkey-pg/upstream-ca.pem:/opt/valkey-pg/upstream-ca.pem:ro " + pinnedImg + " serve --publication valkey_pg_shop_valkey",
		"--upstream 10.20.3.40:6432 --upstream-ca /opt/valkey-pg/upstream-ca.pem",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("image CA-file user-data lacks %q", want)
		}
	}
	if strings.Index(ud, "upstream-ca.pem\" | sha256sum") > strings.Index(ud, "systemctl enable --now valkey-pg") {
		t.Error("CA checksum check comes after the service starts")
	}
	sys := caFor(kindUpstream, nil, "pub-valkey")
	args = serveArgs(publicationName("pub-valkey"), "db.example.com", 5432, sys.path(), "appdb", userSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	ud = imageUserData(pinnedImg, "", "us-east-1", acct, args, sys)
	if strings.Contains(ud, " -v /opt/valkey-pg/") || strings.Contains(ud, "s3api") || strings.Contains(ud, "rds-ca.pem") {
		t.Errorf("system-roots image user-data mounts or fetches a CA:\n%s", ud)
	}
	if !strings.Contains(ud, "-e AWS_REGION=us-east-1 "+pinnedImg+" serve --publication valkey_pg_pub_valkey") {
		t.Errorf("system-roots ExecStart wrong:\n%s", ud)
	}
}

// remove runs `/opt/valkey-pg/valkey-pg dbclean --from-unit <unit>` on the host.
// Both unit styles must give it the same connection flags.
func TestUnitFlagsBothModes(t *testing.T) {
	ca := caFor(kindRDSInstance, nil, "orders-db-valkey")
	args := serveArgs(publicationName("orders-db-valkey"), "orders-db.abc123xyz.us-east-1.rds.amazonaws.com", 5432, ca.path(), "shop", userSecret, vk, vkSec, 10*time.Minute, 2*time.Second, 0, "us-east-1")
	for name, ud := range map[string]string{
		"binary": userData(bucket, binKey, "us-east-1", acct, binSHA, args, ca),
		"image":  imageUserData(pinnedImg, "", "us-east-1", acct, args, ca),
	} {
		var up, cafile, db, secret, region, pub string
		unitFlags(ud, map[string]*string{"--upstream": &up, "--upstream-ca": &cafile, "--db": &db, "--db-secret-arn": &secret, "--region": &region, "--publication": &pub})
		got := []string{up, cafile, db, secret, region, pub}
		want := []string{"orders-db.abc123xyz.us-east-1.rds.amazonaws.com:5432", "/opt/valkey-pg/rds-ca.pem", "shop", userSecret, "us-east-1", "valkey_pg_orders_db_valkey"}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s unit: %v", name, got)
		}
	}
}

func TestProxyPolicy(t *testing.T) {
	b, _ := json.Marshal(proxyPolicy("orders-db-valkey", []string{userSecret, vkSec}, "", acct))
	if strings.Contains(string(b), "s3:") {
		t.Errorf("image mode without a bucket grants S3: %s", b)
	}
	b, _ = json.Marshal(proxyPolicy("orders-db-valkey", []string{userSecret, vkSec}, bucket, acct))
	if !strings.Contains(string(b), `"arn:aws:s3:::`+bucket+`/valkey-pg/orders-db-valkey/*"`) {
		t.Errorf("binary mode policy: %s", b)
	}
}

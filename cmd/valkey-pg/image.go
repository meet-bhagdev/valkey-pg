package main

// Image mode for valkey-pg add: the proxy host runs the valkey-pg container
// image, pinned to one digest at add time, instead of a binary uploaded to S3.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const imageRepo = "ghcr.io/meet-bhagdev/valkey-pg"

var (
	// registry host with at least one dot, optional port, then lowercase path
	// components, then an optional tag and an optional sha256 digest.
	imageRefRe = regexp.MustCompile(`^((?:[a-z0-9]+(?:-[a-z0-9]+)*\.)+[a-z]{2,}(?::[0-9]{1,5})?)/([a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(sha256:[0-9a-f]{64}))?$`)
	// what reaches user-data: repository@sha256:<digest>, nothing else
	pinnedImageRe = regexp.MustCompile(`^(?:[a-z0-9]+(?:-[a-z0-9]+)*\.)+[a-z]{2,}(?::[0-9]{1,5})?/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*@sha256:[0-9a-f]{64}$`)
	digestRe      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// defaultImage is the image add runs on the proxy host: this release's own
// image, or none for a build from source, which uploads --binary instead.
func defaultImage() string {
	if version == "dev" {
		return ""
	}
	return imageRepo + ":" + version
}

type imageRef struct {
	registry, path, tag, digest string
}

func parseImage(s string) (imageRef, error) {
	m := imageRefRe.FindStringSubmatch(s)
	if m == nil || len(s) > 255 {
		return imageRef{}, fmt.Errorf("invalid --image %q (want registry/name:tag or registry/name@sha256:<digest>, for example %s:v1.0.0)", s, imageRepo)
	}
	r := imageRef{registry: m[1], path: m[2], tag: m[3], digest: m[4]}
	if r.tag == "" && r.digest == "" {
		return imageRef{}, fmt.Errorf("--image %s needs a tag or a digest", s)
	}
	return r, nil
}

func (r imageRef) repo() string { return r.registry + "/" + r.path }

// registry resolves image tags to digests with anonymous pull tokens, the way
// ghcr.io serves public packages.
type registry struct {
	base string
	http *http.Client
}

var ghcr = registry{base: "https://ghcr.io", http: &http.Client{Timeout: 20 * time.Second}}

var indexTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}

// digest returns the digest of the multi-platform index that ref (a tag or a
// digest) names in repository path.
func (g registry) digest(ctx context.Context, path, ref string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/token?scope=repository:"+path+":pull", nil)
	if err != nil {
		return "", err
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("pull token: %w", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&tok)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil || tok.Token == "" {
		return "", fmt.Errorf("pull token for %s: HTTP %d (is the package public?)", path, resp.StatusCode)
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodHead, g.base+"/v2/"+path+"/manifests/"+ref, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	req.Header.Set("Accept", strings.Join(indexTypes, ", "))
	resp, err = g.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("manifest: %w", err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		return "", fmt.Errorf("%s:%s not found; images are published only for version tags (HTTP %d)", path, ref, resp.StatusCode)
	case http.StatusOK:
	default:
		return "", fmt.Errorf("manifest %s:%s: HTTP %d", path, ref, resp.StatusCode)
	}
	ct, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if ct != indexTypes[0] && ct != indexTypes[1] {
		return "", fmt.Errorf("%s:%s is %q, not a multi-platform image index", path, ref, ct)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRe.MatchString(d) {
		return "", fmt.Errorf("manifest %s:%s: registry returned digest %q", path, ref, d)
	}
	return d, nil
}

// resolveImage pins an --image reference to repository@sha256:<digest>. Tags
// are resolved on ghcr.io. Other registries need a reference that already
// carries its digest.
func resolveImage(ctx context.Context, g registry, s string) (string, error) {
	r, err := parseImage(s)
	if err != nil {
		return "", err
	}
	if r.registry == "ghcr.io" {
		ref := r.digest
		if ref == "" {
			ref = r.tag
		}
		d, err := g.digest(ctx, r.path, ref)
		if err != nil {
			return "", fmt.Errorf("--image %s: %w", s, err)
		}
		if r.digest != "" && d != r.digest {
			return "", fmt.Errorf("--image %s: registry returned digest %s", s, d)
		}
		r.digest = d
	} else if r.digest == "" {
		return "", fmt.Errorf("--image %s: pin it by digest (name@sha256:...); add resolves tags only on ghcr.io", s)
	}
	pinned := r.repo() + "@" + r.digest
	if err := check("pinned image", pinned, pinnedImageRe); err != nil {
		return "", err
	}
	return pinned, nil
}

// dockerRun is how the proxy host starts valkey-pg from the image: the host's
// network (private subnet, client security groups only, IMDSv2 at hop limit 1),
// a read-only root file system, no capabilities, the image's nonroot user.
const dockerRun = "/usr/bin/docker run --rm --network host --read-only --cap-drop ALL --security-opt no-new-privileges"

// imageUserData installs Docker from the Amazon Linux repositories, pulls the
// pinned image, and runs serve from a systemd unit. /opt/valkey-pg/valkey-pg is
// a wrapper around the same image, so remove's dbclean runs as before.
func imageUserData(image, bucket, region, account, serveArgs string, ca caFetch) string {
	var mount string
	if p := ca.path(); p != "system" {
		mount = fmt.Sprintf(" -v %[1]s:%[1]s:ro", p)
	}
	return fmt.Sprintf(`#!/bin/bash
set -euxo pipefail
mkdir -p /opt/valkey-pg
for i in $(seq 1 10); do dnf install -y docker && break || sleep 10; done
systemctl enable --now docker
for i in $(seq 1 30); do docker pull %[1]s && break || sleep 5; done
docker image inspect %[1]s >/dev/null
%[2]scat >/etc/sysctl.d/90-valkey-pg.conf <<'EOF'
net.core.somaxconn = 4096
net.ipv4.tcp_max_syn_backlog = 4096
net.ipv4.ip_local_port_range = 10000 65000
EOF
sysctl --system
cat >/opt/valkey-pg/valkey-pg <<'EOF'
#!/bin/sh
exec %[3]s -e AWS_REGION=%[4]s%[5]s -v /etc/systemd/system/valkey-pg.service:/etc/systemd/system/valkey-pg.service:ro %[1]s "$@"
EOF
chmod 755 /opt/valkey-pg/valkey-pg
cat >/etc/systemd/system/valkey-pg.service <<'EOF'
[Unit]
Description=valkey-pg Valkey read replica for PostgreSQL
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service
[Service]
ExecStartPre=-/usr/bin/docker rm -f valkey-pg
ExecStart=/usr/bin/docker run --rm --name valkey-pg --network host --read-only --cap-drop ALL --security-opt no-new-privileges --ulimit nofile=1048576:1048576 -e AWS_REGION=%[4]s%[5]s %[1]s serve %[6]s
ExecStop=-/usr/bin/docker stop valkey-pg
Restart=always
RestartSec=2
[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now valkey-pg
`, image, fetchCAScript(bucket, region, account, ca), dockerRun, region, mount, serveArgs)
}

// imageMode decides between --image and --binary: an explicit --binary wins
// over the release's default image, and naming both is an error. It runs after
// --upstream-ca is loaded.
func (o *addOpts) imageMode() error {
	switch {
	case o.imageSet && o.binarySet && o.image != "":
		return errors.New("use --image or --binary, not both")
	case o.binarySet:
		o.image = ""
	}
	if o.image == "" {
		return nil
	}
	if _, err := parseImage(o.image); err != nil {
		return err
	}
	if o.bucket != "" && o.caPEM == nil {
		return errors.New("--artifact-bucket is only used with --binary or an --upstream-ca file; with --image the host pulls the image")
	}
	return nil
}

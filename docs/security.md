# Security

- `valkey-pg add` puts the proxy host and Valkey in the primary's DB subnets and launches the proxy with no public IP. The proxy admits ports 5432 and 9187 only from client security groups, and Valkey admits only the proxy. Nothing opens SSH, and hosts are reached through SSM.
- Port 9187 serves unauthenticated JSON status (counters, LSN, table counts) to the client groups.
- Clients must use TLS. The default self-signed certificate supports `sslmode=require`. `verify-full` needs `valkey-pg serve --client-tls cert.pem,key.pem`, which `valkey-pg add` doesn't expose yet. The proxy uses `verify-full` to RDS and TLS with AUTH to Valkey.
- Clients send their password over TLS, and the proxy logs in to RDS as that user, as PgBouncer does. It uses SCRAM channel binding when the role has a SCRAM password.
- Database and Valkey credentials stay in Secrets Manager. Flags carry only secret ARNs, and valkey-pg doesn't log credentials. The proxy re-reads the database secret on every change-stream reconnect, so rotation works.
- The proxy host runs the image `ghcr.io/meet-bhagdev/valkey-pg` by digest. `valkey-pg add` resolves the tag to the digest of its multi-platform index before anything is created and shows it in the resource list, and Docker on the host checks what it pulls against that digest. The container runs as uid 65532 with a read-only root file system, no capabilities and `no-new-privileges`. It uses the host's network, so the security groups above still decide who reaches it, and it gets no new listening port.
- Release images carry an SBOM and SLSA provenance, and the image workflow signs each one with cosign keyless. Check a version with `cosign verify ghcr.io/meet-bhagdev/valkey-pg:<version> --certificate-identity-regexp '^https://github.com/meet-bhagdev/valkey-pg/\.github/workflows/image\.yml@refs/tags/v' --certificate-oidc-issuer https://token.actions.githubusercontent.com`.
- A source build uploads its binary with `valkey-pg add --binary` to a bucket it verifies is owned by your account. The proxy host downloads it with an owner check and refuses to start unless its SHA-256 matches. An `--upstream-ca` file takes the same path in both modes.
- The image's build context holds only `go.mod`, `go.sum`, `cmd/` and `internal/` ([.dockerignore](../.dockerignore)), so local files such as `.env.sh` never reach an image.
- [The operator policy](../skills/valkey-pg/reference/operator-iam-policy.json) scopes deletes to resources tagged `valkey-pg-replica`, and `valkey-pg remove` deletes only resources carrying that tag. It still lets the operator write an inline policy on `valkey-pg-*-proxy` roles and pass them to EC2, so treat it as a privileged policy.
- `valkey-pg add` validates every name, ARN, endpoint and image reference that reaches the proxy host's boot script or a shell command.
- Cache keys include the database role. A `REVOKE` can take up to the TTL (10 minutes by default) to reach cached results.

The secure defaults that every change must keep are listed in [AGENTS.md](../AGENTS.md#invariants-dont-break-these).

## Reporting a security issue

Report security issues through [CONTRIBUTING.md](../CONTRIBUTING.md#security-issues), which points to the AWS vulnerability reporting page. Please do not open a public GitHub issue.

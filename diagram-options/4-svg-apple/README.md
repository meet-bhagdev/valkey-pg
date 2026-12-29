# Option 4: Apple-style SVG

A hand-authored SVG in the demo site's visual language: soft rounded cards on a light gray private-subnet panel, thin gray lines, system font, and one accent blue reserved for the cache-hit path, with separate light and dark files.

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="architecture-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="architecture-light.svg">
  <img src="architecture-light.svg" width="830" alt="valkey-pg architecture. The application connects to the valkey-pg proxy over TLS. A hit is answered from Valkey on Amazon ElastiCache. A miss runs on the PostgreSQL primary, which can be RDS, Aurora or self-managed, and the result is stored in Valkey. Writes pass through the proxy unchanged or go straight to the primary. A change-stream worker on the proxy host follows the primary's logical replication stream, and each commit bumps the table's generation. The proxy host, Valkey and the primary sit in private subnets with no public IP. If the change stream or Valkey is down, reads go to the primary.">
</picture>

A hit returns the exact bytes Postgres sent and never touches the primary. Cache keys embed each table's generation, so a commit makes that table's older cached results unreachable within the 2 s default window, and writes are never cached.

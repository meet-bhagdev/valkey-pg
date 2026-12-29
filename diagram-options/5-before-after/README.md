# Option 5: Before and after

Two parallel panels, today's read replicas next to valkey-pg, so a reader sees in one look that repeated reads move off full database copies and onto Valkey.

## Replacement for the README's `## Architecture` section

````markdown
## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="architecture-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="architecture-light.svg">
    <img src="architecture-light.svg" width="830" alt="Two panels. Today: the application sends reads to three RDS read replicas, each a full copy that replays every write from the PostgreSQL primary. With valkey-pg: the application sends reads to the valkey-pg proxy, repeated reads are answered from Valkey, a miss runs once on the primary, and the primary's change stream keeps the cache fresh.">
  </picture>
</p>

Writes go to the primary as before, directly or forwarded unchanged by valkey-pg, and are never cached. valkey-pg and Valkey run in private subnets next to the primary, and if the change stream or Valkey is unavailable, reads go to the primary.
````

In the real README the image paths would be `docs/img/architecture-light.svg` and `docs/img/architecture-dark.svg`.

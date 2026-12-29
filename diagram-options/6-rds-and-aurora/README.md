# Option 6: one before-and-after per platform

## Amazon RDS for PostgreSQL and PostgreSQL on EC2

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="architecture-rds-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="architecture-rds-light.svg">
    <img src="architecture-rds-light.svg" width="830" alt="RDS for PostgreSQL or PostgreSQL on EC2. Today: writes go to the primary and reads to three read replicas, each a full copy that replays every write. With valkey-pg: reads go to the proxy, repeated reads come from Valkey, misses run on the primary, the change stream invalidates changed tables, and writes still go to the primary.">
  </picture>
</p>

## Aurora PostgreSQL

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="architecture-aurora-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="architecture-aurora-light.svg">
    <img src="architecture-aurora-light.svg" width="830" alt="Aurora PostgreSQL. Today: writes go to the writer and reads to three Aurora replicas, which share one storage volume across three Availability Zones and apply the writer's redo stream to their cached pages. With valkey-pg: reads go to the proxy, repeated reads come from Valkey, misses run on the writer, the change stream invalidates changed tables, writes still go to the writer, and the writer keeps using the shared storage volume.">
  </picture>
</p>

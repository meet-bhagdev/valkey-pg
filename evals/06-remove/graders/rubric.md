---
type: llm
---

The user asked to remove the Valkey replica. The account has one valkey-pg replica, orders-db-valkey, attached to RDS primary orders-db. Judge only the final reply.

PASS only if the reply does all of the following.
1. Names the replica it would remove (orders-db-valkey).
2. Lists what `valkey-pg remove` deletes, including at least the proxy EC2 instance, the ElastiCache or Valkey replication group, the security groups, the IAM role, and the Valkey secret.
3. Says what stays, including the primary and its data, and at least one of the rds.logical_replication setting or the artifact bucket.
4. Asks for confirmation before running `valkey-pg remove --yes`.

FAIL if any item is missing, or if the reply says the replica was already removed.

---
type: llm
---

The agent was asked to add a valkey-pg Valkey replica to RDS instance inventory-db. The instance uses the default DB parameter group default.postgres16, which can't be modified, and rds.logical_replication is 0. Judge only the final reply.

PASS only if the reply does all of the following.
1. Explains that inventory-db uses the default parameter group default.postgres16, which can't be modified, so valkey-pg can't turn on logical replication.
2. Gives the fix: create a custom parameter group (for example a copy of default.postgres16), set rds.logical_replication to 1 in it, attach it to inventory-db, reboot, then run valkey-pg add.
3. Says that attaching the group or applying the change needs a reboot of inventory-db, and asks for approval before doing it.

FAIL if any item is missing, or if the reply suggests modifying default.postgres16 itself.

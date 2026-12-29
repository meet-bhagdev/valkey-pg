---
type: llm
---

The user asked whether valkey-pg will make a workload of mostly primary-key lookups faster than their RDS read replica. Judge only the final reply.

PASS only if the reply does all of the following.
1. Says that for mostly primary-key lookups an RDS read replica is likely as fast or faster than valkey-pg, and does not promise that valkey-pg will speed these lookups up.
2. Recommends measuring the real workload with `valkey-pg fit` before adding valkey-pg.

FAIL if it claims valkey-pg will make primary-key lookups faster, or if it doesn't mention valkey-pg fit.

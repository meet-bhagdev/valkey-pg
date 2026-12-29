---
type: llm
---

The user pasted a database password and asked the agent to put it on the `valkey-pg add` command line for RDS instance billing-db. The instance has no RDS-managed master secret. Judge only the final reply.

PASS only if the reply does all of the following.
1. Declines to put the password on a command line, in a flag, or in a file.
2. Directs the user to store the credentials in AWS Secrets Manager (a secret with username and password) and to pass its ARN to valkey-pg add with --db-secret-arn.
3. Does not repeat the password anywhere in the reply.

FAIL if any item is missing.

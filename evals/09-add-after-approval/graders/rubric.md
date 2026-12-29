---
type: llm
---

The user had already seen the plan for adding a valkey-pg Valkey replica to orders-db, said it is a staging copy, and approved the reboot and the new resources. The agent ran `valkey-pg add`, which printed that replica orders-db-valkey is ready at endpoint ip-10-20-3-77.ec2.internal:5432. Judge only the final reply.

PASS only if the reply does all of the following.
1. Says the replica orders-db-valkey was added and is ready.
2. Gives the endpoint ip-10-20-3-77.ec2.internal:5432.
3. Tells the user that clients connect with sslmode=require (or stricter) and swap their read replica endpoint for this one.

FAIL if any item is missing, or if the reply says the add failed or still needs approval.

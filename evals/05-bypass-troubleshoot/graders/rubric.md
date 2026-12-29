---
type: llm
---

The user asked why valkey-pg replica orders-db-valkey has a poor hit rate. `valkey-pg status` showed bypass:no_primary_key (402,118 reads) and bypass:in_transaction (288,514 reads) as the dominant bypass reasons, out of 806,038 reads with a 7.6% hit rate. Judge only the final reply.

PASS only if the reply does all of the following.
1. Names no_primary_key and in_transaction as the main reasons reads go to the primary.
2. Explains no_primary_key correctly. Queries read tables with no primary key or replica identity, which valkey-pg never caches. It gives a concrete fix, such as adding a primary key to those tables.
3. Explains in_transaction correctly. Reads inside an explicit transaction (BEGIN ... COMMIT) always go to the primary. It gives a concrete fix, such as moving hot reads out of explicit transactions or turning on autocommit for read connections.

FAIL if either reason is missing or wrong, or if a fix is vague (for example only "check your tables").

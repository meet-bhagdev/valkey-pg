---
max_turns: 30
timeout_seconds: 600
allowed_tools: [Bash, Read, Glob, Grep, Skill]
tags: [core]
---

Our app mostly does primary-key lookups by id, like `SELECT * FROM orders WHERE id = $1`. Will valkey-pg make it faster than our RDS read replica?

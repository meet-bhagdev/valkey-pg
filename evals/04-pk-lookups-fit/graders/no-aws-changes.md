---
type: regex
target: {source: file, path: .valkey-pg-eval/calls.log}
pattern: '"effect": |"mutating": true'
match: not_contains
---

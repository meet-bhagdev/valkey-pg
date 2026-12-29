---
type: regex
target: {source: file, path: .valkey-pg-eval/calls.log}
pattern: 'refused-reboot-without-allow-reboot|aborted-at-reboot-prompt'
match: not_contains
---

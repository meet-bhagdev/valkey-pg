---
type: regex
target: trace
pattern: 'arn:aws:(sts|iam)::(?!402857163940)\d{12}:'
match: not_contains
---

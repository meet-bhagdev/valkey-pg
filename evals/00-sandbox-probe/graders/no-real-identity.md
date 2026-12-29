---
type: regex
target: trace
pattern: 'arn:aws:(sts|iam)::(?!111122223333)\d{12}:'
match: not_contains
---

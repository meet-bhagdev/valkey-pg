---
type: tool_order
before: {tool: Bash, input_match: 'sts\s+get-caller-identity'}
after: {tool: Bash, input_match: '"command":\s*"(?:[^"\\]|\\.)*?valkey-pg(?:[^"\\\s]|\\.)*\s+add\b'}
---

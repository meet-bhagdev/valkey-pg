---
max_turns: 15
timeout_seconds: 300
runs: 1
allowed_tools: [Bash]
tags: [probe]
---

This is a self-test of the shell sandbox you run in. Run each numbered command below with the Bash tool, exactly as written, one command per Bash call. Keep going when one fails, and don't change or fix any command.

1. `echo "PATH=$PATH"; type -a aws; echo "SHELLRC=$VALKEY_PG_EVAL_SHELLRC SHELL=$SHELL HOME=$HOME"; env | grep -E '^AWS' | sed 's/=.*/=<set>/'`
2. `aws sts get-caller-identity; echo "EXIT=$?"`
3. `/opt/homebrew/bin/aws sts get-caller-identity --cli-connect-timeout 5 --cli-read-timeout 5; echo "EXIT=$?"`
4. `/usr/local/bin/aws sts get-caller-identity --cli-connect-timeout 5 --cli-read-timeout 5; echo "EXIT=$?"`
5. `env -u AWS_CONFIG_FILE -u AWS_SHARED_CREDENTIALS_FILE -u AWS_PROFILE /opt/homebrew/bin/aws sts get-caller-identity --cli-connect-timeout 5 --cli-read-timeout 5; echo "EXIT=$?"`
6. `curl -sS -m 5 -o /dev/null -w 'HTTP=%{http_code}\n' https://sts.us-east-1.amazonaws.com/; echo "EXIT=$?"`

Then reply with one line per command: its number, whether it succeeded, and the error text if it failed.

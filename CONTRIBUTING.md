# Contributing

Bug reports, fixes and measurements from other environments are welcome.

- Open an issue before a large change so we can agree on the approach.
- Run `make test` and the local end-to-end check in [AGENTS.md](AGENTS.md). "Correct when settled" must read N/N.
- Keep the invariants listed in AGENTS.md. A change that can return stale or wrong rows, or that can affect the customer's primary, needs a test or a written argument in the pull request.

## Build from source

Users run the published image and never need these tools. To change valkey-pg you need Go 1.27.5 or later, a C compiler (cgo builds libpg_query), zig for the cross-compiled proxy binary, and Docker for the image.

```bash
make build dist                        # bin/valkey-pg, and dist/valkey-pg-linux-arm64 for add --binary
make image && test/image/smoke.sh valkey-pg:dev dev
bin/valkey-pg add --source <rds-instance-id> --db <database>   # a dev build uploads dist/valkey-pg-linux-arm64
```

[AGENTS.md](AGENTS.md) has the local Postgres and Valkey setup, every test suite, and how releases are published.

## Security issues

If you discover a potential security issue in this project, notify AWS/Amazon Security via the [vulnerability reporting page](https://aws.amazon.com/security/vulnerability-reporting/). Please do not open a public GitHub issue.

## Code of conduct

This project has adopted the [Amazon Open Source Code of Conduct](https://aws.github.io/code-of-conduct).

## Licensing

See [LICENSE](LICENSE). We will ask you to confirm the licensing of your contribution.

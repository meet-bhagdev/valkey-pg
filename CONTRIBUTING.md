# Contributing

Bug reports, fixes and measurements from other environments are welcome.

- Open an issue before a large change so we can agree on the approach.
- Run `make test` and the local end-to-end check in [AGENTS.md](AGENTS.md). "Correct when settled" must read N/N.
- Keep the invariants listed in AGENTS.md. A change that can return stale or wrong rows, or that can affect the customer's primary, needs a test or a written argument in the pull request.

## Security issues

If you discover a potential security issue in this project, notify AWS/Amazon Security via the [vulnerability reporting page](https://aws.amazon.com/security/vulnerability-reporting/). Please do not open a public GitHub issue.

## Code of conduct

This project has adopted the [Amazon Open Source Code of Conduct](https://aws.github.io/code-of-conduct).

## Licensing

See [LICENSE](LICENSE). We will ask you to confirm the licensing of your contribution.

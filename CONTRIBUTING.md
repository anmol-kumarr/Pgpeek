# Contributing

Contributions are very welcome and appreciated: bug reports, ideas, documentation fixes and code.

## Report a problem or suggest a feature

Open an issue. Include your operating system, `pgpeek --version`, your database and its version, the steps you took and the error text.

**Never paste your database URL or real data.** The URL contains your password.

## Send a change

1. Fork the repository and create a branch.
2. Make your change. [How it works](docs/HOW-IT-WORKS.md) explains the layout.
3. Check it: `gofmt -l .` should print nothing, and `go vet ./...` and `go test ./...` should pass. Tests for SQLite always run; for the others, set the variables listed at the top of `engine_test.go` to servers you can spare.
4. Try it against a test database with `go run . --no-open`.
5. Open a pull request that says what changed and why.

Keep it small and light: no frontend framework or build step, and no new dependency without a good reason.

## Ideas to start with

- CSV import
- Forms for creating and altering tables
- More databases, such as SQL Server

By contributing, you agree that your work is released under the [MIT License](LICENSE).

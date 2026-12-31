# opamp-roam: rules for agents

Read [DESIGN.md](DESIGN.md) first: it holds the rules that the code must follow. A change of the behaviour changes
DESIGN.md in the same pull request.

## Privacy: this repository is public

Never add the real host name, domain or address of a private setup, a device id, a secret, a private name of a person,
household or company, a private file path, or the name, issue or link of a private repository. This holds for code, tests,
docs, commits, branch names, pull requests, issues and comments. Use `example.com`, `192.0.2.0/24`, `localhost`, and
agent names like `phone-a`.

## How to work

- The smallest change that does the job. One change for each pull request.
- The title of a pull request is a Conventional Commit (`feat:`, `fix:`, `docs:`, ...): it makes the next version and the
  release notes, so write it for users.
- Before you push, run what CI runs: `gofmt -l .`, `go vet ./...`, `go test -race ./...`.
- Few dependencies: each new one needs a reason in the pull request.
- Never log or show a token, a header value or a URL with a login.
- A secret goes to a program through its environment or a file, never on the command line.
- Plain, simple English in docs, messages and commits.

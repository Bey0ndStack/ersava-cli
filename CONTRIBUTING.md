# Contributing

**Found something, or miss something? Open an [issue](https://github.com/Bey0ndStack/ersava-cli/issues).** Say what you typed, what happened, and what `ersava version` prints. Never paste a token.

The programs are written beside the API they speak to, in a repository that is not public. After each change there, this repository takes the newest state by itself ([follow.yml](.github/workflows/follow.yml)). A pull request here would be overwritten by the next one, so please open an issue first: we bring the change over and name you.

## For the team

1. Change `go/` in `Bey0ndStack/ersava`, with a pull request there.
2. `go vet ./... && go test ./...`, and with a real Docker `sudo env "PATH=$PATH" go test -tags docker ./internal/agent`.
3. For a release: raise [`VERSION`](VERSION) and write what changed into [`CHANGELOG.md`](CHANGELOG.md), in the same pull request.

Everything after the merge happens by itself: the copy, the checks here, and the release when `VERSION` is new.

Standard library only: nothing from third parties runs on a customer's machine. Tests must keep 80% of the statements covered.

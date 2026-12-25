<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/ersava-on-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/ersava-on-light.svg">
    <img alt="Ersava CLI by BeyondStack" src="assets/ersava-on-light.svg" height="150">
  </picture>
</p>

<p align="center">
  <strong>Deploy from a terminal or a pipeline, and run applications on your own server.</strong>
</p>

<p align="center">
  <a href="https://github.com/Bey0ndStack/ersava-cli/actions/workflows/checks.yml"><img alt="Checks" src="https://github.com/Bey0ndStack/ersava-cli/actions/workflows/checks.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/Bey0ndStack/ersava-cli/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/Bey0ndStack/ersava-cli?style=flat-square&amp;color=2F6BFF"></a>
  <img alt="Go: 1.24" src="https://img.shields.io/badge/Go-1.24-2F6BFF?style=flat-square">
  <img alt="dependencies: none" src="https://img.shields.io/badge/dependencies-none-19D3C5?style=flat-square">
  <img alt="license: proprietary" src="https://img.shields.io/badge/license-proprietary-12161C?style=flat-square">
</p>

<p align="center">
  <a href="#what-it-is">What it is</a> &middot;
  <a href="#where-it-fits">Where it fits</a> &middot;
  <a href="#install">Install</a> &middot;
  <a href="#use">Use</a> &middot;
  <a href="#the-agent">The agent</a> &middot;
  <a href="#work-on-it">Work on it</a>
</p>

---

## What it is

[Ersava](#where-it-fits) turns a repository into a running application, in your own AWS account or on your own server, and a person approves every change. These are its two programs for machines that are not ours. They are written in Go with the standard library only: one file to download, nothing to install next to it, and nothing from third parties to update.

| Program | Runs | Does |
|---|---|---|
| `ersava` | on a laptop, in a pipeline | deploys, promotes, goes back, approves and sets variables through Ersava's API |
| `ersava-agent` | on your own Linux server, as a service | asks Ersava for approved work and turns a signed plan into containers |

> No installation of Ersava is open to the public yet. The programs can be read, built and installed, and there is nothing to sign in to for now.

## Where it fits

| Part | What it is |
|---|---|
| Ersava | The product: site, API, analysis, design, deployments. Its code is not public |
| **`ersava-cli`** (you are here) | What runs on your side. Public, so that you can read it before you run it |

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/Bey0ndStack/ersava-cli/main/install.sh | sh
```

It goes into `~/.local/bin`, or into `$ERSAVA_BIN`. Linux and macOS, on Intel and ARM; for Windows there is an archive in each [release](https://github.com/Bey0ndStack/ersava-cli/releases). With Go: `go install github.com/Bey0ndStack/ersava-cli/cmd/ersava@latest`.

Which commit and which workflow built a file is signed by GitHub, and can be asked:

```sh
gh attestation verify ersava_*.tar.gz --repo Bey0ndStack/ersava-cli
```

The agent is installed by a command that Ersava shows under **Servers**, with a one-time key. That installer also wants the signature of the installation itself.

## Use

Create an API token in Ersava under **Members and access → API tokens**, then:

```sh
ersava login --api https://<address of Ersava's API>
ersava environments
ersava deploy shop/staging
ersava promote shop/staging shop/production
ersava help
```

The token is kept in your configuration folder, readable only by you, and is sent to that one address only.

### In a pipeline

Your tests stay where they are. After them, one job brings the tested commit into an environment and waits for the result. On GitHub Actions and GitLab CI it needs no stored key: Ersava shows the job to paste under **New code → Pipelines**. Everywhere else, use a token:

```sh
ersava deploy shop/production --commit "$COMMIT"     # with ERSAVA_API_URL and ERSAVA_TOKEN
```

- The plan still needs an approval, from a person or from the rule of the environment. The step waits for it, up to `--timeout` (one hour).
- `--approve` lets the pipeline approve by itself. The token needs the scope `approve` for that, and two people can be required per environment, which no token gets around.
- If the environment waits for the checks of a commit, name them in its rule for new code (for example `test`). Otherwise Ersava would wait for the job that waits for Ersava.
- Exit codes: `0` live, `1` refused or failed, `2` wrong command, `3` still running when the time was up. The address of the application is the only thing on standard output; `--json` prints the whole deployment instead.

## The agent

On the server, `ersava-agent help` lists what a person can do there: `status`, `backup`, `restore`, `update` and `uninstall`.

| Where | What |
|---|---|
| `/etc/ersava/agent.json` | who this server is: its two private keys, readable by root only |
| `/opt/ersava/apps/<environment>` | the Compose files of the last releases and the password of the database, readable by root only |
| `/opt/ersava/proxy` | the configuration of the one web proxy |
| `/var/backups/ersava/<environment>` | daily backups of the database, the ones before each release, and the last one before destroying |

It opens no port. It calls Ersava over HTTPS every few seconds, signs each call, and does only what is signed by Ersava for this server, still valid, not done before, and has the fingerprint somebody approved. More in [SECURITY.md](SECURITY.md).

## Work on it

[CONTRIBUTING.md](CONTRIBUTING.md) says how to tell us about a problem, and how a change gets in.

```sh
go vet ./... && go test ./...
sudo env "PATH=$PATH" go test -tags docker ./internal/agent   # the whole way, with a real Docker
scripts/build.sh 0.0.0                                        # every archive, into dist
```

| Folder | What is in it |
|---|---|
| `cmd/` | the two programs |
| `internal/agent`, `internal/bridge` | what happens on a server, and between several servers |
| `internal/cli`, `internal/config` | the commands, and where the token is kept |
| `internal/api` | the API as these programs need it. `testdata/outline.json` lists its routes; the tests fail when this code asks for something the API does not have |
| `internal/release` | signed releases |
| `scripts/` | building every archive, with the same bytes each time, and signing the list |
| [`VERSION`](VERSION), [`CHANGELOG.md`](CHANGELOG.md) | a new version is released by itself when every check is green |

## License

Copyright (c) 2026 BeyondStack and Yousef Ahmed Maher. All rights reserved. You may read the source and run unmodified copies to use Ersava; everything else is in [LICENSE](LICENSE).

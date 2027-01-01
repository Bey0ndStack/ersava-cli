# Changes

The newest version stands on top. A version that is not released yet is released by itself, after every check is green ([release.yml](.github/workflows/release.yml)).

## 0.2.0

- `ersava-agent` runs applications of many containers on one server: their services, workers, queues and jobs, in the order they need, with a database for each service. A release changes only the containers that are different.
- A store for files that speaks S3, for applications that keep files there, and further names below the domain.
- The daily backup of such an application holds all of its databases.

## 0.1.0

The first version that everybody can read and install.

- `ersava` for Linux, macOS and Windows: sign in, deploy, promote, go back, approve, set variables, read logs, from a terminal or a pipeline.
- `ersava-agent` for a Linux server of your own: joins with a one-time key, does only what Ersava signed for this server, opens no port.
- No installation of Ersava is open to the public yet, so there is nothing to sign in to for now.

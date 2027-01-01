# Changes

The newest version stands on top. A version that is not released yet is released by itself, after every check is green ([release.yml](.github/workflows/release.yml)).

## 0.5.2

- Outside production a container may take up to four times its size while the server has room, and never more than half of the server. In production, and where somebody chose the size, the size is the limit.
- When the system ends a container because it wants more memory than it may take, the release says so, with the limit.
- A release of many containers ends well only when every container has stayed up for half a minute. One that answers and ends again and again is taken back.
- A container that ends again and again counts as not running, so the alert for it comes.
- Should the server itself run out of memory, a service is ended before a database.
- A new folder belongs to the user that its container runs as, so a program that is not root can write into it.
- An image behind a registry that only passes on what Docker Hub has is taken from Docker Hub when that registry is at its limit.
- Copies of files leave out a folder that no release has made yet, and no longer call it a problem.

## 0.5.1

- A build waits and tries again when a registry is busy or away for a moment.
- A release whose design has no database, cache or files any more ends well. Their containers stop and their volumes stay.

## 0.5.0

- `ersava-agent copies files on` copies the files of applications too: the objects of their store and the folders on their volumes. Each file leaves once; a list for each day can be put back with `copies files back`.
- `ersava-agent copies` shows small copies in KB.

## 0.4.0

- `ersava-agent copies` keeps backups in a second place: a bucket of yours that speaks S3. They are encrypted before they leave, and once a week the newest is put back into an empty database to see that it can be used.
- What builds keep for the next time is given back when the disk gets narrow.

## 0.3.0

- `ersava-agent` can look at what runs on a server already: containers, services, sites, scheduled jobs and repositories. It is off until somebody turns it on in Ersava, it changes nothing, and of variables it reads only the names.
- Health checks of a Compose file keep their first word. Containers such as Kafka never became healthy before.
- An order that was interrupted, by an update of the agent or a restart of the server, is ended after the next start. Ersava waited for it before.

## 0.2.0

- `ersava-agent` runs applications of many containers on one server: their services, workers, queues and jobs, in the order they need, with a database for each service. A release changes only the containers that are different.
- A store for files that speaks S3, for applications that keep files there, and further names below the domain.
- The daily backup of such an application holds all of its databases.

## 0.1.0

The first version that everybody can read and install.

- `ersava` for Linux, macOS and Windows: sign in, deploy, promote, go back, approve, set variables, read logs, from a terminal or a pipeline.
- `ersava-agent` for a Linux server of your own: joins with a one-time key, does only what Ersava signed for this server, opens no port.
- No installation of Ersava is open to the public yet, so there is nothing to sign in to for now.

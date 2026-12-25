# Security

Please report a weakness privately: **[Report a vulnerability](https://github.com/Bey0ndStack/ersava-cli/security/advisories/new)**, never in an issue. Say what is affected, what somebody could do with it, and how to see it. Send no keys and no data of real people.

Only the newest release is looked after.

What protects a machine that runs these programs:

- Each release says which commit and which workflow built it, and GitHub signs that: `gh attestation verify <file> --repo Bey0ndStack/ersava-cli`.
- An installation of Ersava signs the list of the release it uses with a key of its own. Its installers and `ersava-agent update` check that signature before they keep a file, and believe nothing else, not even Ersava's own API.
- The agent opens no port. It calls Ersava over HTTPS and signs each call.
- It does only what is signed by Ersava for this server, still valid, not done before, and has the fingerprint that somebody approved. A plan has no field for a command, a folder of the server or a port of a service.
- Its keys and the values of secrets are readable by root only.
- No code of third parties: the standard library of Go, checked for known problems at every change.

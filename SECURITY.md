# Security

## Reporting

Report vulnerabilities privately through GitHub's "Report a vulnerability"
(Security tab of snclabs/ctxvault). Please do not open a public issue.

## Design

- **Authentication**: bearer tokens of at least 16 characters, compared in
  constant time; roles read < write < admin. `auth.required` is on by default.
- **Network access**: `server.access.allow` admits only the listed IP
  addresses, CIDR ranges and host names (host names are re-resolved); other
  clients are refused before authentication, or at the connection when
  health checks are not exempt. `X-Forwarded-For` is used only from
  `trusted_proxies`, so a client cannot claim an allowed address.
- **Transport**: HTTPS with TLS 1.2 or 1.3 only; optional client certificates
  (`server.https.client_ca_file`); certificates are re-read when the files
  change. Database connections use the TLS settings of each DSN or `tls:`.
- **Secrets**: tokens and connection strings can come from files or
  environment variables; connection strings are logged with the password
  hidden. `ctxvault init` writes secret files with mode 0600.
- **Integrity**: every chunk is checked against its address when read
  locally or fetched from another node.
- **Addresses that do not reveal content**: with `storage.address_key`,
  addresses are HMAC-SHA256 under a secret key, so the addresses in a mapping
  database cannot be used to confirm a guessed chunk. Sentence marks are
  keyed the same way. Without a key they are plain SHA-256, which a short,
  guessable paragraph or sentence can be matched against. The key can be
  introduced or rotated later (`ctxvault readdress`).
- **Isolation of database objects**: CtxVault refuses tables, collections,
  indexes or keys that it did not create, and databases written by a newer
  schema.
- **Limits**: request size, chunk count, concurrent requests and disk quota
  are bounded (`limits`, `storage.max_bytes`).
- **Runtime**: the container runs as a non-root user on a read-only root file
  system in the Helm chart; the systemd unit is sandboxed and may write only
  to its state directory.

Chunks are stored as plain files (optionally deflate-compressed), not
encrypted: protect `storage.data_dir` with disk or volume encryption and file
permissions.

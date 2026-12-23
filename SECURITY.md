# Security

walpin is early software and is not ready for production.

## Reporting a vulnerability
Please use GitHub's private vulnerability reporting: the **Security** tab of the
repository, then **Report a vulnerability**. Do not open a public issue for it.
Only the latest release gets fixes.

## What walpin trusts
**Clients must be trusted applications.** walpin is a router, not an access
control layer.
- Every client statement runs on the clusters as the role in the proxy's
  connection strings, whoever logged in to the proxy.
- A user may connect to every tenant unless the auth file
  [limits it](docs/proxy.md#limiting-a-user-to-some-tenants). A tenant name selects a pin; it does
  not isolate rows, and the limit only checks the name given at login.
- Server connections are shared. Session state is removed between transactions,
  but wire-protocol prepared statements remain, readable by other clients
  ([details](docs/proxy.md#session-state-is-not-kept)).
- So give the proxy a role of its own and the runner another, with the grants in
  [guard.sql](deploy/sql/guard.sql), and verify them with
  `walpin check -proxy-role NAME`. Clients then cannot fence a proxy or hide a
  connection from the reaper, and `test/proxy/guard_abuse_test.go` covers the
  attacks tried.
- With a superuser, an owner of the `walpin` objects, or a role that may update
  or delete there, a client can defeat the protection against a proxy that dies,
  and make proxies refuse all work. walpin does not refuse to run that way.
- The separate roles do not make walpin safe for hostile clients. A client can
  still hold up the release or reaping of tenants, for example with a long
  transaction or by adding rows to `walpin.backends`.

**Whoever can write the pin store controls routing.** Removing or changing a pin
can send a tenant to a cluster that lacks its latest writes. Give the store's
role to walpin alone.

**The ramp file** decides where unpinned tenants go. Protect it like
configuration.

## Network and secrets
- Without `-auth-file` the proxy accepts connections on loopback only. Any other
  address needs an auth file and TLS. TLS is server-side only.
- Encryption from walpin to the clusters and the store is whatever the connection
  strings ask for. Use `sslmode=verify-full` across networks you do not trust.
- `-metrics-listen` is plain HTTP. `-metrics-token-file` makes `/metrics` ask for a bearer token; without it there
  is no authentication. Either way keep it on a private address: the token is sent unencrypted.
- Pass passwords in environment variables or a `.pgpass` file, not in flags,
  which other users of the host can see.
- The auth file may hold plain-text passwords. Prefer SCRAM secrets, and restrict
  who can read the file.

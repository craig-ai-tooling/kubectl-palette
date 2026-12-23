# kubectl-palette design

Status: prototype design, 11/18/26. Facts under "Measured" were checked against a live
Palette SaaS tenant on that date. Anything under "Open" is not known yet. The contexts,
no-browser login and virtual cluster work below was built and tested against fakes only.

## Goal

One browser login, then name a cluster and run plain `kubectl` against it. Every cluster
the user reaches is also a context in their kubeconfig, so it works in any terminal with
no plugin command. Fast for a user with one cluster and for an admin with a thousand.
First target: a platform team replacing Tanzu's `kubectl vsphere login`.

## User experience

```
kubectl palette login --server https://palette.example.com --tenant acme   # browser opens once
kubectl palette use payments-prod              # this terminal now targets it
kubectl get pods                               # plain kubectl
kubectl palette use                            # no name: fuzzy picker over the local index
kubectl palette use payments-prod --admin      # admin kubeconfig, if the user holds the permission
kubectl palette exec payments-prod -- get pods # one-shot, no shell state (scripts, CI)
kubectl palette use --unset                    # this terminal goes back to the user's own kubeconfig
kubectl palette contexts [add | remove | prune] # clusters as contexts in ~/.kube/config
kubectl palette current | sync | logout
kubectl palette whoami [--tenant <entry>]      # which Palette user that entry is logged in as
```

- `use` sets `KUBECONFIG` for the current terminal to a single-cluster file under
  `~/.kube/palette/<project>/<cluster>.yaml`. Two terminals can target two clusters.
  `use` also records the cluster as a context (see "Contexts").
- A plugin cannot change its parent shell's environment. `use` therefore needs a shell
  hook (`eval "$(kubectl-palette shell-init zsh)"`). Without the hook, `use` opens a
  subshell. `exec` needs neither. The hook is a `kubectl` shell function defined with
  `function kubectl {`, because zsh expands an alias in the `kubectl() {` form. A
  `kubectl` alias set before the hook is removed, kept in `_kp_kubectl_alias`, and run for
  every other kubectl command. It runs in a subshell with the function removed, so an
  alias that itself calls kubectl (`kubectl --context x`, `AWS_PROFILE=p kubectl`) reaches
  the binary and does not recurse. An alias set after the hook hides it, and
  `use` then falls back to the subshell.
- Duplicate cluster names across projects resolve as `project/cluster`.
- With exactly one cluster in the index, `login` selects it.

## Contexts

Requested in review on 11/18/26. Before that, the design left the user's kubeconfig alone
and relied on `use` alone. A user who wants `kubectl --context x` in a second terminal, in a
script or in an IDE had no way to get it without running the plugin first. Now every OIDC
cluster a user reaches is also a context in their normal kubeconfig. The package is
`internal/kubectx`; the rules it enforces are in `docs/security.md`.

What is written. Per cluster, a cluster entry and a context with the same name. Per tenant
entry, one user whose only content is an exec block that runs `kubectl-palette token`,
with `--tenant <entry>` for a named entry. The context name is the cluster name, then
`project/cluster`, then `<tenant>/project/cluster`, then a numeric suffix, whichever is
free. It is chosen once per (tenant entry, cluster UID) and kept. A registry at
`<Home>/contexts.json`, shared by all tenant entries, lists what the plugin created.
Nothing that is not in the registry is ever changed or removed.

Where. `KUBECTL_PALETTE_CONTEXT_FILE` if set. Else, when `KUBECTL_PALETTE_KUBEDIR`
redirects the state, `<KubeDir>/contexts.yaml`, so test and live-check setups never touch
the real file. Else `~/.kube/config`. `DefaultPaths` resolves it once. A `Paths` built by
hand has no context file and the feature is off, which is what the tests rely on.
`KUBECTL_PALETTE_NO_CONTEXTS=1` turns the whole feature off.

When.

- One helper records a context for `use`, `exec`, the one-cluster login selection and
  `contexts add`. It is given the tenant entry, the index cluster and the OIDC file path.
  Admin mode never calls it and never reads an admin file for this. It has its own file.
- Fast path: if the registry already has (tenant entry, cluster UID) and the file was not
  fetched in this call, it does nothing. A warm `use` still writes no file.
- A failure to record is a warning on stderr. The command still succeeds.
- The first time a context is added it prints `added context <name> to <file>` on stderr.
- `login` fetches every cluster's OIDC file for a tenant of 25 clusters or fewer (eight at
  a time) and records them with one `UpsertAll`. A cluster with no OIDC is skipped and
  counted. A bigger tenant prints a hint: contexts are added as clusters are used, or with
  `contexts add --all`. `--no-contexts` skips this. Nothing here fails the login.
- `contexts add`, `remove`, `prune` and `list` work on the selected tenant entry, except
  `list` and `remove --all-tenants`, which cover every entry. `prune` rebuilds the index and
  removes the entry's records whose cluster is gone.
- `logout` removes the entry's contexts, `--keep-contexts` leaves them, `logout --all`
  removes every one for the current context file, also when no entry is saved. The legacy
  issuer-change wipe removes the entry's contexts too. A session that only expires leaves
  them.
- A login that creates a brand-new entry first removes any records and contexts left under
  that name, and says so in one line. `contexts remove --all --tenant X` and `contexts prune`
  also work for a tenant name that has records but no saved entry, and prune removes records
  whose entry now holds another login.
- Records carry the absolute path of the kubeconfig they were written to and apply only to
  that file, so changing `KUBECTL_PALETTE_CONTEXT_FILE` never lets old records claim entries
  in the new file.

How `use` pins a terminal (since 11/19/26). The first version pointed `KUBECONFIG` at the
cluster's own file, so in that terminal `kubectl config get-contexts` showed one context
and the recorded contexts were out of sight. Found on the first macOS run. Now `use`
records the context, then writes a terminal pin,
`<root Home>/terminals/<shell pid>-<16 hex>.yaml`, that sets `current-context`, and exports
`KUBECONFIG=<pin>:<context file>[:<other files the user listed>]`. Pins live under the
plugin home, not the kube directory, so no project name can collide with them. kubectl takes `current-context` from the first file that sets
it and writes a `current-context` change to the first file in the list, so:

- `get-contexts` lists every context, with `*` on the terminal's own.
- `kubectl config use-context` in the terminal rewrites its pin only. Other terminals and
  the shared file's `current-context` do not move. A pinned terminal cannot drift through
  another terminal's `use-context`.
- The shell hook passes the shell's PID in `KUBECTL_PALETTE_SHELL`. A later `use` reuses
  the pin at the head of `KUBECONFIG` only when its name starts with that PID. tmux panes
  and child shells inherit `KUBECONFIG` but have another PID, so each gets its own pin and
  none switches another. Without the variable (no hook, or a hook loaded from an older
  release) every `use` makes a new pin. Pins and cluster files are dropped from the list;
  other user files are kept after the context file.
- kubectl, `aws eks update-kubeconfig`, kind and similar tools write new entries to the
  first file in `KUBECONFIG`, the pin. A pin holding anything besides `current-context` is
  never rewritten: it may carry that tool's credentials, which the plugin must not write
  (security rule 1), and an entry in it named like the Palette context would override the
  Palette one, since the pin is first. `use` leaves it, starts a new pin, and names what
  stays behind. `use --unset` names it too.
- `current` reads the pin and maps the context back to tenant, project and cluster through
  the registry.
- A context deleted from the file by hand is added again on the next `use`. A context the
  user re-pointed at another cluster or user is left alone: the warm path checks that the
  context still points at the plugin's cluster entry and user, and otherwise records the
  cluster under a free name, so `use` never selects someone else's cluster.
- `logout` does not remove pins. Pins are never deleted automatically: kubectl skips a
  missing `KUBECONFIG` file silently, so deleting an open terminal's pin would move that
  terminal to the global `current-context` without a word. A pin is about 150 bytes.
- `--no-context`, contexts turned off, or a failure to record the context fall back to the
  cluster file, as before. `--admin` pins to an admin context (below).
- A change to the context entry itself (`kubectl config set-context --current
  --namespace x`) is written where the context lives, the shared file, and affects every
  terminal that uses that context. That is ordinary kubectl behavior.

`use --unset` prints `unset KUBECONFIG`, which the shell hook evals. With an admin context
file it prints `export KUBECONFIG=<context file>:<admin file>` instead.

### Admin contexts (12/2/26)

Some tenants have only admin kubeconfigs, so the contexts above never helped them, and
`use --admin` hid every other context in that terminal. Spec:
`specs/001-admin-contexts/spec.md`.

- `use <cluster> --admin` adds `<cluster>-admin` to `<root Home>/admin-contexts.yaml`, then
  pins the terminal: `KUBECONFIG=<pin>:<context file>:<admin file>`.
- The user entry is an exec credential that runs `kubectl-palette admin-credential`. It
  makes no blocking API call; a stale index starts a background sync. It returns the cached admin certificate only while the saved login,
  the cluster UID and the admin permission in the index all match. Otherwise it says which
  command to run.
- `shell-init` adds the admin file to `KUBECONFIG` of each new shell when the file exists.
  A user with no admin context keeps an unset `KUBECONFIG`.
- There is no registry. The exec args name the cluster, so an entry is the plugin's only
  while its args are exactly what it wrote. A renamed context is still tracked. The file is
  deleted with its last context.
- Cluster and user entries are named `palette-admin:<tenant>:<uid>`, so a merge with another
  kubeconfig cannot pair the admin user with another server. Normal contexts never take an
  admin context's name, because the context file is listed first.
- The cached admin file is found by UID, so a project rename does not lose it.
- `contexts list`, `remove` and `prune` cover admin contexts. `contexts add` does not: an
  admin kubeconfig is downloaded one at a time, on an explicit `--admin`.
- `logout` removes them, also with `--keep-contexts`. Their credential goes with the logout.
- `exec --admin` uses the cluster's own file and adds no context.
- Tested with the real kubectl against a TLS server that requires the client certificate.
  Not checked against a live cluster, k9s or Lens.

What a context depends on. Each call runs `kubectl-palette token`, so it needs the plugin
on PATH and a valid login session. With Palette as the identity provider a token lasts up to
60 minutes and renewing it needs Palette. Contexts remove the need to look clusters up in
Palette, not the need for Palette to issue tokens. A token is renewed at half its life (from
its `iat` claim), not in its last minute. If Palette cannot be reached then, the cached token
is still served and a later call tries again a minute later, so an outage leaves up to half
the token's life of working access. This early attempt never fails a call. It gives up
when Palette takes more than 10 seconds to accept the connection, tries at most once a minute
and does not wait for another process that is renewing. Once connected it waits for the reply
as long as any renewal does (30 seconds): Palette has spent the refresh token by then, and the
reply holds the next one. A rejected session surfaces only in the token's last minute. A token without `iat` is renewed 60 seconds
before it expires.
`token` reports the renewal time as the credential's `expirationTimestamp`, so a
long-running client that caches the credential (k9s, a dashboard) also comes back at half
life. A token served after a failed renewal is reported valid for one minute at most, so
such a client keeps retrying.

## Virtual clusters

The metadata listing marks a virtual cluster with the annotation `hostClusterUid`. The index
keeps `host_uid` and, when the host is in the same listing, `host` (its `project/cluster`).
The picker, its detail pane and the numbered list show `virtual on <host>`, or `virtual`
when the host is unknown. `use --host <cluster>` limits the picker and name resolution to
the virtual clusters that cluster hosts (`Index.HostedBy`). A host with no virtual clusters
is an error. `contexts add --all --host <cluster>` uses the same filter. `exec` has no
`--host`, and `current` stays path-based and reads no index.

## Tenants

One login covers one Palette tenant. Several tenants, on one server or on different ones,
stay logged in side by side. Each is a saved tenant entry with its own config, session,
index and cluster files.

```
kubectl palette login --server https://palette.example.com --tenant acme
kubectl palette login --server https://palette.example.com --tenant globex
kubectl palette tenants               # one line per entry: active marker, name, org, server, state
kubectl palette tenants --available   # also lists orgs on this account with no entry yet
kubectl palette tenant globex         # make globex the active entry (no name: show it)
kubectl palette use web --tenant acme # one command against another entry
kubectl palette logout --tenant acme  # one entry; --all for every entry
```

Layout. The entry `default` is the original flat layout and needs no migration:
`<Home>/config.json`, `session.json`, `index.json`, and cluster files at
`<KubeDir>/<project>/<cluster>.yaml`. A named entry lives in `<Home>/tenants/<name>/` and
`<KubeDir>/.tenants/<name>/<project>/<cluster>.yaml`. `<Home>/active` holds the active
entry name. Entry names are lowercase, match `^[a-z0-9][a-z0-9._-]{0,62}$`, cannot end in a dot, and cannot be
`default` for a named entry. `.tenants` is reserved like `.admin`, so no project can
collide with it.

Contexts are shared across entries in one kubeconfig, so two entries that hold a cluster
with the same name get different context names, and each context's user carries its own
`--tenant`.

Selection, for every command except `token`: `--tenant`, then `KUBECTL_PALETTE_TENANT`,
then `<Home>/active`, then `default` if its config exists, then the only entry if there is
exactly one. A name that matches no entry is an error that lists the saved ones. A stale
active marker is ignored.

`token` is different. With no flag it always means `default`, never the active entry, and
`token --tenant <name>` means exactly that entry. Cluster files written for a named entry
carry `args: [token, --tenant, <name>, --issuer-id, <id>]`. The id is the first 16 hex
characters of the SHA-256 of the entry's issuer with trailing slashes removed. `token`
refuses, and prints no token, when the id differs from the entry's saved issuer, and refuses
a named entry that gives no id. Plain `token` (files from v0.1.0) stays valid for the default
entry. A cluster file therefore never sends one tenant's token to a cluster in another
tenant, whatever is active when kubectl runs, and a tenant name reused for another Palette
cannot serve its token to the old clusters. A name typed with capitals is matched to the
lowercase entry; a new entry named from an org gets the lowercased org name.

### Who a tenant entry is logged in as (12/11/26)

`whoami [--tenant <entry>]` answers which account an entry's saved session belongs to. The
browser step finishes with whatever console session the browser already holds, so the
account is not always the one the user meant, and nothing else in the plugin names it.

It prints, from disk: the entry, the server, the `email` and `groups` claims of the saved
ID token (what a cluster's API server sees), the session's expiry, and the size and build
time of that entry's index, which is what completion and the picker read. Then, from one
`GET /v1/users/me`: name, email, org, tenant UID, whether tenant-scope permissions are
held, the number of projects with access and the number of roles assigned directly. The
disk part is printed even when Palette rejects the session, and the command then fails
with the login command to run. It never opens a browser and never prints a token.

A token Palette rejects is renewed once, as in every other command, and the call is
repeated. Renewal replaces the saved session, so `whoami` makes the call first and reads
the session from disk afterwards: the rows describe the session Palette answered.

### The index for a user with project access only (12/11/26)

`GET /v1/dashboard/spectroclusters/metadata` with no project scope is a tenant-wide
request. Palette answers 403 to a user who holds project-level access only (seen on SaaS,
12/11/26, at the end of a login). The index build then reads the user's projects from
`status.projectPermissions` in `GET /v1/users/me` and lists each project's clusters with
the same call and a `ProjectUid` header, 8 at a time. A project that answers 403 is left
out. Any other failure fails the build, so the index is never silently short. A cluster
returned twice appears once.

On 12/14/26 the project-scoped dashboard call answered HTTP 500 with code
`ResourceAccessDenied` for about 10 minutes after a user was added to a team, and for a
Resource role with `cluster.get` but no `cluster.list`. Palette uses 500 for permission
errors in other places too, so the client reads only the `code` of an error body and treats
`AccessDenied`, `ResourceAccessDenied` and `OperationForbidden` as forbidden whatever the
status. When the dashboard call is refused for a project, the build then lists that project
with `GET /v1/spectroclusters?limit=100`, following `listmeta.continue`, and leaves the
project out only if that is refused too. The tenant-wide path has no such fallback.

Verified 12/14/26: for a user whose only access is a Resource Role, the project-scoped call
succeeds and returns only the clusters that match the user's resource filter, so it can
return zero items. `sync` and `login` then print what Palette answered and what to check
(`listed_by_project` in the index records how the listing was made).

The index records the projects left out (`skipped_projects`). While there are any, a
cluster missing from the index is not known to be gone, so `contexts prune` removes
nothing of that entry for being absent and says how many projects could not be listed.

Not verified: that the project-scoped call succeeds for such a user, and that
`POST /v1/dashboard/projects` gives them project names. Both are seen with a tenant admin
only. When the projects call fails, clusters show the project UID as the project name.

### Resolving a server and tenant

`login --server <url> [--tenant <org | tenant UID>]` needs no OIDC file and no client
secret. Checked live against SaaS on 11/18/26:

- The issuer is `<scheme>://<rootDomain>/v1/oidc/tenant/<tenantUid>` and the OIDC client
  id is the tenant UID (24 lowercase hex). The client secret is optional.
- `GET <base>/v1/auth/org` needs no auth. `orgName` is `root` on the shared root host and
  the org name on `https://<org>.<rootDomain>`. An unknown org host answers 404
  `TenantNotFound`.
- The tenant UID is not a field of that reply. It is the `tenant` value inside the base64
  `state` parameter of the SSO `redirectUri` entries (accepted only if it is 24 lowercase
  hex). Some tenants publish no usable entry. Then the user passes the UID or an OIDC
  file with `--from-kubeconfig`.
- `<base>/v1/oidc/tenant/<uid>/.well-known/jwks.json` is 200 for a real UID and 404
  otherwise. The discovery document's `issuer` is canonical (on SaaS always the root host).
- With a session, `GET /v1/users/me` gives `status.tenant.orgName` and `tenantUid`, and
  `GET /v1/auth/orgs` lists the orgs the account belongs to.

Steps: normalize the server to scheme and host (https required, loopback excepted), find
the org host, read the UID, confirm it with JWKS, read the issuer from discovery, and
require the issuer host to be the server host, the root domain or a subdomain of it. The
API URL is the issuer's scheme and host unless `--api-url` is given. The entry name is
`--name`, else the org name, else the `orgName` from `/v1/users/me`. An entry that holds a
different issuer is never overwritten: the user passes `--name`. Self-hosted and dedicated
installs are assumed to use `<tenant>.<domain>` hosts the same way. That is not verified.

The root domain is the `rootDomain` the server reports when that is the server host, a
parent of it, or a sibling under its parent. On SaaS `--server https://api.spectrocloud.com`
reports `console.spectrocloud.com`, so orgs resolve on `<org>.console.spectrocloud.com`
(checked 11/30/26). A tenant whose only SSO is its own IdP (`TenantSso`, for example Okta)
publishes the org name in `state`, not the UID. `/v1/oidc/tenant/<name>/.well-known/
openid-configuration` answers 200 for any string, but the JWKS is 404, so a name cannot
stand in for the UID. For those tenants `login` looks the UID up itself, then runs the
normal browser login, where the tenant's own SSO and "Use your password" both work:

1. Each saved entry on the same installation tries `POST /v1/auth/org/<org>/switch` (the
   console's tenant switcher), then reads `tenantUid` from `/v1/users/me`. Not yet
   verified live.
2. At a terminal, it asks for an email and password and calls `POST /v1/auth/authenticate`
   with the org (the console's "Use your password" form), then `/v1/users/me`. MFA
   accounts are not supported on this path.
3. Otherwise it fails and asks for `--tenant <UID>` from the platform team.

It prints the UID with the `--tenant <UID>` form to use next time. A user whose only
identity is the tenant's own IdP still needs the UID handed to them. The fix belongs in
Palette: see `docs/feature-request-tenant-uid.md`.

The older forms (`--from-kubeconfig`, `--issuer` with `--client-id`, `--bootstrap-json`,
`--import-kubelogin-cache`) still work. They configure the entry named by `--name`
(default `default`) and wipe that one entry if its issuer changes.

`--ca-file <pem>` saves an absolute path in the entry's config. Every request for that
entry trusts the file in addition to the system roots. There is no insecure flag.

## Measured (11/18/26)

- Palette is an OIDC provider per tenant: issuer
  `https://<console>/v1/oidc/tenant/<tenantUid>`, with `auth`, `token`, `userinfo` and
  JWKS endpoints. The discovery document advertises no device-code endpoint and no PKCE
  methods.
- Seven OIDC clusters in one tenant all carried the same issuer, the same client ID (the
  tenant UID) and the same client secret. One login token is valid on every
  Palette-IdP cluster in the tenant.
- The auth endpoint accepted `http://localhost:<port>` redirects on ports 8000, 18000
  and 9999, and accepted extra scopes `groups` and `offline_access` without an error at
  the redirect step. Whether those scopes change the token is open.
- `GET /v1/dashboard/spectroclusters/metadata` returns every cluster in one unpaginated
  call (131 items, 1.3 s, about 800 bytes each; it ignores `limit`). Each item has name,
  uid, `projectUid` and a `permissions` annotation that lists
  `cluster.adminKubeconfigDownload` when the caller holds it. Deleted clusters are
  included and must be filtered out.
- `POST /v1/dashboard/spectroclusters/search` caps at 50 per page (100 returns 422) and
  takes 1 to 2 s per page.
- `GET /v1/spectroclusters/{uid}/assets/kubeconfigclient` (the OIDC kubeconfig) took 1.2
  to 4.3 s and returns 404 on clusters without OIDC. Its user entry is an exec block for
  `kubectl oidc-login get-token`, with no certificate or token in the file.
- `GET /v1/spectroclusters/{uid}/assets/adminKubeconfig` returns a static client
  certificate.

## Speed budget

| Step | Palette API calls | Target |
|---|---|---|
| `login` | 1 (metadata index, or 2 plus one per project for a user with project access only) after the browser, plus up to 25 kubeconfig fetches for contexts | under 3 s for the index; the contexts take longer, 8 at a time |
| `use <cluster>`, first time | 1 (kubeconfig fetch), then cached | under 5 s |
| `use <cluster>`, cached | 0, one registry read, no file written | under 100 ms |
| `whoami` | 1 (`/v1/users/me`) | under 2 s |
| completion, picker | 0, local index only | under 50 ms completion, under 100 ms to first paint |
| `kubectl` after `use` | 0, cached OIDC token | no added latency |

Rules that follow from the table:

- Do not fetch kubeconfigs in bulk, with two exceptions the user can see and switch off:
  `login` for a tenant of 25 clusters or fewer, and `contexts add --all`. Both download
  eight at a time. Otherwise it is one fetch, on first use of a cluster.
- The index refreshes in the background when stale and never blocks a command. A name
  missing from the index triggers one synchronous refresh and one retry.
- One exception to the one-blocking-call rule: `use <unknown-name>` and `exec <unknown-name>`
  do a synchronous index refresh (two concurrent API calls) and then, on first use, the
  kubeconfig fetch. That is two blocking steps. It stays because the alternative is
  "no such cluster" for a cluster created a minute ago, and the user would have to run
  `sync` by hand and retry. It happens only on a miss, once per new name, and only when the
  index was not just rebuilt. A name already in the index never takes this path.
- A cached kubeconfig is refetched only after a TLS or connection failure against it.

## Completion and picker

- kubectl (1.26 and newer) completes a plugin's arguments by running an executable named
  `kubectl_complete-palette` found on PATH. It receives the words typed after the plugin
  name and prints candidates one per line, then a cobra directive line (`:4`, no file
  completion). The binary answers as that completer when started under that name, so a
  symlink is enough. `kubectl palette completion install` creates it next to the binary
  (or in `--dir`). `shell-init` prints a one-line hint on stderr when the link is missing.
- Windows (12/11/26). kubectl builds a plugin's completion command from its file name, and
  on Windows that is `kubectl-palette.exe`: it registers `palette.exe`, offers that for
  `kubectl pal<TAB>`, and answers `kubectl __complete palette use ""` with "unable to find
  a command" (seen with a user's kubectl). `completion powershell` prints a script that
  loads kubectl's completion, then registers a completer for `kubectl` that sends the
  words after `palette` to `kubectl-palette __complete_env` and offers `palette.exe` as
  `palette`. It needs no completer file, so an upgrade cannot leave a stale copy.
  The words travel in `KUBECTL_PALETTE_COMP_WORDS` (a unit separator, then the words
  joined by it), not as arguments: Windows PowerShell and the legacy argument mode of
  PowerShell 7 drop an empty argument, and the word being completed is often empty. Only
  the words up to the cursor are sent. A candidate with a character outside
  `[A-Za-z0-9_./:=@%+,-]` is inserted single-quoted, because cluster names come from the
  server and unquoted text on a command line runs. A first version, with arguments and the
  completer file, was checked by a user in Windows PowerShell 5.1. This form is run in
  PowerShell 7.7 on Linux only. No automated test runs PowerShell.
- PowerShell hook (12/11/26). Without a hook, `use` on Windows starts `%COMSPEC%`, so a
  PowerShell user lands in `cmd.exe` (reported by a user). A PowerShell function named
  `kubectl` is not an option: PowerShell removes `--` from a function's arguments and
  splits `a,b` in two, so `kubectl exec pod -- ls` and `-l a=b,c` would break (run in
  PowerShell 7.7). `shell-init powershell` therefore leaves kubectl alone. It sets
  `KUBECTL_PALETTE_SHELL` to the session's PID and `KUBECTL_PALETTE_ENV_FILE` to
  `<root Home>/terminals/<pid>.env`, and wraps `prompt`. On a terminal with that variable
  set, `use` writes `KUBECONFIG=<value>` (or `unset` for `--unset`) to the file, replaced
  whole, and starts no subshell. The next prompt applies the line and removes the file.
  `--print-env` and a piped stdout still print the export line. Limits: the change lands at
  the next prompt, so a second command on the same line sees the old cluster; a child shell
  that inherits the variables and loads no hook writes to its parent's file. The script
  ends with the completion script, so one profile line gives both. Run in PowerShell 7.7 on
  Linux: prompt apply and unset, loading twice, completion of subcommands. Not run on
  Windows.
- Candidates come from the index file only. A name used in two projects is offered as
  `project/cluster`. Subcommand names and flags are completed too, but nothing after `--`.
  Cluster names come from the selected tenant's index. `--tenant` and `tenant <TAB>`
  complete saved entry names.
  A missing index gives no candidates and no error.
- `use` with no name on a TTY opens the fuzzy picker over `project/cluster`, with `admin`
  and `no-oidc` shown as words after the name, so typing them filters. Palette's metadata
  call does not say whether a cluster has OIDC, so the index learns it: a kubeconfig fetch
  that returns 404 sets `no_oidc` on that entry, a later successful fetch clears it, and a
  rebuild carries it over by cluster uid. `--no-fuzzy`, a missing terminal or Windows fall
  back to the numbered list.
- The picker is written against `golang.org/x/term`. go-fuzzyfinder (tcell) was tried first
  and its package init added about 26 ms to every process start, which would land on every
  `kubectl` call through the `token` exec credential.

## Auth

- Default is always OIDC. The plugin runs the authorization-code flow itself (listener on
  `localhost:8000`) and acts as the kubeconfig exec credential plugin
  (`kubectl-palette token`), so kubelogin is not a separate install.
- Admin kubeconfig is opt-in per command (`--admin`), offered only when the index shows
  `cluster.adminKubeconfigDownload` for that cluster, stored in a separate mode-600 file,
  and removed by `logout`. `current` shows when a terminal is in admin mode.
- A cluster without OIDC is listed and marked. `use` on it explains why and points at
  `--admin` when the user holds the permission.
- Group claims are required: platform teams bind RBAC to groups in the cluster profile.
- Headless hosts: `login` skips the browser with `--no-browser`, in an ssh session, or on
  Linux with no display (`oidc.Headless`). When stdin is a terminal it also reads a pasted
  redirect address, so the URL can be opened on any machine. A headless login prints a hint
  for the other route, `ssh -L 8000:localhost:8000 <this host>` (8000 is the first default
  port; the URL's `redirect_uri` shows the port in use). A device-code flow would replace
  both.

## Login test results (11/18/26)

Run with `hack/kubelogin-probe.py` and `hack/token-followup.py` against a SaaS tenant,
using kubelogin v1.36.4 and one browser login.

- The login returns an ID token (60 minute lifetime) and a refresh token (4 hours).
- The ID token carries `groups`, populated with the user's Palette teams, with only the
  `openid profile email` scopes requested. No `groups` scope is needed.
- One ID token authenticated to 7 of 8 OIDC clusters in the tenant (4 direct, 3 through
  the Spectro proxy). Each cluster's SelfSubjectReview returned the user's email as the
  username and the Palette teams as groups. The eighth failed on a TLS hostname mismatch
  at its proxy endpoint before any auth took place.
- Silent refresh works: `--force-refresh` returned a new ID token in 0.6 s with no
  browser, and a new refresh token with a fresh 4 hour expiry. The session slides for
  as long as it is used at least once every 4 hours.
- A kubelogin call with a valid cached token takes 6 ms.
- The Palette API rejects the ID token (401, raw and Bearer).
- The Palette API accepts the refresh token as a raw `Authorization` header. With it,
  `/v1/users/me`, the cluster metadata index (2.1 s) and `kubeconfigclient` (0.8 s) all
  returned 200. One browser login therefore covers the cluster index, kubeconfig
  fetches and cluster access, with no API key.
- The refresh token is a Palette-signed JWT with the same session claim as the ID token.
  Using it as an API session works today but is undocumented. See "Gaps a product version would close".
- A hand-rolled authorization-code exchange (`hack/oidc-probe.py`) was rejected with
  "session not found" for a freshly issued code. kubelogin's exchange succeeds. The only
  visible difference in the auth request is kubelogin's `access_type=offline`. Cause not
  confirmed; the plugin uses the same Go oauth2 library as kubelogin.

## Gaps a product version would close

1. Bless an API path for OIDC logins: either accept the ID token on the Palette API or
   document the refresh token as a session token. The prototype depends on behavior that
   is not documented.
2. Add a device-code flow for headless hosts.
3. Confirm the metadata index stays a single fast call at 1,000 or more clusters, or
   add a lightweight name and uid listing.
4. Ship the plugin with Palette (served from the console, as Tanzu serves its plugin).

## Open

1. Does the metadata call stay a single fast call at 1,000 clusters? Seen at 131 only.
   The login contexts limit (25) is a guess at what stays fast, not a measurement.
2. Self-hosted Palette and VerteX: the `<tenant>.<domain>` host scheme is assumed, not
   verified. Private CAs are handled by `--ca-file`; there is no `--insecure`.
3. Clusters on a customer's own IdP instead of Palette as IdP: cluster access works
   through that IdP, but the API session above does not exist, so the index needs an
   API key.
4. Whether Palette caps a session's total length however often it is renewed, and the
   refresh-token behavior with tenant SSO or MFA enforced. After 4 hours idle the issuer
   rejects the refresh token (seen 11/20/26 on a session idle 44 hours); `token`, `use` and
   `sync` then run the browser login again when someone is at a terminal.
5. Contexts and the no-browser paths were tested against fakes only. Not verified: macOS,
   Windows, zsh (the hook is tested under bash), self-hosted and dedicated installs,
   virtual clusters with OIDC, and the real browser login through `--server`.
6. A cluster that is deleted in Palette keeps its context until `contexts prune` or
   `logout`. There is no background prune.

## Prior art

- `kubectl vsphere login`: SSO to a JWT, contexts written into `~/.kube/config`, 10 hour
  expiry.
- kubeswitch: per-terminal `KUBECONFIG` switching over large fleets with a search index.
  It has no Palette store. Its shell-hook and index ideas are reused here.

## Packaging

Single Go binary `kubectl-palette`. goreleaser (`.goreleaser.yaml`) builds linux, darwin and
windows on amd64 and arm64, stamps `main.version` through ldflags, and writes tar.gz
archives (zip on Windows) that include `LICENSE`, plus `checksums.txt`.

The krew manifest is `deploy/krew/palette.yaml`, a template. `hack/krew-manifest.sh
<version> <base-url>` fills the version, URIs and sha256 values from `dist/checksums.txt`,
so the manifest is never edited by hand. Windows entries use `bin: kubectl-palette.exe`.
Each release carries a generated `palette.yaml`, so krew installs it with
`--manifest-url` until it is submitted to the public krew-index.

`.github/workflows/release.yml` runs goreleaser on a `v*` tag and attaches the generated
krew manifest to the release (see the README).

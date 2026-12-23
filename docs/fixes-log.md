# Fixes Log

> The **quick-fix lane**. Append-only. Newest at the bottom.

For changes too small to deserve a spec: a typo, a one-line bug, a wrong copy
string, a missing null check. Fix it, prove it, log it here in one line.

**Format** — one line, no essays:

```
- YYYY-MM-DD — What was wrong; what you changed. (#issue-or-PR)
```

Anything that needs more than one line of explanation is not a quick fix. Run it
through Spec Kit instead (`/speckit-specify`).

Why this exists: without a log, ad-hoc fixes are invisible. A recurring entry here
is a signal that something needs a real design change rather than a fifth patch.

---

<!-- Append below. Do not edit or reorder existing entries. -->

- 2026-11-18 — kubectl-palette initialized from ai-project-template.
- 2026-11-20 — an expired session failed every kubectl call with a bare "run: kubectl palette login"; token, use and sync now say the session expired and open the browser login when stderr is a terminal (KUBECTL_PALETTE_NO_AUTO_LOGIN=1 turns it off).
- 2026-11-30 — subcommand --help printed -flag (Go default) and exited 2; print --flag, hide undocumented flags, exit 0, and say in login --help where a login without --server goes.
- 2026-11-30 — login --server https://api.spectrocloud.com --tenant <org> looked up <org>.api.spectrocloud.com; accept the root domain the server reports when it is a sibling (console.spectrocloud.com).
- 2026-12-01 — PR #20 review: the hidden-UID retry verified on the API host, not the org host; the saved-session lookup dropped that entry's CA; the password login followed redirects. ResolveHidden finishes on the org host, the lookup uses the entry's client, Authenticate refuses redirects.
- 2026-12-01 — krew upgrade skipped --manifest-url installs; releases now publish to craig-ai-tooling/krew-index and the README installs from it.
- 2026-12-11 — login and sync failed with HTTP 403 on the cluster listing for a user with project-level access only; the index is now built project by project with a ProjectUid header when the tenant-wide listing is refused.
- 2026-12-14 — sync and login with 0 clusters said nothing about why, and use on an empty index gave a bare "no such cluster"; they now say what Palette answered (tenant-wide or project by project) and what to check, and use names the empty index and `kubectl palette sync`.
- 2026-12-14 — a resource-role user got HTTP 500 ResourceAccessDenied from the project dashboard listing and the index build failed; permission codes in an error body now count as forbidden, and a refused project is listed with GET /v1/spectroclusters before it is skipped.
- 2026-12-15 — PR #28 review: a repeated page token in the plain project listing ended it as complete, so prune could drop contexts of unread clusters; a repeated token is now an error. The empty-index hint now names `--tenant <entry>`, so it syncs the entry that was used.
- 2026-12-23 — review of #29 to #36: an early renewal gave up after 10 seconds although Palette had already spent the refresh token, so a slow reply ended the login; the limit now covers connecting only.
- 2026-12-23 — `contexts add`, `login` and `exec` could give a context a name that an earlier `$KUBECONFIG` file under the cluster directory also defines, and kubectl then reached that file's cluster; those files count now unless `use` drops them.
- 2026-12-23 — a kubeconfig symlink whose target did not exist yet became a regular file; the target is created instead. A name that fits two clusters, one as shown and one as Palette has it, is refused. Redirects must be https. Every OIDC user of a downloaded kubeconfig must name the login's issuer. On Windows a login port that another program holds alone counts as in use.

# Feature request: publish the tenant UID for a tenant name

**From:** Craig Smith (SE) · **Date:** 11/30/26 · **Area:** Palette auth / OIDC provider

## Summary

Return `tenantUid` in the public `GET /v1/auth/org` reply. A CLI that logs users in through
Palette's OIDC provider needs the tenant UID before the login starts. Users only know their
org name, and Palette gives them no way to turn one into the other.

## Context

kubectl-palette is a kubectl plugin prototype. A user runs
`kubectl palette login --server <url> --tenant <org>`, signs in once in a browser through
Palette's OIDC provider, and then runs plain kubectl against any cluster in the tenant. The
first target user is a platform team replacing Tanzu's `kubectl vsphere login`.

Palette's OIDC provider is per tenant:

- Issuer: `https://console.spectrocloud.com/v1/oidc/tenant/<tenantUid>`
- Client id: the tenant UID

The login cannot start without the UID.

## Problem

Users know the org name (the `<org>` in `<org>.console.spectrocloud.com`). They do not know
the UID, and cannot find it:

- The UI does not show it. Checked on a customer tenant's `/admin/overview`.
- The only sources today are an OIDC kubeconfig downloaded from a cluster, or an
  authenticated `GET /v1/users/me`. Both need a session or a cluster first, which is the
  step the CLI is trying to replace.

## Evidence (SaaS, checked 11/30/26)

| Call | Result |
|---|---|
| `GET <org>.console.spectrocloud.com/v1/auth/org` | 200, public. Returns `orgName`, `authType`, `redirectUrl`, `rootDomain`. No UID. |
| Same, tenant with system SSO only | UID is recoverable from the base64 `state` of `ssoLogins[].redirectUri` (`"tenant":"<uid>"`). |
| Same, tenant with its own IdP (`TenantSso`, e.g. Okta) | `state` carries the org name, not the UID. No UID anywhere. |
| `GET /v1/auth/sso/logins?org=<org>` | 403 `ExternalAuthProviderNotEnabled` for a `TenantSso` tenant. |
| `GET /v1/oidc/tenant/<org name>/auth` | 401. The org name cannot stand in for the UID. |
| `GET /v1/oidc/tenant/<any string>/.well-known/openid-configuration` | 200 for any string, so it proves nothing. |
| `GET /v1/oidc/tenant/<org name>/.well-known/jwks.json` | 404. |
| `GET /v1/oidc/logins/<token>` | Public. Embeds the tenant UID in `systemLogins[].redirectUri` `state`. |

The UID is therefore already public for many tenants. Tenants on their own IdP, the ones
most likely to be enterprise customers, are the ones where it is hidden.

## Request

**Primary.** Add `tenantUid` to the `GET /v1/auth/org` reply when it is called on an org
host (`<org>.console.spectrocloud.com`) or on the root host with `?orgName=<org>`.

**Alternatives,** any one of which unblocks the CLI:

1. Accept the org name in `/v1/oidc/tenant/<org>/...` (auth, token, discovery, JWKS). The
   issued tokens keep the UID-based issuer, so cluster OIDC config does not change.
2. Show the tenant UID in the UI (Tenant Settings or the user menu) with a copy button.
   This helps, but still makes every user hunt for a 24-character ID.

## Related: document the host model

`https://api.spectrocloud.com/v1/auth/org` reports `rootDomain: console.spectrocloud.com`.
That is a sibling of `api`. Orgs live on `<org>.console.spectrocloud.com`,
and the API answers on `api.spectrocloud.com`. A client given `api.spectrocloud.com` that
builds `<org>.<server host>` gets `<org>.api.spectrocloud.com`, which does not resolve.
Please document which hosts serve orgs, the API and the OIDC issuer, for SaaS and for
self-hosted and dedicated installs. The self-hosted behavior is not verified.

## Workaround shipping in the plugin

When a tenant does not publish its UID, the plugin will:

1. Reuse an existing session in another tenant: `POST /v1/auth/org/<org>/switch` (the call
   the console's tenant switcher uses), then `GET /v1/users/me` for `tenantUid`. Not yet
   verified live.
2. Otherwise prompt for email and password in the terminal: `POST /v1/auth/authenticate`
   with `org`, then `GET /v1/users/me`. The token is discarded after the UID is read.
3. Otherwise fail and ask for the UID from the platform team.

Neither path helps a user whose only identity is the tenant's own IdP. That user has no
other session and no Palette password. They are the main target user, so the workaround does
not close the gap. Prompting for passwords in a CLI is also a pattern we would rather drop.

## Impact

- `kubectl palette login --server https://api.spectrocloud.com --tenant <org>` works for
  every tenant, with SSO or password, in one browser login.
- No kubeconfig download and no UI hunt during onboarding.
- Any other client of the Palette OIDC provider (IDE plugins, CI, internal tools) gets the
  same name-to-UID lookup.

## Acceptance criteria

- `GET https://<org>.console.spectrocloud.com/v1/auth/org` returns `tenantUid` for every
  existing org, including `TenantSso` orgs.
- `GET https://console.spectrocloud.com/v1/auth/org?orgName=<org>` returns the same value.
- The value equals the UID in that tenant's OIDC issuer, and
  `/v1/oidc/tenant/<tenantUid>/.well-known/jwks.json` answers 200.
- An unknown org still answers 404 `TenantNotFound`.

## Security

- The UID is an identifier. It grants nothing on its own. Every OIDC login still requires the tenant's
  IdP or a Palette password, plus whatever MFA the tenant enforces.
- It is already public for system-SSO tenants (`/v1/auth/org`) and in every OIDC login
  session reply (`/v1/oidc/logins/<token>`).
- Org names are already enumerable: `/v1/auth/org` answers 200 for a real org host and 404
  otherwise. Adding the UID does not widen that.

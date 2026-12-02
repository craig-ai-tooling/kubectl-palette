# Feature Specification: Admin contexts

**Feature Branch**: `feat/admin-contexts`

**Created**: 2026-12-02

**Status**: Implemented, not checked against a live cluster

**Input**: User description: "customers like Loves only have admin kubeconfigs today. I really want to make sure that keeps the context alive. I want option two." Option two: admin clusters become contexts in a separate admin-only file that every shell with the hook lists.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Reach an admin cluster from any terminal (Priority: P1)

An admin runs `use store-0589 --admin` once. From then on any terminal, and k9s or an IDE started from one, can name that cluster.

**Why this priority**: tenants with only admin kubeconfigs get nothing from contexts today.

**Independent Test**: use a cluster as admin, then run kubectl with `--context` in a fresh process.

**Acceptance Scenarios**:

1. **Given** the admin permission, **When** the user runs `use X --admin`, **Then** a context `X-admin` exists and works with `kubectl --context`.
2. **Given** an admin context, **When** the index shows the permission is gone, **Then** the context refuses and the cached admin kubeconfig is deleted.

### User Story 2 - Other contexts stay visible (Priority: P1)

**Why this priority**: this is the problem the user reported.

**Independent Test**: list contexts after `use X --admin`.

**Acceptance Scenarios**:

1. **Given** contexts from another tenant, **When** the user runs `use X --admin`, **Then** they are all listed and `X-admin` is current in that terminal only.

### User Story 3 - Admin access can be taken away (Priority: P2)

**Why this priority**: admin access that outlives a logout is a security failure.

**Independent Test**: log out, then check the context and the cached file.

**Acceptance Scenarios**:

1. **Given** an admin context, **When** the user logs out, or removes or prunes it, **Then** the context and its cached admin kubeconfig are gone.

### Edge Cases

- A name already used in the user's own kubeconfig: the admin context takes `project/X-admin`, then `tenant/project/X-admin`.
- A cluster rebuilt under the same name: the old context refuses.
- The tenant entry now holds another Palette login: the context refuses.
- An admin kubeconfig with neither certificate nor token: a warning, and the terminal uses the cluster's own file as before.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `use --admin` MUST add an admin context, named with the suffix `-admin`.
- **FR-002**: No certificate, key or token may be written to the admin context file or to the user's kubeconfig.
- **FR-003**: Every use MUST check the saved login, the cluster UID and the admin permission before a credential is handed out.
- **FR-004**: Using an admin context MUST make no blocking Palette API call and MUST NOT download a kubeconfig. A stale index may start a background sync.
- **FR-005**: The user's own kubeconfig MUST NOT be changed by admin mode. If it does not exist, an empty one is created, so kubectl does not save into the admin file.
- **FR-006**: `logout` MUST remove admin contexts, also with `--keep-contexts`.
- **FR-009**: A normal context MUST NOT take the name of an admin context.
- **FR-007**: A user with no admin context MUST see no change to `KUBECONFIG`.
- **FR-008**: `--no-context` and `KUBECTL_PALETTE_NO_CONTEXTS=1` MUST turn this off.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: After one admin use, the cluster is reachable from a new terminal with no plugin command.
- **SC-002**: After `use --admin`, every context listed before is still listed.
- **SC-003**: After logout, no admin context works.

## Assumptions

- The permission check reads the local index, as `use --admin` already does. A revoked permission takes effect at the next sync. The certificate itself stays valid on the cluster.
- Out of scope: adding admin contexts in bulk. The constitution bars bulk kubeconfig downloads (VII).
- Out of scope: apps not started from a shell with the hook. They can be pointed at the admin context file.
- A shell that was open before the first admin context existed lists it after the hook is loaded again.

# Feature Specification: whoami

**Feature Branch**: `feat/whoami`

**Created**: 2026-12-11

**Status**: Implemented, checked against one expired saved login. Not checked against a live session.

**Input**: User description: "I think we need a 'Who am I?' command here because I'm seeing I'm logged in as a very limited user, and I'm seeing all the clusters that my full admin user can see in Palette. When I tab-complete on `use`."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - See which account a login belongs to (Priority: P1)

A user runs `kubectl palette whoami` and reads which Palette user, org and tenant the saved session is for, and how much access that user holds.

**Why this priority**: the browser step finishes with the console session the browser already holds. The user reported a session that was not the account they expected, and the plugin had no way to show it.

**Independent Test**: log in, run `whoami`, compare with the account shown in the Palette console.

**Acceptance Scenarios**:

1. **Given** a saved session, **When** the user runs `whoami`, **Then** it prints the user's name and email, the org, the tenant UID, whether tenant-scope permissions are held, and the number of projects with access.
2. **Given** several tenant entries, **When** the user runs `whoami --tenant X`, **Then** every line is about entry X, and the entry name is printed.

### User Story 2 - See what the clusters and completion see (Priority: P1)

**Why this priority**: the reported symptom was a completion list that did not match the account. The list comes from the entry's local index, and cluster access comes from the ID token.

**Independent Test**: run `whoami` and compare the index line with `use <TAB>`, and the groups with a cluster's role bindings.

**Acceptance Scenarios**:

1. **Given** a saved session, **When** the user runs `whoami`, **Then** it prints the email and groups the clusters receive, the number of clusters in the entry's index and when the index was built.

### User Story 3 - A dead session still says whose it was (Priority: P2)

**Why this priority**: an expired session is when the user is least sure which account an entry holds.

**Independent Test**: let a session expire, run `whoami`.

**Acceptance Scenarios**:

1. **Given** a session Palette rejects, **When** the user runs `whoami`, **Then** the lines read from disk are printed, the command fails, and the error names the login command.
2. **Given** no saved session, **When** the user runs `whoami`, **Then** nothing is printed to stdout and the error names the login command.

### Edge Cases

- A refresh token that is not a JWT: the session line is left out.
- An ID token with no groups claim: groups read `none`.
- No index yet: the index line says so and names `sync`.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `whoami` MUST print the tenant entry, server, Palette user, org and tenant UID of the selected entry.
- **FR-002**: `whoami` MUST print the email and groups claims of the saved ID token.
- **FR-003**: `whoami` MUST print the index size and build time of the selected entry.
- **FR-004**: `whoami` MUST make at most one blocking Palette API call (constitution VII).
- **FR-005**: `whoami` MUST NOT print a token, open a browser or start a login.
- **FR-006**: `whoami` MUST select the entry as other commands do: `--tenant`, then `$KUBECTL_PALETTE_TENANT`, then the active entry.
- **FR-007**: With no session or a rejected one, `whoami` MUST fail and name the login command.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A user can tell which account an entry is logged in as with one command and no browser.
- **SC-002**: A user can tell whether the completion list belongs to the entry and login they expect.

## Assumptions

- The ID token is read without verifying its signature. It is the plugin's own saved file, and the result is only displayed.
- Out of scope: explaining why a limited user's index lists what it lists. NEEDS CLARIFICATION, to be measured with a project-scoped login: what the cluster metadata call returns for a user with no tenant-scope permissions. `docs/design.md` records it as not verified.
- Out of scope: machine-readable output.

# ADR 038 · Per-account access to registered MCP servers

## Decision

Server administration, invocation and interactive approval are independent.
An administrator can manage and probe registrations. Membership in a selected
account list is required to invoke that server, even for administrators.
A trusted registration skips interactive approval and still checks the caller.
Existing workflow node execution rules remain in place.

The administrator editor accepts access_mode of all or selected and numeric
allowed_user_ids. An empty selected list permits nobody. Omitting access_mode
in an old client update preserves the saved policy. New registrations default
to all. Changing to all removes explicit grants. Duplicate IDs are normalized.
Only active accounts can be added. Disabled or deleted accounts cannot use
selected grants. Remove an account from the list to revoke access permanently.

The chat menu and assistant editor use GET /api/v1/mcp/catalog, which returns
only the names and descriptions of available cached tools. Per-turn and worker
discovery reads current policy from the database. The tool adapter, approval
execution and workflow dispatcher check access before connecting. Permission
is evaluated for the original proposer, including when someone else approves.
A new grant list changes the registration revision. Revocation blocks subsequent
calls, including from an existing session. It cannot recall results or cancel
requests that have already reached the remote service.

Manual workflows use the initiating account. Cron and event runs use the saved
owner. Shared IM sessions do not represent an individual user, so cannot inherit
personal grants. Capture lookups on those channels also require a matching
conversation. The separate inbound MCP endpoint and personal tokens described
in ADR-036 retain their existing authorization.

## Deployment and rollback

Manager migrates mcp_servers.access_mode with default all for existing rows
and creates mcp_server_users with a composite key on server_id and user_id.
Policy edits and grant replacement are atomic. Repeated migrations preserve
existing grants. Upgrade every Manager before relying on account restrictions.
Older binaries ignore the new policy. Disable restricted registrations before
rolling back. The additive schema can remain in place.

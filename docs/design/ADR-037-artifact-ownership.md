# ADR 037 · Account ownership of generated artifacts

## Decision

The initiating account owns hosted pages, capture sessions and workflow runs.
Manual flows run as the caller. Scheduled and event runs use the stored flow
owner, including detached tool calls and agent nodes. Shared definitions stay
readable and manually runnable. Only the owner may change a definition that will
execute as that owner. Reports retain the existing schedule or one-off task owner.

Manager scopes interactive queries before pagination, totals and member counts.
The same identity applies to detail, raw downloads, task actions, operation
cards and share creation. Missing tool identity cannot read another account's
data. Reconciliation and delivery jobs still run internally. Explicit share
links and parser callbacks retain their separate token checks and lifetimes.

## Upgrade and rollback

Page sidecars gain an optional created_by field. A missing, unreadable or
unattributable record stays private, including legacy flat files and unowned
historical runs. No database backfill is needed. Set ONGRID_ARTIFACT_ADMIN_IDS
to a comma-separated list of numeric admin account IDs on every Manager and
restart to grant cross-account artifact management. The default is empty.
Being listed alone grants nothing to a non-admin. Admins may maintain legacy
flows with no owner. The grant does not confer another user's execution identity.

Roll out all Managers together. Older versions ignore the ownership policy,
including on rollback. Reverting preserves files and database rows but restores
the earlier visibility rules. Existing public links remain valid until expiry
or removal of their target.

# FGA Contract — Member Service

This document is the authoritative reference for all messages the member service sends to the fga-sync service, which writes and deletes [OpenFGA](https://openfga.dev/) relationship tuples to enforce access control.

The full OpenFGA type definitions (relations, schema) for all object types are defined in the [platform model](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/charts/lfx-platform/templates/openfga/model.yaml).

**Update this document in the same PR as any change to FGA message construction.**

---

## Object Types

- [B2B Org](#b2b-org)
- [Project Membership](#project-membership)
- [Org Workspace](#org-workspace) — no FGA messages; access inherited from parent `b2b_org`

---

## Message Format

All messages use the generic FGA message format on the following NATS subjects:

| Subject | Used for |
|---|---|
| `lfx.fga-sync.update_access` | Create and update operations |
| `lfx.fga-sync.delete_access` | Delete operations |
| `lfx.fga-sync.member_put` | Grant a user a relation on an object |
| `lfx.fga-sync.member_remove` | Revoke a user's relation on an object |

---

## Delivery Semantics

**All FGA publication from the member service is asynchronous.** No FGA flow uses NATS request/reply, and no flow waits for or inspects an fga-sync response. The publisher API has no synchronous selector, so a callsite cannot opt back into request/reply.

This matters for revocation. `Access` returning success means the local NATS client accepted the message onto the connection — it does **not** by itself mean the broker received it, and it never means OpenFGA has converged. Only the flushed paths below — the API key-contact deletion, the index-driven key-contact revokes (deactivation, supersede, CDC delete), the CDC genuine-delete purge, and the `cdc_repair` / per-item targeted reindex publishes — confirm broker receipt; every other path's success is client-side acceptance only. Between any successful publish and fga-sync applying the tuple change there is an asynchronous convergence window in which the old access is still live. Callers that need certainty must re-check against OpenFGA rather than infer it from a 2xx.

Waiting for a reply would not fix this and would actively mislead. Once the membership subjects are captured by a JetStream stream, a request on those subjects is answered by the broker acknowledging storage, not by fga-sync reporting completion — so a synchronous caller would receive a fast success that proves nothing about convergence.

**Revocations confirm delivery, not convergence.** The API key-contact deletion path flushes the NATS connection after publishing `member_remove`. Publishing alone only buffers the message locally, so a crash immediately afterwards could discard a revocation the API had already reported as done. The flush closes that window by confirming the server received the message. It still does not wait for fga-sync or for OpenFGA. A flush failure is reported as an error rather than as a successful deletion.

The CDC delete paths flush for the same reason: the key-contact delete before it clears the recorded grant address, and the genuine-delete `delete_access` purge for `b2b_org` / `project_membership`. A purge is the extreme case — the Salesforce record is gone, so neither the next CDC event nor `/admin/reindex` will re-emit it, and without the flush an unreachable broker drops it with no error to propagate at all. Unconfirmed delivery there is treated exactly like a publish failure: the error propagates and a recovery marker is written (see [Delete_access failure marker](./cdc-consumer.md#delete_access-failure-marker)).

Grants and upserts do not flush, nor does the email-change revoke on the deletion path's choke point, with one exception: the `cdc_repair` drain and per-item targeted reindex flush once after an item's publishes and treat a failed publish or flush as a retry, because a repair marker is deleted only on success. That confirms broker receipt, not OpenFGA convergence. The stale-indexed-pair revoke on delete does flush: it is published and confirmed delivered before its retry address in `key-contact-grants` can be cleared. These do not carry equal risk on publish failure: a failed grant/update is repairable via `POST /admin/reindex`, which re-publishes current state. A failed email-change removal is not, reindex only re-asserts the current grant, it never re-issues a `member_remove` for a superseded username, so a dangling grant from that path needs a targeted FGA sync or a manual re-send of the remove message (see `docs/cdc-consumer.md`'s `fga_revoke_failed_dangling_tuple` entry for the CDC case). Index-driven revokes are less exposed: when their publish fails or the sibling scan is inconclusive, the `key-contact-grants` entry is retained as the address for a later retry.

---

## B2B Org

**Source struct:** `internal/domain/model/b2b_org.go` — `B2BOrg`

**Synced on:** create, update, reparent, delete of a B2B org.

### Access Config

| Field | Value |
|---|---|
| `object_type` | `b2b_org` |
| `public` | `false` |

### Relations

| Relation | Value | Condition |
|---|---|---|
| `global_org_admin` | `"team:{globalOrgAdminTeamName}"` | On create only, when `globalOrgAdminTeamName` is non-empty |
| `parent` | `"b2b_org:{ParentUID}"` | When `ParentUID` changes; empty clears the tuple. Also cleared for an org with no parent when CDC finds a stale parent link, and on every `cdc_repair` / per-item targeted reindex of an org with no parent |
| `child` | `["b2b_org:{child_uid}", ...]` | Updated on old/new parent when `ParentUID` changes, and replaced from Salesforce on any org fga-sync still lists as the org's parent other than its current one (CDC Account upserts and `cdc_repair` / per-item targeted reindex; see [Stale parent links](./cdc-consumer.md#stale-parent-links)) |
| `writer` | LFID username string (one per accepted writer, e.g. `"alice"`) | When org settings are updated with a non-nil writers field |
| `auditor` | LFID username string (one per accepted auditor) | When org settings are updated with a non-nil auditors field |
| `auditor` | `["team:{lfStaffTeamName}#member", "team:{globalOrgAuditorsTeamName}#member"]` — one team reference per configured (non-empty, de-duplicated) name, staff first | On every full-sync publish — create, update, CDC upsert, settings PUT, per-principal settings mutations and `/admin/reindex`. Not on reparenting/child-list messages, and not on delete. Contractors excluded: the contractor team reference was withdrawn (LFXV2-3071 rollback), though already-written contractor tuples survive until revoked. See [lf-team-auditor-grants.md](./lf-team-auditor-grants.md) |

> `parent` and `child` relations are always excluded from `update_access` via `ExcludeRelations` and managed by separate reparenting messages.
>
> `writer` and `auditor` are excluded from `update_access` when the caller passes `nil` for that field (preserve existing tuples). When the caller passes an explicit slice (even empty), the full-sync runs and revokes any tuples not in the new list. Pending invites (entries without a resolved username) do not produce FGA tuples.
>
> Excluding `auditor` and writing the auditor team references in the same message is not a contradiction: fga-sync consults `ExcludeRelations` only in its delete branch. The exclusion suppresses reaping of the per-user auditor tuples the caller is not managing, while the team references are still written.

### Delete

On delete the service publishes `delete_access` to `lfx.fga-sync.delete_access`, carrying only `uid`:

```json
{ "object_type": "b2b_org", "operation": "delete_access", "data": { "uid": "0014100000Td9x0AAB" } }
```

There is no relation or exclusion field, so the message cannot be scoped to part of an object — which is precisely why it must only ever be sent for an object that is genuinely gone.

**Genuine deletions only.** The CDC consumer also routes records that are merely *absent* from its periodic query to a delete handler for index convergence. That path publishes no FGA message: an organization missing from the query may still exist, since a lapsed membership is enough to drop it, and purging it would revoke a live customer's administrators. The two cases use separate entry points (`handleAccountDelete` vs `handleAccountAbsent`) so the distinction is structural rather than a condition someone can forget. See [LFXV2-3034](https://linuxfoundation.atlassian.net/browse/LFXV2-3034).

**A purge does not leave zero tuples.** fga-sync preserves configured team-subject grants on the non-global `auditor` relation, and no service code path can reap them. They confer access to an object that no longer resolves, so they are inert, but any verification that asserts an empty tuple set for a deleted object will report a correct implementation as broken. Removing them requires a one-off script.

**A purge that is not confirmed delivered propagates and is durably recorded.** The CDC delete handlers return the publish error rather than swallowing it (`dispatchEntity` in `internal/service/cdc_consumer.go` logs it and moves on to the next ID, so the batch is unaffected), and they flush afterwards so that a broker that never received the purge is treated as a failure rather than as success. On either failure, the UID is written to the CDC repair KV bucket under a delete-specific reindex type (`ReindexTypeB2BOrgDeleteAccess` / `ReindexTypeProjectMembershipDeleteAccess`) so an operator can find it. This is deliberately not wired into `/admin/reindex`'s automated drain: that path re-fetches and re-upserts the *live* Salesforce record, which cannot repair a purge. Before manually replaying a marker, the operator must use Salesforce `queryAll` as the service integration user and require an explicit type-matched row with `IsDeleted=true` immediately before publishing; zero rows and all other inconclusive results fail closed. A later `UNDELETE` can leave a stale marker for a live object, so the same state check is repeated after the flush before marker removal. See [Delete_access failure marker](./cdc-consumer.md#delete_access-failure-marker).

**If that marker write also fails, the same event is retried in-process** before any later event is consumed — the only remaining route once a purge has been neither delivered nor recorded. This protects the channel's first event while the process remains alive; retries back off from 100 ms to 30 s, and cancellation exits without a cursor save. See [In-process authorization retry](./cdc-consumer.md#in-process-authorization-retry).

**A restored record rebuilds the access tuples the purge withdrew.** For `b2b_org`, the consumer republishes direct writers/auditors from `org-settings`, configured team references, the restored parent, and the org's authoritative child list. For `project_membership`, it republishes the structural `b2b_org`/`project` references and current key contacts from one batched Salesforce `Project_Role__c` read grouped by membership. `key-contact-grants` is refreshed by successful contact publishes but is not restoration truth because it can be incomplete for historical grants. Successful restore publishes are flushed before the replay cursor advances; batch-fetch, source, transient resolver/lookup, publish, current-grant recording, and flush failures retry the same event in-process. Structurally absent Salesforce associations and definitively unknown projects advance with an error log because retry cannot create missing source data. See [Grant restoration on UNDELETE](./cdc-consumer.md#grant-restoration-on-undelete).

---

## Project Membership

The member service issues two kinds of FGA messages for `project_membership`:

### 1. Membership references (`update_access`)

**Source struct:** `internal/domain/model/membership.go` — `ProjectMembership`

**Subject:** `lfx.fga-sync.update_access`

Sets the parent object references. `key_contact` is always excluded from this message — it is managed separately by the key-contact write path.

| Relation | Value | Condition |
|---|---|---|
| `b2b_org` | `"b2b_org:{B2BOrgUID}"` | When `B2BOrgUID` is non-empty |
| `project` | `"project:{ProjectUID}"` | When `ProjectUID` is non-empty |

> **`ExcludeRelations`**
> - `BuildProjectMembershipFGAMessage` (authoritative/default publish path): contains only `"key_contact"`. If `B2BOrgUID` or `ProjectUID` is empty, that relation is reconciled to empty (tuple cleared).
> - `BuildProjectMembershipFGAMessagePreserveMissingRefs` (transient resolver-failure path in CDC/backfill): contains `"key_contact"` and appends `"b2b_org"`/`"project"` when those refs are empty, so unresolved parents are preserved while the rest of the object still reconciles.

### 2. Key contact relation (`member_put` / `member_remove`)

**Source struct:** `internal/domain/model/key_contact.go` — `KeyContact`

Manages the `key_contact` relation on `project_membership` objects.

| Relation | Value | Condition |
|---|---|---|
| `key_contact` | Contact's LFID username | On create/update via `member_put`, only while the record's `Status` is not `Inactive`; on delete/username-change/deactivation via `member_remove`; on `invite_accepted` b2b_org event for matching contacts |

> **Status gate:** a record whose `Status` is `Inactive` (case-insensitive) never publishes `member_put`. On every upsert path (API create/update, CDC, backfill, `invite_accepted`) an Inactive record instead revokes its recorded grant via `member_remove`, so an Active-to-Inactive transition withdraws access. When `key-contact-grants` has no usable entry for the record (a grant made before the bucket existed, or a prior failed index write), the revoke targets the record's own resolved `{membership_uid, username}` pair directly instead of no-oping.
>
> **Sibling-aware revoke (the choke point):** the FGA tuple is keyed on `(membership, username)` while grants are per `Project_Role__c` record, so several records can back one tuple. Every key_contact `member_remove` therefore runs through a single choke point (`keyContactPairJustified` + `publishKeyContactRemove` in `internal/service/key_contact_grant.go`) before publishing. It fetches the membership's current key contacts from Salesforce and looks for a live sibling: a different record, non-Inactive, with a non-empty email, that still justifies the pair. Justification matches by email when the caller knows the pair's email (case-insensitive equality), and otherwise by resolving each sibling's email to an LFID via `UserReader.UsernameByEmail` and comparing to the pair's username (a definitive not-found skips that sibling; a transport failure makes the scan inconclusive; a reply that is not a well-formed LF username is settled by the sibling's own `key-contact-grants` entry, where the same `{membership_uid, username}` pair justifies, a different or missing entry skips the sibling, and a failed read makes the scan inconclusive). For an ordinary live grant that was never removed, a justifying sibling simply keeps the tuple as-is: only the calling record's own `key-contact-grants` entry is cleared, with no publish. Settling a `PendingRevoke` marker's superseded pair is not publish-free, though: the marker means a prior `member_remove` for that pair may already have reached the broker unconfirmed, so a justifying sibling instead gets a flushed, live-reverified `member_put` reasserting the pair (`settleJustifiedPendingRevokePair` / `settleJustifiedKeyContactPair`) before the pair's durable retry address transfers to that sibling (`pairDurablyOwned`) and the marker is cleared. If the sibling scan is inconclusive, the revoke is skipped entirely: a stale grant that a later pass can clean up is preferable to wrongly cutting off a live user. Listers backed by prefetched or in-memory data are coverage-aware: a membership their data does not cover is answered by a live Salesforce read where a reader is wired, and otherwise reads as inconclusive, never as certainly sibling-free. This guards every remove path: deactivation, deletion (API and CDC), supersede (a re-grant that moves a contact to a new pair), email change, and stale-indexed-pair cleanup. A CDC delete for a contact with no recorded grant publishes no remove at all (see the CDC delete path callout).
>
> Every reassert or compensating put this choke point (or marker settlement) publishes to repair a race is flushed; a failed publish or flush there is logged with `fga_remove_raced_possible_lost_grant=true`. The different-UID regrant race-repair specifically (a sibling grants the same pair between the choke point's scan and its remove) additionally re-verifies the repair against the live lister; if that verification read itself fails, it is logged with `fga_repair_unverified_possible_dangling_tuple=true`. Both cases leave the caller's retry address (the index entry or `PendingRevoke` marker) in place, the same as any other inconclusive or failed outcome from this choke point.

> **CDC upsert path:** the CDC consumer now resolves the LFID via `UserReader.UsernameByEmail` before publishing. `UsernameByEmail` distinguishes a definitive "no registered account" reply (`NotFound`) from a transport-level failure (timeout, no responders — a different error type): only a definitive miss is evidence the email is unregistered. On a definitive miss, the `username` remains empty and the new grant is skipped; additionally, if `key-contact-grants` still holds a grant recorded for this contact (e.g. the account was renamed or deregistered since that grant was made), it is revoked via `member_remove` and the index entry cleared. A transport-level failure instead just logs a warning and leaves any existing grant untouched — it is not evidence the email is unregistered, and revoking on it would create a dangling permission the moment auth-service is unavailable. A reply that is not a well-formed LF username (empty, padded, or holding a space or `@`; `ErrMalformedUsername`) is handled like a transport-level failure: no grant is made and any recorded grant is left untouched. Such a reply is still used to revoke: when the contact is deleted, deactivated, or moved to another account's email, a rejected value that OpenFGA could have accepted (the trimmed reply, unless it still holds a space) is revoked even with no `key-contact-grants` entry, because an earlier version may have granted it. The same resolve-then-revoke-on-definitive-miss behavior applies to the API create/update (email-unchanged) paths and the backfill runner's key-contact resolution.

> **CDC delete path:** a `Project_Role__c` DELETE event carries only the key contact's own SFID, and the Salesforce record is already gone when it is handled — neither the parent membership nor the granted username can be re-read. Both are recovered from the `key-contact-grants` KV bucket, which records every `member_put` this service publishes. The remove runs through the sibling-aware choke point: the record's email is unrecoverable, so justification runs by resolution alone. On a justified pair the entry is cleared without publishing; on an inconclusive scan or a failed publish the entry is retained as the only remaining address for a retry, and the handler returns `errKeyContactRevokeIncomplete`, which holds the CDC replay cursor so the event is redelivered and the revoke retried (the contact is gone, so nothing else would ever retry it); otherwise the `member_remove` targets `project_membership:{membership_uid}` with the recorded username, the connection is flushed, and the entry is deleted.
>
> A contact with no recorded grant (granted before that bucket existed), or whose recorded grant has an empty username, publishes no `member_remove`: **fga-sync rejects a `member_remove` with an empty username outright and performs no cleanup** (verified against `lfx-v2-fga-sync@v0.2.17` `handler_generic.go:455-457`), so there is nothing such a message could revoke. The handler logs `fga_revoke_failed_dangling_tuple=true` and returns without holding the replay cursor; any grant that contact had needs a targeted FGA cleanup.
>
> Org-dashboard access is also not revoked on CDC delete (the pre-deletion `B2BOrgUID` + email are unavailable after Salesforce removes the record); revocation only happens via the API delete endpoint.

---

## Org Workspace

Workspace CRUD operations (`POST/PUT/DELETE /b2b_orgs/{uid}/workspaces/…`) and workspace-project mutations (`POST/DELETE /b2b_orgs/{uid}/workspaces/{uid}/projects/…`) emit **no FGA messages**. Workspaces have no dedicated FGA object type. Access control is enforced entirely through the parent `b2b_org` — the indexer's `access_check_object` and `history_check_object` both point to `b2b_org:{orgUID}`.

---

## Triggers

| Operation | Object Type | Subject | Notes |
|---|---|---|---|
| Create B2B org | `b2b_org` | `lfx.fga-sync.update_access` | Sets `global_org_admin` tuple + auditor team references |
| Update B2B org | `b2b_org` | `lfx.fga-sync.update_access` | Always sent. Carries the auditor team references but no `global_org_admin`, which is create-only |
| CDC `AccountChangeEvent` | `b2b_org` | `lfx.fga-sync.update_access` | Same as update; `globalOrgAdminTeamName` always set (not create-only) |
| Reparent B2B org | `b2b_org` | `lfx.fga-sync.update_access` | Up to 3 messages: org's own `parent`, old parent's `child` list, new parent's `child` list |
| CDC `AccountChangeEvent` (delete) | `b2b_org` | `lfx.fga-sync.delete_access` | Same as delete. `DELETE` and `GAP_DELETE` only |
| CDC `AccountChangeEvent` (`UNDELETE` / `GAP_UNDELETE`) | `b2b_org` | `lfx.fga-sync.update_access` | Full-sync of accepted writers/auditors read from `org-settings`, rebuilding what the purge withdrew. Additive only; flushed before cursor advancement |
| CDC `AccountChangeEvent` (absent from SOQL) | `b2b_org` | *(none)* | Index tombstone only. The org may still exist — see [Delete](#delete) |
| Update org settings (`PUT /settings`) | `b2b_org` | `lfx.fga-sync.update_access` | `writer`/`auditor` relations; nil param = preserve existing tuples, explicit (even `[]`) = replace. Also carries the auditor team references |
| Add/update/delete settings user | `b2b_org` | `lfx.fga-sync.update_access` | Emitted by `AddPrincipal`, `UpdatePrincipalRole`, `DeletePrincipal` and `invite_accepted` promotion — all share the settings publish path, so all carry the auditor team references |
| Update project membership | `project_membership` | `lfx.fga-sync.update_access` | Sets `b2b_org` + `project` refs; excludes `key_contact` |
| CDC `AssetChangeEvent` | `project_membership` | `lfx.fga-sync.update_access` | Same as update |
| CDC `AssetChangeEvent` (delete) | `project_membership` | `lfx.fga-sync.delete_access` | Withdraws the membership's tuples. `DELETE` and `GAP_DELETE` only |
| CDC `AssetChangeEvent` (`UNDELETE` / `GAP_UNDELETE`) | `project_membership` | `lfx.fga-sync.update_access` | Restores structural `b2b_org` and `project` references before cursor advancement |
| CDC `AssetChangeEvent` (`UNDELETE` / `GAP_UNDELETE`) | `project_membership` | `lfx.fga-sync.member_put` | One per current Salesforce key contact from the batched, membership-grouped source read; successful publishes refresh `key-contact-grants` and are flushed before cursor advancement |
| CDC `AssetChangeEvent` (absent from SOQL) | `project_membership` | *(none)* | Index tombstone only. `Product2.Family` may simply have flipped off "Membership" |
| Create key contact | `project_membership` | `lfx.fga-sync.member_put` | Only when contact has a resolved LFID username and `Status` is not `Inactive` |
| Update key contact (username change) | `project_membership` | `lfx.fga-sync.member_put` + `lfx.fga-sync.member_remove` | Grants the new username before revoking the old one, so no window leaves the contact without access. Skipped entirely when the username resolves unchanged. On an email change, the old pair's `member_remove` is skipped when a live sibling record still justifies the old pair (same email, or one resolving to the old username) |
| Deactivate key contact (`Status` → `Inactive`, any upsert path) | `project_membership` | `lfx.fga-sync.member_remove` (+ `lfx.fga-sync.member_put` when draining a justified `PendingRevoke` marker on the same entry) | Revokes the recorded grant, or the record's own resolved pair on a `key-contact-grants` miss. Skipped when a live sibling record still justifies the tuple (only the record's index entry is cleared), and skipped entirely when the sibling scan fails. On the API update path a failed revoke is logged but not propagated (the request still succeeds); on CDC upsert the same failure holds the replay cursor instead. See the Status gate callout |
| CDC `Project_Role__ChangeEvent` | `project_membership` | `lfx.fga-sync.member_put` (+ `lfx.fga-sync.member_remove`) | LFID resolved via `UserReader.UsernameByEmail`; skipped when email has no LFID. A `member_remove` for the previously recorded `{membership_uid, username}` follows the put when the grant target changed (Salesforce-side reparent, or a changed LFID); like every remove, it is skipped when a live sibling record still justifies the old pair. On a *definitive* miss (email no longer resolves to any registered account) a `member_remove` also revokes any grant still recorded in `key-contact-grants` for this contact; a transport-level lookup failure never triggers this — see the CDC upsert path callout above. An Inactive record publishes no put and takes the sibling-aware revoke path instead (see the Status gate callout) |
| Delete key contact | `project_membership` | `lfx.fga-sync.member_remove` (+ `lfx.fga-sync.member_put` when draining a justified `PendingRevoke` marker, or reasserting a justified stale indexed pair, before the entry is cleared) | Sent when a username is known, falling back to the one recorded in `key-contact-grants` when live LFID lookup yields nothing; the connection is flushed afterwards to confirm delivery. Skipped when a live sibling record still justifies the pair; an inconclusive sibling scan leaves the index entry as the retry address. A stale indexed pair (the index points at a different `{membership, username}` than the record) gets its own sibling-checked remove, published and flushed before its retry address in `key-contact-grants` can be cleared |
| CDC `Project_Role__ChangeEvent` (delete) | `project_membership` | `lfx.fga-sync.member_remove` (+ `lfx.fga-sync.member_put` when a justified pair or `PendingRevoke` marker is reasserted before the entry is settled) | `membership_uid` + `username` recovered from `key-contact-grants`; sibling-checked by resolution, flushed, and the entry cleared only after a confirmed publish (retained on an inconclusive scan or failed publish, which also holds the replay cursor for redelivery via `errKeyContactRevokeIncomplete`). With no recorded grant (or one with an empty username), nothing is published and `fga_revoke_failed_dangling_tuple=true` is logged |
| `invite_accepted` b2b_org event | `project_membership` | `lfx.fga-sync.member_put` | One grant per key contact in the org whose email matches `recipient.email`; `username = accepted_by` |

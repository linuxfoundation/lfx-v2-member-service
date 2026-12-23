# CDC Consumer — Member Service

This document is the authoritative reference for the **Change Data Capture (CDC) consumer** — the mode of the member-service binary that keeps OpenSearch and OpenFGA in near-real-time sync with Salesforce.

The consumer subscribes to Salesforce [Pub/Sub API](https://developer.salesforce.com/docs/platform/pub-sub-api/overview) change events, re-fetches each changed record from Salesforce, and republishes it to the indexer and fga-sync services — the same messages the write API and the `/admin/reindex` backfill emit.

**Update this document in the same PR as any change to CDC event handling, dispatch, or the Pub/Sub adapter.**

For the downstream message payloads this consumer produces, see:

- [FGA Contract](./fga-contract.md) — the fga-sync messages (`update_access`, `member_put`, `member_remove`).
- [Indexer Contract](./indexer-contract.md) — the OpenSearch indexer messages (`created`/`updated`/`deleted`).

---

## Contents

- [Run Mode](#run-mode)
- [Architecture](#architecture)
- [Event Model](#event-model)
- [Replay Cursor & Delivery Semantics](#replay-cursor--delivery-semantics)
- [Dispatch Flow](#dispatch-flow)
- [Per-Entity Handling](#per-entity-handling)
- [`project_uid` Resolution Parity](#project_uid-resolution-parity)
- [b2b_org Hierarchy Tuples](#b2b_org-hierarchy-tuples)
- [Cross-Cutting Behaviour](#cross-cutting-behaviour)
- [Failure Modes & Log Signals](#failure-modes--log-signals)
- [Kubernetes Deployment](#kubernetes-deployment)
- [Configuration](#configuration)
- [NATS Storage](#nats-storage)
- [Observability](#observability)

---

## Run Mode

The same binary runs as either the HTTP API or the CDC consumer, selected by `RUN_MODE`:

| `RUN_MODE` | Behaviour | Entry point |
|---|---|---|
| _(unset)_ | HTTP API server (default) | `cmd/member-api/main.go` |
| `consumer` | CDC event consumer | `runConsumer` — `cmd/member-api/main.go` |
| `avatar-backfill` | One-off avatar backfill Job | `RunAvatarBackfill` — `cmd/member-api/service/avatar_backfill.go` |

`runConsumer` wires the consumer via `service.CDCConsumerImpl` (`cmd/member-api/service/providers.go`), reads the channel from `service.CDCChannelFromEnv` (default `/data/ChangeEvents`), and blocks on `CDCConsumer.Run` until a SIGINT/SIGTERM cancels the context. A minimal `GET /livez` health server runs on the same port as the API.

---

## Architecture

The consumer follows the hexagonal boundary used across the service. `goavro`/gRPC/proto types never cross into the domain — the Pub/Sub adapter normalises everything to `model.CDCEvent` first.

```text
Salesforce Pub/Sub gRPC API (Avro-encoded ChangeEvents)
        │
        ▼
pubsub.Client  (internal/infrastructure/salesforce/pubsub)      ── implements port.CDCSubscriber
  • bidirectional gRPC stream, batch FetchRequest (100 events)
  • Avro schema + codec cache (per schema_id)
  • decode → model.CDCEvent
        │  <-chan model.CDCEvent
        ▼
CDCConsumer.Run  (internal/service/cdc_consumer.go)
  • one event at a time; commit replay cursor after each
    (except after an authorization change needs redelivery — see Held replay cursor)
  • dispatch by Entity → per-entity handler
        │
        ├── Account          → handleAccount        → b2b_org
        ├── Asset            → handleAsset          → project_membership
        └── Project_Role__c  → handleProjectRole    → key_contact
        │
        ▼
  invalidate sObject cache → batched SOQL re-fetch → resolve project_uid (Asset / Project_Role__c)
        │
        ▼
  MemberPublisher → NATS → indexer-service + fga-sync
  (on resolver failure: OpenFGA only — indexer skipped, ERROR logged)
```

Key ports (`internal/domain/port/cdc.go`):

- **`CDCSubscriber`** — `Subscribe(ctx, channel, replayID, replayStore) (<-chan model.CDCEvent, error)`. Implemented by `pubsub.Client`.
- **`ReplayStore`** — `Load` / `Save` the opaque replay cursor, and `Reset` it (replace it with a replay-from-`EARLIEST` marker, returning when it was last saved) when Salesforce rejects it. `Reset` writes only if the stored cursor is still the rejected one, conditional on its KV revision, so a newer cursor saved meanwhile is kept. Implemented by `pubsub.ReplayStore` over the `pubsub-state` NATS KV bucket.

The consumer's dependencies are injected through `CDCConsumerOption` functions (`WithCDC*`). The batch readers (`MembershipBatchReader`, `KeyContactBatchReader`, `AccountBatchReader`) are **uncached SOQL repos** (`salesforce.NewMembershipRepo` / `NewKeyContactRepo` / `NewAccountRepo`) — one batched `IN`-clause query per event instead of a per-record sObject fan-out. They sit below the `MemberReader` stale-while-revalidate layer and call the Salesforce query API directly, so the published record always reflects the CDC change.

---

## Event Model

`model.CDCEvent` (`internal/domain/model/cdc_event.go`) is the transport-agnostic event:

| Field | Meaning |
|---|---|
| `Entity` | Salesforce `entityName` from the `ChangeEventHeader` (`Account`, `Asset`, `Project_Role__c`). |
| `RecordIDs` | **Every** record ID in the event — batch DML emits multiple IDs per event; the consumer processes all of them. |
| `ChangeType` | The `ChangeEventHeader.changeType`. |
| `ReplayID` | Opaque per-event replay cursor, persisted commit-after-process. |
| `CursorOnly` | Set on a keepalive item that carries only an advanced `ReplayID` and no change; `Run` saves the cursor without processing. |
| `MissingAsset` | Set by `normalizeRecord` only for a `Project_Role__c` `CREATE` whose event body carries `Asset__c` as null or `""`. A missing field, an unexpected type, or any other entity or change type leaves it false. `handleProjectRole` skips such an event without a Salesforce fetch — see [Project_Role__c → `key_contact`](#project_role__c--key_contact). |

Change types (`model.CDCChangeType`):

| Value | Routed as | Notes |
|---|---|---|
| `CREATE` | upsert | Indexer action `created`. |
| `UPDATE` | upsert | Indexer action `updated`. |
| `UNDELETE` | upsert **+ grant restore** | Treated as an upsert (`isDelete` uses exact equality so `UNDELETE` is **not** matched as a delete), and additionally rebuilds the per-user grants a prior `delete_access` withdrew — see [Grant restoration on UNDELETE](#grant-restoration-on-undelete). |
| `GAP_UNDELETE` | upsert **+ grant restore** | Same restoration contract as `UNDELETE`; exact `isRestore` matching keeps unrelated `GAP_*` events on the ordinary upsert path. |
| `DELETE` | delete | Publishes a delete indexer event; no re-fetch. |
| `GAP_DELETE` | delete | Delete during a CDC overflow gap. |
| `GAP_OVERFLOW` / other `GAP_*` | upsert | Granular delivery was interrupted — re-fetch as an ordinary upsert and log a WARN. |

---

## Replay Cursor & Delivery Semantics

Delivery is **at-least-once** with **commit-after-process** semantics:

1. `Run` loads the cursor from `ReplayStore` and passes it to `Subscribe` (nil ⇒ start at `LATEST`).
2. Each event is fully handled, then the cursor is `Save`d. Ordinary handler errors still advance so a repairable failure does not block the stream; incomplete delete/restore authorization changes hold the cursor because `/admin/reindex` cannot rebuild those relations.
3. The `Save` runs on a fresh `context.Background()` (5 s timeout) so a graceful shutdown that cancels the main context still commits the final cursor.
4. On gRPC stream reconnect, the adapter **reloads** the cursor from the store (not the last in-flight delivery), so an event delivered but not yet committed is re-delivered rather than skipped.
5. When no events are available, Salesforce sends an empty keepalive within 270 s carrying `latest_replay_id`. The adapter forwards it through the same channel as a `CursorOnly` item, so it is saved only after every earlier event is processed. This keeps a quiet channel's cursor inside Salesforce's 72-hour retention window.
6. If Salesforce rejects the cursor (gRPC `InvalidArgument` with trailer `error-code` = `sfdc.platform.eventbus.grpc.subscription.fetch.replayid.corrupted`, typically a cursor older than 72 hours after a long outage), the adapter `Reset`s it and reconnects immediately at `EARLIEST`, replaying every event Salesforce still retains, including deletes that no reindex can repair. The reset stores a marker in place of the cursor, so `EARLIEST` is requested on every reconnect and after a restart until the first real cursor is saved over it; a first run with no stored cursor still starts at `LATEST`. If the consumer saved a newer cursor while the adapter was reconnecting (detected before the write, or as a revision conflict on it), the marker is not written and the adapter reconnects with the newer one (WARN `pubsub: replay cursor rejected but a newer one was saved`). Events past retention are skipped; see `cdc_replay_cursor_expired=true` under [Failure Modes & Log Signals](#failure-modes--log-signals).
7. Reconnects log at WARN. After 12 consecutive reconnects that receive no response (about a minute), they log at ERROR with `cdc_stream_down=true` until a stream delivers any response.

**Consequence:** handlers must be idempotent. The indexer and fga-sync messages are all idempotent upserts, so re-delivery is safe.

Cursor storage (`pubsub.ReplayStore`): key `pubsub-replay.<channel>` in the `pubsub-state` bucket, with `/` replaced by `_` (e.g. `pubsub-replay._data_ChangeEvents`). Authoritative state — no TTL.

---

## Dispatch Flow

For each event, `CDCConsumer.handle` switches on `Entity` and calls the per-entity handler. Every entity follows the same shape (`dispatchEntity` + `handle<Entity>UpsertBatch`), with one exception: a `Project_Role__c` event with `MissingAsset` set returns from `handleProjectRole` before any of the steps below — no cache invalidation, quota guard, re-fetch, or `cdc-repair` marker — and its cursor advances normally.

1. **Normalise + partition** — each raw record ID is normalised to a canonical 18-char SFID (`sfuuid.Normalize18`); un-normalisable IDs are logged and skipped. IDs split into `deleteIDs` vs `upsertIDs` by change type.
2. **Deletes** — each delete ID runs through the entity's delete handler immediately.
3. **Upserts (batched):**
   - **Quota guard** — skip the re-fetch if the Salesforce REST API quota is near-exhausted (see [Quota guard](#quota-guard)). **Asset and Project_Role__c:** cache invalidation runs *before* the quota guard, so a stale record is dropped even when the re-fetch is skipped; the next read then costs one Salesforce call instead of serving stale data. Account invalidates after the guard.
   - **(Account only)** capture old record state for the reparenting diff before eviction.
   - **Invalidate** the sObject cache entry for each ID. **Asset only:** additionally evict the soft-TTL `membership-cache` entry (`DeleteMembership`) that `GetMemberTiers` serves from. **Project_Role__c only:** additionally evict the grouped `key-contacts.{membership_uid}` soft-TTL entry (`DeleteKeyContactsForMembership`) that the member-tiers eligibility revalidation reads: pre-guard via the `key-contact-grants` index (covers quota-skipped batches for granted contacts) and again post-fetch from each returned contact's `MembershipUID` (covers contacts not yet in the index). The evictor is optional (nil in mock mode), so these evictions are best-effort freshness, not a correctness guarantee.
   - **Batched SOQL re-fetch** for all IDs in one query.
   - **Absent → delete convergence** — IDs requested but missing from the SOQL result are soft-deleted / no longer qualifying, so they are routed to the delete handler. IDs present-but-unconvertible are marked "seen" so they are **not** wrongly deleted.
   - **Resolve `project_uid`** from the record's slug (Asset + Project_Role__c).
   - **Publish** indexer + OpenFGA for each present record when resolution succeeds; on failure, **OpenFGA only** (indexer skipped — see [`project_uid` Resolution Parity](#project_uid-resolution-parity)).

---

## Per-Entity Handling

### Account → `b2b_org`

**Handler:** `handleAccount` / `handleAccountUpsertBatch` / `handleAccountDelete`
**Batch reader:** `AccountBatchReader.FetchAccountsBySFIDs`, and `FetchDeletedAccountParents` for deletes

| Change | Actions |
|---|---|
| Upsert | Invalidate b2b_org cache → fetch accounts → set `IsParent` from a batched child-UID query → `PublishB2BOrgIndexer` (`updated`) + `BuildB2BOrgFGAMessage` (`global_org_admin` always set, not create-only; auditor team references always set) + reparenting messages on a genuine parent change + **parent/child hierarchy tuples** (see below). **Parent refresh:** for every org in the batch, its current parent and its previous parent (from the record read before the cache is invalidated) are refreshed when they are outside the batch, because the event does not say whether a child was created, started or stopped qualifying, or moved. Parents known from the previous records are read in the batch's own `FetchAccountsBySFIDs` call, kept out of the absent-delete and upsert paths, and cost no extra Salesforce call; only a parent not known in advance (a new parent after a move, or any parent on a restore or owner re-check) is read separately. Only a qualifying parent's index document is republished, with `is_parent` from the same batched child query, and no FGA message is sent. A failed child query or a failed separate parent read queues those parents to `cdc-repair` as `b2b_org` instead of refreshing them. **Failed batch read:** the changed Accounts and their previous parents are queued to `cdc-repair` as `b2b_org`, because the stream advances past the event; a restore holds the replay cursor instead. |
| Delete | Invalidate cache → `PublishB2BOrgIndexer` (`deleted`, stub org) → `delete_access` for the UID, which withdraws the org's tuples (see [LFXV2-3034](https://linuxfoundation.atlassian.net/browse/LFXV2-3034)). Published on the **genuine-delete path only** — see the absent-path row below → **Flush** to confirm broker delivery, since `Access` alone returns success for a purge the broker never received. On a publish failure **or an unconfirmed flush**, the error propagates to `dispatchEntity` (which logs and moves on to the next ID — the batch is unaffected) and the UID is durably recorded under `ReindexTypeB2BOrgDeleteAccess` in the CDC repair KV bucket for manual recovery; `/admin/reindex` cannot auto-repair a dropped purge. The same flush confirms the index delete; when the index publish, the purge publish, or the flush fails, the UID is also queued as a `b2b_org` marker (written after the purge marker) so the repair drain removes the document. Configured LF-team reader grants on the non-global `auditor` relation survive on a dead object. They are inert, but an audit asserting zero remaining tuples will wrongly report this as broken. **Parent refresh:** after the event's deletes, the former parent of each deleted Account is read from the Salesforce recycle bin (`AccountBatchReader.FetchDeletedAccountParents`, a `queryAll`), because the event carries only the record id. Parents deleted in the same event are skipped; the rest go through the same refresh as the upsert path (qualifying parents only, index document only, `is_parent` from a batched child query). The read is skipped under the quota guard, a failed recycle-bin read is logged only, and a failed child query queues the parents to `cdc-repair` as `b2b_org`. An Account already purged from the recycle bin leaves its parent's `is_parent` stale until the parent's next change or a reindex. |
| Absent → convergence | Invalidate cache → `PublishB2BOrgIndexer` (`deleted`, stub org) per absent UID → one **Flush** for the batch. On a publish failure that UID, and on a flush failure every published UID, is queued to `cdc-repair` as `b2b_org`; the stream is never held for a removal. **No FGA message of any operation.** An org missing from the periodic query has not necessarily been deleted — it may only have stopped being eligible (`model.IsB2BOrgEligible`), for example a non-company Account whose last Membership Asset was removed, or an Account whose record type changed — so withdrawing its tuples would revoke a live customer's administrators, recoverable only by an operator re-applying the org's settings. This path formerly sent an `update_access` stub in which every relation landed in `ExcludeRelations`; it reconciled nothing and was removed. |

### Asset → `project_membership`

**Handler:** `handleAsset` / `handleAssetUpsertBatch` / `handleAssetDelete`
**Batch reader:** `MembershipBatchReader.FetchMembershipsBySFIDs`

| Change | Actions |
|---|---|
| Upsert | Invalidate sObject cache + evict soft-TTL `membership-cache` entry (both **before** the quota guard) → fetch memberships → resolve `project_uid` → on success: `PublishProjectMembershipIndexer` (`created`/`updated`) + `PublishProjectMembershipFGA` (`b2b_org` + `project` refs; `key_contact` excluded). On resolver failure: skip indexer, log ERROR, **OpenFGA only** (`project` relation excluded when ref absent). **Owner re-check (creation only):** the distinct non-empty owner Accounts of the created memberships go through the Account upsert path once, because an Account that gains its first membership can become eligible without an Account change event. Each owner is its own previous record, so no previous-record read, no cache invalidation, and no reparenting. A failed Account read or a failed child-UID query queues the owners to `cdc-repair` as `b2b_org` without republishing them (an empty child list would clear a correct `is_parent`), and the Asset batch still succeeds. |
| Delete | Invalidate sObject cache + evict soft-TTL `membership-cache` entry → `PublishProjectMembershipIndexer` (`deleted`, stub — data is the UID string) → `delete_access` for the UID → **Flush**. Genuine-delete path only. On a publish failure or an unconfirmed flush, same recovery story as `b2b_org` above, recorded under `ReindexTypeProjectMembershipDeleteAccess`, plus a `project_membership` marker for the unconfirmed index delete. |
| Absent → convergence | Invalidate sObject cache + evict soft-TTL `membership-cache` entry → `PublishProjectMembershipIndexer` (`deleted`, stub) per absent UID → one **Flush** for the batch; a publish failure queues that UID, and a flush failure every published UID, to `cdc-repair` as `project_membership`. **No FGA message.** A membership drops out of the query when `Product2.Family` flips off "Membership", which leaves a live record whose auditor cascade must survive. |

The soft-TTL eviction is a delete of the `membership-cache` KV entry, which
bumps the key's revision. The Salesforce read-through cache writes back with a
revision-conditional put (`PutMembershipAtRevision`, always an `Update` at the
revision observed by the read: the delete marker's revision when the miss was
an eviction, found via `History`, or a strict expected-revision-zero write when
the key has no history at all; `kv.Create` is deliberately not used because it
re-reads delete markers at write time and retries over them), so a fetch that
started before an eviction cannot repopulate the cache with pre-eviction data
afterward; the
losing writer logs and skips. Eviction itself is still best-effort (evictor
nil in mock mode, CDC events can lag or drop), so reads may serve a record up
to its soft TTL out of date.

### Project_Role__c → `key_contact`

**Handler:** `handleProjectRole` / `handleProjectRoleUpsertBatch` / `processKeyContact` / `handleProjectRoleDelete`
**Batch reader:** `KeyContactBatchReader.FetchKeyContactsBySFIDs`

| Change | Actions |
|---|---|
| Create with no Asset (`MissingAsset`) | Log `cdc: project_role create skipped` (INFO, `reason=empty_asset_id`, `record_ids`, `record_count`) and return: no cache invalidation, quota guard, re-fetch, publish, or `cdc-repair` marker; the cursor advances. Such a role can never become a key contact, because every read path requires `Asset__c`. CREATE only: a CREATE event body carries every field even when empty, but an UPDATE body leaves unchanged fields empty, so a null `Asset__c` on UPDATE means "unchanged" and goes through the upsert row below. A role that later gains an Asset arrives as an UPDATE and is published then. |
| Upsert | Invalidate sObject cache + evict grouped `key-contacts.{membership_uid}` soft-TTL entry via the grant index (both **before** the quota guard) → fetch contacts → evict the grouped entry again per returned contact's `MembershipUID` (deduped; covers contacts absent from the grant index) → per contact (`processKeyContact`): resolve LFID via `UserReader.UsernameByEmail` when username is empty → resolve `project_uid` → on success: `PublishKeyContactIndexer` + `PublishKeyContactFGA` (`member_put` only when an LFID resolved) + **silently** provision org-dashboard access (`AddPrincipal` with `SuppressNotification: true`). On resolver failure: skip indexer + provisioning, log ERROR, **OpenFGA only** (when LFID resolved). A published `member_put` is recorded in `key-contact-grants`; when the recorded `{membership_uid, username}` differs from the new one (Salesforce-side reparent, or a changed LFID) the superseded pair rides along as a `PendingRevoke` marker in the **same** CAS write that commits the replacement, then the superseded pair goes through the sibling-aware choke point: when a live sibling record still justifies it, the marker is cleared without publishing; otherwise a `member_remove` is published and flushed. The marker is cleared only once that flush confirms delivery — an inconclusive sibling scan, a lost publish, or an unconfirmed flush leaves it in place (`fga_revoke_failed_dangling_tuple=true`) rather than losing the superseded pair's address the instant the replacement commits. `UsernameByEmail` distinguishes a definitive "no registered account" miss from a transport-level failure: a definitive miss revokes any grant still recorded for the contact in `key-contact-grants` (the account was renamed or deregistered since the last successful grant); a transport-level failure is not treated as evidence the email is unregistered and leaves any existing grant untouched. A reply that is not a well-formed LF username (`ErrMalformedUsername`) is handled like a transport-level failure (no put, no provisioning, recorded grant untouched); on the restore path it is skipped without holding the cursor, since redelivery would get the same reply. A contact whose `Status` is `Inactive` (case-insensitive) never publishes a put: it revokes its recorded grant instead, or its own resolved pair when `key-contact-grants` has no usable entry (for a malformed reply, the trimmed value when it holds no space, since an earlier version may have granted it). That revoke is sibling-aware: when another non-Inactive record on the same membership justifies the pair (same email, or an email resolving to the same LFID), the shared tuple stays and only the record's own index entry is cleared; an inconclusive sibling scan skips the revoke entirely (fail safe). Unlike an ordinary best-effort grant-recording failure elsewhere on this path, a failed or inconclusive revoke for an Inactive contact, or for a definitive email miss, holds the replay cursor (`errKeyContactRevokeIncomplete`) rather than logging and moving on: see [In-process authorization retry](#in-process-authorization-retry) below. The sibling data for a whole upsert page comes from one batched, membership-grouped Salesforce read (`batchedSiblingLister`) covering every membership on the page (supersede revokes consult it for Active contacts too) instead of a per-contact query; a membership outside the prefetch (a reparented old pair) and the definitive-miss revoke fall back to a live per-membership read, so an un-prefetched membership never reads as falsely sibling-free. A record deactivating with a `PendingRevoke` marker still on its entry first drains that superseded pair through the same choke point, clearing the marker only on a confirmed or justified outcome. See the sibling-aware revoke callout in [fga-contract.md](./fga-contract.md). |
| Delete | Invalidate sObject cache → `PublishKeyContactIndexer` (`deleted`, stub) → look up `key-contact-grants`; when a grant is recorded, evict the grouped `key-contacts.{membership_uid}` soft-TTL entry so the deleted contact stops passing the member-tiers revalidation → sibling-aware choke point for the recorded `{membership_uid, username}` pair (the record is already gone in Salesforce, so justification runs by LFID resolution alone) → when unjustified, `member_remove` targeting the recorded `project_membership:{membership_uid}` → **Flush** to confirm broker delivery → delete the index entry only once flush succeeds; when a live sibling record still justifies the pair, the tuple stays and the entry is deleted without publishing. A transient index read failure is retried (bounded, `maxGrantIndexReadAttempts`) before giving up, since the deleted contact has no other chance to retry once this handler returns. An inconclusive sibling scan, a failed flush, or exhausted read retries all leave the entry in place and return `errKeyContactRevokeIncomplete`, which holds the replay cursor (like `errPurgeUnrecorded`) so the event is redelivered and the revoke retried: the record is gone, so no later upsert or reindex would ever retry it otherwise. Only a genuine miss, a contact with no recorded entry at all (pre-index contact, or a grant never recorded) or one whose entry has an empty username, publishes no `member_remove`, because fga-sync rejects one with an empty username; it is logged with `fga_revoke_failed_dangling_tuple=true` and the cursor advances. |

> **CDC never sends email.** It is a passive sync. `processKeyContact` provisions org-dashboard access with `SuppressNotification: true`, and the org-settings resend-in-place path honours that flag (it refreshes the pending entry without re-sending an invite).

#### Pending key-contact revoke recovery

A failed superseded `member_remove` remains durable in the `key-contact-grants`
KV entry as `pending_revoke_membership_uid` and `pending_revoke_username`.
When a redelivered restore sees the replacement grant already current, it emits
`key_contact pending revoke requires reference-aware manual recovery` with
`manual_recovery_required=true`; it does not blindly retry the remove because a
different current key-contact record may still justify that shared
`{membership_uid, username}` tuple. A deactivation (`Status` → `Inactive`) that
finds the marker does retry it through the sibling-aware choke point, since it
is the last scheduled visit to the entry; the marker survives any inconclusive
or failed attempt.

To recover, inspect `key_contact.<contact-sfid>` in the `key-contact-grants`
bucket and read the pending pair. Query all current Salesforce
`Project_Role__c` records for the pending Asset using the same strict
primary-email path as restore, then resolve their LFIDs. If any current contact
still resolves to the pending username, retain the tuple and clear only the
pending marker with a revision-conditional KV update. Otherwise publish the
pending pair's `member_remove`, flush it, and then clear the marker with the
same revision check. Any Salesforce, identity, publish, flush, or KV conflict is
inconclusive: leave the marker intact and retry the manual procedure. This
recovery is tracked by [LFXV2-2999](https://linuxfoundation.atlassian.net/browse/LFXV2-2999).

---

## `project_uid` Resolution Parity

Salesforce records carry a project **slug** and **SFID**, but the indexer's project-scoped search tags and parent references key off the v2 project **UID** (a UUID). The API read path (`salesforce.MemberReader`, via `resolver.UIDFromSlug`) and the `/admin/reindex` backfill resolve this UID from the slug; the CDC path uses a helper shared with the backfill runner:

```25:35:internal/service/project_uid.go
func resolveProjectUID(ctx context.Context, resolver port.ProjectResolver, slug, current string) (string, bool) {
	if current != "" || slug == "" || resolver == nil {
		return current, true
	}
	uid, err := resolver.UIDFromSlug(ctx, slug)
	if err != nil {
		slog.ErrorContext(ctx, "failed to resolve project UID", "slug", slug, "error", err)
		return "", false
	}
	return uid, true
}
```

- Applied to `project_membership` (`handleAssetUpsertBatch`) and `key_contact` (`processKeyContact`) before publishing.
- Injected via `WithCDCProjectResolver(ProjectResolverImpl(ctx))`.
- On a **transient resolution failure** (`ok == false`) the consumer **skips only the indexer publish** (logged at **ERROR**, `publish_failed_for_backfill_repair=true`) rather than publishing an empty `project_uid` tag/parent-ref. **OpenFGA still publishes** (`BuildProjectMembershipFGAMessagePreserveMissingRefs` excludes missing `project`/`b2b_org` relations; `key_contact` FGA needs only `Username`/`MembershipUID`). Org-dashboard provisioning for key contacts runs only when `project_uid` resolved. Skipped indexer docs are repaired by the next CDC event or `/admin/reindex`.
- An already-populated `ProjectUID` is never re-resolved.

This gives CDC-published `project_membership` and `key_contact` docs the same `project_uid` tag and `project:` reference as the API and backfill paths when resolution succeeds (LFXV2-2733).

---

## b2b_org Hierarchy Tuples

For an org with a non-empty `ParentUID`, `handleAccountUpsertBatch` emits the parent hierarchy tuples **unconditionally**:

```407:418:internal/service/cdc_consumer.go
	for _, org := range orgs {
		publishB2BOrgUpsertEvents(ctx, o.b2bOrgReader, o.publisher, oldOrgs[org.UID], org, indexerConstants.ActionUpdated, o.globalOrgAdminTeamName, o.b2bOrgAuditorTeams)
		// Emit the parent hierarchy tuple unconditionally for parented orgs so a
		// CDC-created child org gets its parent + child-list tuples even when no
		// reparent was detected. publishB2BOrgUpsertEvents only emits reparenting
		// messages on a parent *change* (nil on a cold-cache create); this closes
		// that gap. Both are idempotent update_access upserts, so a genuine
		// reparent double-emitting the new parent tuple is safe.
		if org.ParentUID != "" {
			PublishB2BOrgParentFGA(ctx, o.publisher, org, childMap[org.ParentUID])
		}
	}
```

- `publishB2BOrgUpsertEvents` only emits reparenting messages on a **parent change**; on a cold-cache create it sees `oldOrg == org` and emits nothing. `PublishB2BOrgParentFGA` closes that gap so a freshly created child org still gets its `parent` tuple and its parent's `child`-list tuple.
- The batched child-UID query is extended to include each org's `ParentUID`, so the parent's full child list is available for the child-list message.
- Both are idempotent `update_access` upserts, so a genuine reparent (which also emits the new parent tuple) double-publishing is safe.

### Stale parent links

The previous-record diff sees a move only when the org's earlier copy is cached; with a cold cache `GetB2BOrg` already returns the moved record. So for every changed Account (owner re-checks excepted), `staleChildLinks` asks fga-sync (`lfx.access_check.read_tuples`, user `b2b_org:<uid>`) which orgs list it as a `child`. Every one other than its current parent joins the batched child query, and `withdrawStaleChildLinks` sends it its Salesforce child list as an `update_access` replacement. An org that now has no parent also gets its own `parent` relation cleared, since `PublishB2BOrgParentFGA` runs only for parented orgs. This adds no Salesforce read. On a warm-cache move the previous parent therefore gets two identical replacements: the diff's own swallows read and publish failures, while this one queues the org for repair when it fails.

- Reads are sequential, each bounded by `NATS_TIMEOUT` even inside the event's 30-second handler deadline, and stop at the first failure, so an fga-sync outage costs one request timeout per batch. Every org still publishes its own updates, the cursor advances, and the orgs not yet checked are queued as `b2b_org` repair markers; the [repair drain](./backfill-reindex.md#cdc-quota-repair-drain) repeats the check and also clears the `parent` relation of any org with no parent.
- A reply over the 1000-tuple read cap (an org with that many child orgs) can never complete, so that org is logged at ERROR and skipped without a marker, and the rest of the batch is still checked.
- A failed batched child query sends nothing for stale parents and queues their orgs; a failed child-list publish queues its org too.

See the [FGA Contract](./fga-contract.md#b2b-org) for the exact `parent`/`child` message shapes.

---

## Cross-Cutting Behaviour

### Quota guard

Before each upsert re-fetch, `quotaExceeded` (`internal/service/cdc_consumer.go`) checks the Salesforce REST API usage gauge. When usage ≥ `CDC_QUOTA_SKIP_THRESHOLD` (default `0.95`), the batch is **skipped** (logged with `publish_failed_for_backfill_repair=true`) to preserve remaining quota for user-facing reads and durably queued for later repair (see [Write-on-skip repair queue](#write-on-skip-repair-queue) below). Fail-open: disabled when the gauge is nil or the limit has not yet been observed. Set the threshold to `1` to disable, `0` to always skip.

#### Stale-refresh (breaking the quota death spiral)

The usage gauge is normally updated **passively** — every Salesforce REST response carries a `Sforce-Limit-Info` header that the transport parses into the gauge. That is a problem during a skip loop: once the guard starts skipping the SOQL re-fetch, no Salesforce call happens, so the passive gauge stops updating — the consumer can be stuck skipping on a reading from hours ago even after the daily quota has actually reset ("quota death spiral").

`quotaExceeded` breaks the spiral with an **active** refresh:

1. `shouldAttemptQuotaRefresh` decides whether the current reading is stale — older than `CDC_QUOTA_REFRESH_STALE_AFTER` (Go duration; default `5m`), or never observed — **and** no refresh has been attempted within that same window (a per-consumer `refreshMu`-guarded timestamp throttles retries so a Salesforce outage doesn't turn every skip decision into its own `/limits` call).
2. If so, `quotaGauge.Refresh(ctx)` issues a `GET /limits` call through the same `rateLimitTransport` that parses the passive `Sforce-Limit-Info` header — the `/limits` JSON response body itself is discarded; the refresh exists only to provoke a fresh header on the response.
3. A successful refresh replaces the reading used for the skip decision in the same call — so a quota that has actually recovered lets the batch proceed immediately, with no extra CDC event needed. A failed refresh logs a warning and falls back to evaluating the last known (stale) reading, and — if nothing has ever been observed — fails open.

Set `CDC_QUOTA_REFRESH_STALE_AFTER=0` to disable the active refresh entirely and rely only on the passive header updates (the pre-fix behaviour).

> **Assumption pending live-org verification.** The refresh relies on `GET /limits` itself responding (with a still-parseable `Sforce-Limit-Info` header) while `DailyApiRequests` is exhausted, rather than being rejected outright. Salesforce documents this header on every non-`/services/data/vXX.X/` (Versions) REST response, so `/limits` is expected to behave the same as any other endpoint — but this has **not yet been empirically confirmed against the target org** (doing so means deliberately exhausting the daily quota, which is disruptive in a shared org). If `/limits` ever returns an error or an unparseable response near exhaustion, the refresh attempt fails closed: `shouldAttemptQuotaRefresh`'s throttle still applies (one attempt per `CDC_QUOTA_REFRESH_STALE_AFTER` window), the guard falls back to the last valid reading, and — if nothing has ever been observed — fails open. No behavior change is needed to handle that case; only this note should be updated once verified.

#### Quota-gated key_contact delete recheck

The quota guard above (batch skip → `cdc-repair` queue → cursor still advances) covers upsert re-fetches only. The `Project_Role__c` delete path's sibling recheck is gated separately and behaves differently on purpose: a delete's revoke must be provably safe (it never gets another chance once the record is gone), so a skip there cannot be treated as "repairable later" the way an upsert skip is.

Before prefetching sibling data for a batch of `Project_Role__c` deletes, `quotaGuardExceeded` is checked once for the whole batch. If quota is exceeded, the prefetch is replaced with a lister that always reports the scan as **quota-skipped**, which reads as inconclusive to the sibling-aware choke point, never as certainly sibling-free, so every unsettled delete in the batch returns `errKeyContactRevokeIncomplete` and **holds the replay cursor** via [In-process authorization retry](#in-process-authorization-retry) above, instead of being queued to `cdc-repair` and advancing. The same quota gate also wraps the live per-record recheck lister (`quotaGuardedLister`) used elsewhere in the delete path, for the same reason.

This means sustained quota pressure stalls the whole CDC channel on any pending key_contact delete, unlike an upsert skip, which never blocks the stream. The retry backoff (100 ms – 30 s) keeps this from hot-looping, and the stall self-clears once quota headroom returns (passively, or via the same active refresh described above).

#### Write-on-skip repair queue

Every record in a skipped upsert batch is durably recorded so `/admin/reindex {cdc_repair:true}` can repair it later (`recordSkippedForRepair`):

- The entity is mapped 1:1 to its reindex type (`reindexTypeForCDCEntity`): `Account`→`b2b_org`, `Asset`→`project_membership`, `Project_Role__c`→`key_contact`. An unmappable entity (none exist today — the map covers every entity this consumer dispatches) logs an ERROR and queues nothing.
- IDs are already canonical 18-char SFIDs at this point (`partitionRecordIDs` normalises before the quota check runs), so each queued marker is keyed by the same form the consumer and the drain both use.
- `repairStore.PutPending(ctx, reindexType, id)` is called once per ID (not batched) — see [CDC Quota-Repair Drain](./backfill-reindex.md#cdc-quota-repair-drain) for the store/bucket and the drain side.
- **The replay cursor still advances regardless of a queue-write failure.** If `PutPending` fails for some IDs, the exact failed IDs are logged at ERROR (chunked, `repairLogIDChunk` per line) as the manual recovery backstop — the consumer does not retry the write or block the stream on it. This is a deliberate trade-off: durability of the *repair queue* is best-effort so the CDC stream itself never stalls; the log line is the fallback for the rare write failure.
- No repair store configured (`WithCDCRepairStore` not wired) → `recordSkippedForRepair` is a no-op; the skip is still logged (just without a queued marker).

> **Repair-queue playbook.** When you see `cdc: Salesforce API quota threshold reached` in the consumer logs: (1) confirm quota headroom has actually returned (`api_usage_current`/`api_usage_limit` in the log line, or the org's Salesforce quota dashboard); (2) drain the queue per skipped type with `POST /admin/reindex {"type":"<b2b_org|project_membership|key_contact>","cdc_repair":true}`; (3) re-run the same call — each call selects at most 100 markers — until the response's `selected_count` is `0`. Full mechanics (the quota gate, why there is no distributed lock, and per-item retry semantics) are in [Backfill / Reindex — CDC Quota-Repair Drain](./backfill-reindex.md#cdc-quota-repair-drain).

#### Delete_access failure marker

When a genuine-delete's `delete_access` publish fails, or the subsequent flush cannot confirm the broker received it (see the Account → `b2b_org` / Asset → `project_membership` rows under [Per-Entity Handling](#per-entity-handling) above), `recordFailedDeleteAccess` writes the UID to the `cdc-repair` bucket under `ReindexTypeB2BOrgDeleteAccess` or `ReindexTypeProjectMembershipDeleteAccess` (`pkg/constants/reindex_types.go`). This reuses the same `PutPending`/`ListPending` store as the quota-skip queue above, but is a **manual-recovery marker, not an automated retry**:

- `/admin/reindex {cdc_repair:true}` never drains these two types — its targeted repair re-fetches and re-upserts the *live* Salesforce record, which cannot repair a purge (the record is gone, so the fetch reports "not found" and no `delete_access` is re-emitted).
- The marker write is retried and deadline-independent, unlike the quota-skip queue write above. It runs on a context detached from the handler's 30 s deadline (`deleteAccessMarkerTimeout`) so a handler that has already spent most of that budget cannot fail it, and it retries up to `maxDeleteAccessMarkerAttempts` times — the same reasoning as `maxGrantIndexReadAttempts`, since a purge has no later chance to be retried. Only after those attempts are exhausted does it log at ERROR (`cdc: failed to record delete_access failure for manual recovery`, with `attempts`).
- **If the marker write also fails, the same event is retried in-process** before another event is consumed — see [In-process authorization retry](#in-process-authorization-retry) below. That is the case where a purge has neither been delivered nor recorded, and therefore has no recovery route but retry.
- **Manual recovery today** (no `/admin/reindex` support): inspect the `cdc-repair` bucket directly for keys matching `pending.b2b_org_delete_access.*` / `pending.project_membership_delete_access.*` (e.g. via `nats kv` against the bucket). A marker can outlive a later `UNDELETE`, so **never replay it blindly**. Run the check as the same Salesforce integration user as the service, map `b2b_org_delete_access` to `Account` (`001…` ID) and `project_membership_delete_access` to `Asset` (`02i…` ID), and reject a marker whose prefix does not match its type. Immediately before handling each marker, use Salesforce `queryAll` (not ordinary `query`, which hides soft-deleted rows) to read `Id, IsDeleted`. Only an explicit row with `IsDeleted=true` authorizes `delete_access`; publish it, flush it, then remove the marker. An explicit `IsDeleted=false` means the object is live, so remove the stale marker without publishing. Zero rows, a prefix/type mismatch, insufficient visibility, or any source/flush error is inconclusive: fail closed by leaving the marker and publishing nothing.

  A check cannot make the check-to-publish interval atomic with Salesforce. Query the same record again after a confirmed purge and remove the marker only if it still reports `IsDeleted=true`. If the post-check reports live or is inconclusive, leave the marker and alert: there is no single restore command, and an ordinary CDC `UPDATE` is insufficient. For an Account, targeted-reindex the `b2b_org` and each current child (hierarchy/team references), then resubmit the current org settings through the normal settings write path with explicit accepted writer and auditor lists. For an Asset, targeted-reindex the `project_membership`, then targeted-reindex every current `Project_Role__c` key contact so each `member_put` is reissued. Confirm FGA convergence before removing the marker.

#### In-process authorization retry

Commit-after-process advances the replay cursor after ordinary handler errors, but not past an authorization change with no other complete repair route:

- A genuine-delete's `delete_access` was neither confirmed delivered nor recorded in `cdc-repair`.
- An `UNDELETE` or `GAP_UNDELETE` could not fetch a qualifying restored record, read authoritative grant state, resolve a non-definitive LFID, record a key-contact grant address, publish a grant, or confirm broker receipt with `Flush`.
- A `Project_Role__c` upsert whose record is `Inactive` (or a definitive LFID miss) could not confirm its `member_remove` revoke, wrapped as `errKeyContactRevokeIncomplete`, unlike an ordinary grant-recording failure on the active path, which stays best-effort logged (see the Status gate callout in [fga-contract.md](./fga-contract.md)).
- A `Project_Role__c` delete (direct, or reached through the absent-from-SOQL path) could not confirm its recorded grant's revoke, a `PendingRevoke` marker's drain, or a durable-address transfer to a justifying sibling, also wrapped as `errKeyContactRevokeIncomplete`, including when the delete path's own sibling-recheck quota gate skips the fetch (see [Quota-gated key_contact delete recheck](#quota-gated-key_contact-delete-recheck) below).

`Run` retries the incomplete event in-process and does not read a later event or save a cursor until the retry succeeds. This protects an empty replay store while the process remains alive; cancellation still exits without saving, because no predecessor cursor exists to persist. Retries use exponential backoff from 100 ms to a 30 s cap so a persistent dependency failure blocks ordering without hot-looping against that dependency. A failed purge whose marker *did* land remains repairable and keeps the existing log-and-continue behavior.

#### Grant restoration on UNDELETE

A Salesforce `UNDELETE` restores the record, but re-upserting it does **not** restore the FGA tuples a prior `delete_access` withdrew, because neither upsert path manages the relevant relations:

- A `b2b_org` upsert passes `nil` for `Writers` and `Auditors`, which means "not managing this relation, preserve existing tuples". After a purge there are no existing tuples to preserve, so the org's administrators would stay locked out of an org that looks restored.
- A `project_membership` upsert excludes `key_contact` unconditionally, because the upsert has no knowledge of which contacts hold a grant on it.

So the consumer restores them explicitly, from sources that survive the purge (`delete_access` withdraws FGA tuples, not KV records):

| Entity | Source of truth | What is republished |
|---|---|---|
| `Account` → `b2b_org` | `org-settings` KV, configured teams, restored Account `ParentUID`, and the Salesforce child query | Accepted writers/auditors, team references, the org's parent, and its complete child set (`restoreOrgAccess`) |
| `Asset` → `project_membership` | Restored Asset fields, project resolver, and current Salesforce `Project_Role__c` records fetched once for the whole Asset batch | Structural `b2b_org`/`project` references plus one `member_put` per current key contact |

Direct principal restoration is additive: absent writers/auditors are excluded. Hierarchy and membership structural references are authoritative full-syncs because `delete_access` removed those tuples; an empty child set is a valid restored state.

Both `UNDELETE` and `GAP_UNDELETE` use this path. Current key contacts for all restored memberships are fetched in one chunked Salesforce batch and grouped by membership before any restore message is published; this avoids per-membership SOQL and prevents a source failure from producing a partial batch restore. Per-principal failures are isolated: one contact that cannot be republished does not prevent the remaining contacts from being attempted. Successful restore publishes are followed by one `Flush`; a batch fetch error or any authoritative-source read, transient resolver/LFID lookup, publish, current-grant index write, or flush failure retries the same event before cursor advancement. A definitive LFID `NotFound`, a genuinely empty principal/contact set, and structurally absent Salesforce associations advance because retry cannot manufacture missing source data; available references are still published. Failure to clear a `PendingRevoke` marker after its revoke was already flushed is logged but does not trigger retry; authorization already converged and the stale marker is bookkeeping debt.

Restore does not clear a delete-access failure marker: marker deletion is revision-conditional and the consumer has no per-key lookup, while markers may also predate the restore. Operators must therefore apply the fresh Salesforce state check in [Delete_access failure marker](#delete_access-failure-marker) before every manual replay.

An ID absent from a successful batch result advances as outside the service's managed projection: the Account batch reader keeps only eligible Accounts (any record type holding a non-deleted Membership Asset, plus every Company Account when `B2B_ORG_INCLUDE_COMPANY_ALL_ACCOUNTS=true`; `model.IsB2BOrgEligible`), and the Asset query intentionally requires `Product2.Family = 'Membership'`. An ineligible Account takes the absent path: its index document is deleted and its FGA grants are kept. Holding either absence would permanently stall the shared CDC channel for ordinary restores of non-qualifying Salesforce records. Deterministic conversion failures are likewise logged by the Salesforce reader and advance rather than replaying the same invalid data forever.

The consumer never falls back to `key-contact-grants`: that bucket addresses later revokes but can be incomplete for contacts granted before the index existed. The `membership` relation on `b2b_org` remains outside this service (`MembershipUIDs` is never populated).

### Absent-from-SOQL → delete convergence

An upsert ID missing from the SOQL result means the record was soft-deleted or no longer qualifies (e.g. a `Product2.Family` flipped off "Membership"). For Account and Asset, `removeAbsentFromIndex` routes it to the `handleAccountAbsent` / `handleAssetAbsent` entry point so the **index** state converges, confirming the batch's removals with one flush and queuing unconfirmed ones through `queueForRepairDetached`; `handleAbsentAsDelete` does the same routing for `Project_Role__c`. Present-but-unconvertible IDs are excluded from the "absent" check so a transient conversion error never triggers a spurious delete.

Absence and deletion are separate entry points rather than one shared handler, because they must diverge on authorization. The convergence path publishes no FGA message at all: the second disjunct above ("no longer qualifies") describes a record that still exists, so a purge here would strip a live object. Index convergence is safe on both paths — a tombstoned document is rebuilt by `POST /admin/reindex`, whereas a revoked grant is not recoverable that way. Keeping the two call sites distinct means no future edit to the shared implementation can route absence into the purge by accident.

A full reindex skips a record that no longer qualifies, so it never removes that record's document. Each batch's removals are therefore confirmed with one flush, and an unconfirmed one (publish or flush failure) is queued to `cdc-repair` under the entity's ordinary reindex type. The marker is written on a context detached from the handler's, with its own short timeout, because the handler's expired deadline may be what left the delete unconfirmed; the repair drain sends a confirmed delete before clearing the marker. If the marker write fails too, the UIDs are logged at ERROR and the stream still advances.

### SFID normalisation

Every raw record ID is normalised to its canonical 18-char SFID before use, matching the keys returned by SOQL and stored in the cache. Un-normalisable IDs are skipped (never drive a spurious delete or cache miss).

### Cache invalidation

Each upsert/delete evicts the record's sObject cache entry in the `member-service-cache` bucket (`CacheInvalidator.Invalidate*`, implemented by `salesforce.SObjectClient`). This keeps sObject-cache-backed readers — the HTTP API and the b2b_org reparenting `GetB2BOrg` lookup — from serving a stale copy. The CDC batch re-fetch itself is uncached SOQL, so it does not depend on this eviction. `InvalidateB2BOrg` evicts every B2BOrg key variant for the UID: `b2b_org` (legacy), `b2b_org_v2` / `b2b_org_v3` / `b2b_org_v3_noslug` (retired full-org projections), `b2b_org_v4` (current full-org), `b2b_org_flat`, and `b2b_org_parent_brief` — see `docs/agent-guidance/salesforce-cache.md` for the key inventory.

---

## Failure Modes & Log Signals

The consumer continues after ordinary repairable failures and uses `/admin/reindex`; authorization failures that reindex cannot repair retry the same event before consuming another.

| Log key | Meaning | Recovery |
|---|---|---|
| `publish_failed_for_backfill_repair=true` | A publish/fetch failed (or was quota-skipped); the record may be missing/stale downstream. | `POST /admin/reindex` for the affected type/record. |
| `cdc: skipping … indexer publish; project_uid unresolved` | Resolver could not map slug→UID; indexer skipped, OpenFGA still published (ERROR). | Next CDC event or `/admin/reindex` to repair the indexer doc. |
| `fga_revoke_failed_dangling_tuple=true` on a `key_contact` DELETE without `manual_recovery_required=true` | The delete could not address or deliver its FGA revoke — a dangling grant. | **Not** repairable via reindex; needs a targeted FGA sync / manual re-send of the remove message. |
| `manual_recovery_required=true` / `key_contact pending revoke requires reference-aware manual recovery` | A failed superseded revoke remains durable in `key-contact-grants`; replay cannot safely remove the shared tuple without checking current contacts. | Do **not** blindly re-send the remove; follow [Pending key-contact revoke recovery](#pending-key-contact-revoke-recovery). |
| `cdc: GAP event received` | Salesforce could not deliver granular events. | Handled as upsert; cross-check `/admin/reindex` if needed. |
| `cdc: project_role create skipped` (`reason=empty_asset_id`) | A `Project_Role__c` CREATE arrived with no Asset, so it was skipped without a Salesforce fetch. A successful no-op, not deferred work: nothing is queued to `cdc-repair`. | None. A high count during a bulk role load is expected. If a role later gains an Asset, its UPDATE event publishes it. |
| `cdc_replay_cursor_expired=true` (`pubsub: replay cursor expired, replaying from EARLIEST`) | Salesforce rejected the stored cursor (the logged `error` holds its status); it was cleared and the stream replays from `EARLIEST`, so the last 72 hours of events, deletes included, are processed again. Events older than that, after the rejected cursor, were skipped. `last_saved_at` is when NATS stored the cursor, not when its change happened, so it is not a safe `since`. `reindex_since` is `last_saved_at` minus 73 hours: Salesforce delivers an event at most 72 hours after its change, the cursor is saved after delivery, and the extra hour covers the event's wait in the consumer's buffer. | `POST /admin/reindex` per type with `since` = the logged `reindex_since` refreshes records changed in the gap; the replayed window is covered twice, which is harmless. If `reindex_since` is `full` (the cursor's save time is unknown), run a full reindex. Two cases move the boundary earlier: if the consumer logged `cdc: authorization change incomplete — retrying event before advancing` before `last_saved_at`, subtract how long that retry lasted, because the saved event was delivered before the retry began; if several `cdc_replay_cursor_expired` records fired, use the earliest `reindex_since`. For `key_contact` it misses Contact/Asset field changes, which need a full `key_contact` reindex. A full or `since` run skips a record deleted in the skipped part of the gap, so it never removes that record's document; only a targeted `items` run naming it removes a `b2b_org` or `project_membership` document. Its FGA grants stay either way; revoke them through [Delete_access failure marker](#delete_access-failure-marker). |
| `cdc_stream_down=true` (`pubsub: stream has not recovered, reconnecting`) | 12 or more consecutive reconnects received nothing from Salesforce; CDC is not processing. The adapter keeps retrying. | Check the logged `error` (credentials, Salesforce availability, network). Once the stream recovers, the cursor resumes from the last save; if the outage passed 72 hours, expect `cdc_replay_cursor_expired=true` next. |
| `cdc: skipping record with non-normalizable SFID` | A malformed record ID was dropped. | Investigate the source event; reindex if the record is legitimate. |
| `cdc: <reader> not wired` | A batch reader dependency is missing (misconfiguration). | Fix wiring; `/admin/reindex` to repair the gap. |
| `cdc: Salesforce API quota threshold reached — skipping upsert fetch; use /admin/reindex to repair` | Usage ≥ `CDC_QUOTA_SKIP_THRESHOLD` even after an active refresh attempt; the batch's records were queued to `cdc-repair`. | `POST /admin/reindex {"type":"<type>","cdc_repair":true}` once quota headroom returns — see [CDC Quota-Repair Drain](./backfill-reindex.md#cdc-quota-repair-drain). |
| `cdc: quota refresh failed; evaluating last known reading` | The active `/limits` refresh request itself failed (network/auth); the guard fell back to the last known reading. | Transient; if persistent, check Salesforce connectivity/credentials. |
| `cdc: no repair target mapping for entity — skipped records not queued` | A skipped entity has no `reindexTypeForCDCEntity` mapping (should not occur — every dispatched entity is mapped). | Investigate; treat as a bug if seen. |
| `cdc: repair-queue write failed for skipped records — recover from these IDs` | `PutPending` failed for some skipped IDs; the cursor advanced anyway (durability of the queue is best-effort). | Manually re-drive the listed `failed_ids` via a targeted `/admin/reindex` for the logged `reindex_type` once the KV write path is healthy. |
| `cdc: b2b_org delete_access publish failed for uid …` / `cdc: project_membership delete_access publish failed for uid …` | A genuine-delete's `delete_access` publish failed; the UID was queued to `cdc-repair` under the delete-specific type (or logged separately if that write also failed — see below). | Follow the fail-closed Salesforce state check in [Delete_access failure marker](#delete_access-failure-marker) before any manual replay. Not repairable via `/admin/reindex`. |
| `cdc: failed to record delete_access failure for manual recovery — holding replay cursor` | The delete-specific repair marker write itself failed after all retries; the UID has no durable record at all. | Recover the UID from this log line, but apply the same fresh Salesforce state check before replaying. The cursor is held (next row). |
| `cdc: authorization change incomplete — retrying event before advancing` | A purge has no durable marker, or a restored access set was not completely rebuilt and confirmed. The consumer retries that event without consuming a later one. | Repair the dependency named by the accompanying error; retry resumes automatically. |
| `cdc: restored project_membership has no authoritative structural reference` | Salesforce lacks the membership's Account or project association, or the project slug is definitively unknown. Available references were restored, but the missing authorization edge cannot be rebuilt and the cursor advanced to avoid a permanent channel stall. | Correct the Salesforce association or onboard the project, then re-trigger an Asset update; the log includes `publish_failed_for_backfill_repair=true`. |
| `cdc: failed to read org settings for restored org — principals remain locked out` / `cdc: failed to batch-read current key_contacts for restored memberships — contacts remain locked out` | The **source** of the restore could not be read, so no grants were rebuilt (and none were withdrawn). | Fix the `org-settings` KV or Salesforce key-contact query dependency; the held event retries automatically while the process remains alive. If restart recovery is required, use the full entity-specific procedure under [Delete_access failure marker](#delete_access-failure-marker), not an ordinary update. |
| `key_contact FGA member_put publish failed` or a structural restore publish error | The source was read but a restore publish failed. Remaining independent publishes are still attempted. | Fix NATS delivery; the same event retries automatically. |
| `cdc: Salesforce API quota threshold reached: skipping delete sibling prefetch` | Quota pressure gated the `Project_Role__c` delete path's sibling recheck (see [Quota-gated key_contact delete recheck](#quota-gated-key_contact-delete-recheck)); every unsettled delete in the batch holds the replay cursor instead of advancing. | Wait for quota headroom to return (passive or active refresh); no manual repair needed, the held event retries automatically. |
| `fga_remove_raced_possible_lost_grant=true` | A reassert or repair `member_put` (or its flush) published to settle a race or a justified `PendingRevoke` marker failed. The caller's retry address (index entry or marker) is preserved. | Retried automatically on the next touch of that record; if persistent, check NATS delivery. |
| `fga_repair_unverified_possible_dangling_tuple=true` | The live re-verification read after a different-UID regrant race repair failed, so the repaired tuple's justification could not be confirmed. | Retried automatically; if persistent, check the sibling-lister dependency (Salesforce/NATS). |

---

## Kubernetes Deployment

The consumer runs as a **separate Deployment** (`charts/lfx-v2-member-service/templates/deployment-consumer.yaml`, gated by `consumer.enabled`):

- **`replicas: 1` + `strategy: Recreate`** — guarantees at most one active consumer at any time. The replay cursor is a single unsharded value; a second consumer would double-process. No application-level lease is used.
- **Liveness probe** hits `GET /livez`, which **always returns 200 while the process is alive** (`cmd/member-api/main.go`) — it does not inspect stream state, so a hung gRPC stream does not trip it directly. Instead, `Run`'s goroutine `defer cancel()` makes an unrecoverable stream failure (or an exited `Run` loop) unblock the shutdown path and exit the process; Kubernetes then restarts the pod. `/livez` deliberately avoids returning 503 on context-cancel so the probe cannot restart the pod before the final replay cursor is committed.
- **Graceful shutdown** — SIGTERM cancels the context; the consumer commits its final cursor within the graceful window before exiting.

---

## Configuration

Consumer-mode environment variables (read only when `RUN_MODE=consumer`):

| Variable | Description | Default | Required |
|---|---|---|---|
| `SF_PUBSUB_ENDPOINT` | Salesforce Pub/Sub gRPC endpoint (e.g. `api.pubsub.salesforce.com:7443`) | — (fatal if empty) | Yes |
| `SF_ORG_ID` | 18-char Salesforce Org ID, sent as the `tenantid` gRPC metadata header | — (fatal if empty) | Yes |
| `SF_CDC_CHANNEL` | CDC channel/topic to subscribe to | `/data/ChangeEvents` | No |
| `CDC_QUOTA_SKIP_THRESHOLD` | Fraction of daily Salesforce REST quota (0–1) at which upsert re-fetches are skipped | `0.95` | No |
| `CDC_QUOTA_REFRESH_STALE_AFTER` | Go duration; how old a quota reading must be before the guard issues an active `/limits` refresh (also the refresh-attempt throttle window). `0` disables active refresh (passive header updates only). | `5m` | No |
| `GLOBAL_ORG_ADMIN_TEAM_NAME` | Stable platform org-admin team name | `global_org_admin` | No |
| `LF_STAFF_TEAM_NAME` | LF team granted blanket `auditor` on every `b2b_org`; the Account upsert path asserts it on every publish (chart sets `lf-staff`; unset grants nothing) | `""` | No |
| `GLOBAL_ORG_AUDITORS_TEAM_NAME` | Hand-picked `global-org-auditors` team granted blanket `auditor` on every `b2b_org` alongside `LF_STAFF_TEAM_NAME`; the Account upsert path asserts it on every publish (chart sets `global-org-auditors`; unset grants nothing) | `""` | No |
| ~~`LF_CONTRACTOR_TEAM_NAME`~~ | **No longer read.** Second blanket `auditor` team under LFXV2-3071; withdrawn in the rollback of lfx-self-serve#2157 | — | — |

Salesforce credentials (`SF_INSTANCE_URL`, `SF_CLIENT_ID`, `SF_CLIENT_SECRET`, `SF_USERNAME`, `SF_PASSWORD`, `SF_SECURITY_TOKEN`, `SF_CONSUMER_RSA_PEM`) and NATS settings are shared with API mode — see the main [README](../README.md) / [CLAUDE.md](../CLAUDE.md).

> **Channel scope:** `/data/ChangeEvents` subscribes to all CDC-enabled objects; the consumer ignores entities other than `Account`, `Asset`, and `Project_Role__c`. A narrower channel (e.g. `/data/AccountChangeEvent`) can be set via `SF_CDC_CHANNEL`.

---

## NATS Storage

The CDC consumer touches six NATS KV buckets:

| Bucket | Use by the consumer | TTL |
|---|---|---|
| `pubsub-state` | Stores the replay cursor per channel (`pubsub-replay.<channel>`). Authoritative. | none |
| `member-service-cache` | sObject cache — the consumer **evicts** entries here on each event (never writes). | no soft-TTL |
| `membership-cache` | Read/written by the injected `ProjectResolver` while resolving `project_uid` for `Asset` / `Project_Role__c` upserts — it looks up and populates `project-uid.<slug>` via `Storage.GetProjectUID` / `PutProjectUID`. The consumer also **evicts** `membership.<uid>` entries on every Asset upsert, delete, and absent-convergence (`DeleteMembership`, skipped when the evictor is nil) so `GetMemberTiers` does not keep serving pre-change tier/status, and **evicts** grouped `key-contacts.<membership_uid>` entries on every `Project_Role__c` upsert and delete (`DeleteKeyContactsForMembership`, also nil-skippable) so the member-tiers eligibility revalidation does not keep passing deactivated, reassigned, or deleted contacts; both read-through caches use revision-conditional write-backs that keep an in-flight fetch from undoing an eviction. | 6 h stale / 23 h expire |
| `org-settings` | Read/written when a **registered** key contact upsert succeeds `project_uid` resolution: `processKeyContact` calls `AddPrincipal` (`SuppressNotification: true`), which reads and updates the authoritative org-settings KV. Not touched on resolver failure. | none (authoritative) |
| `cdc-repair` | The consumer **writes** one pending marker per skipped record when the quota guard skips an upsert batch (`recordSkippedForRepair` → `PutPending`), per unconfirmed index removal on the absent and genuine-delete paths, per changed Account, and per previous parent of one, whose batch read failed (restores excepted, which hold the replay cursor), per membership owner whose Account re-check read failed, per parent whose `is_parent` refresh read failed, and per changed Account whose [stale parent links](#stale-parent-links) could not be checked or withdrawn. These, like the unconfirmed removals, are written on a detached, bounded context so a handler deadline that failed the read cannot fail the marker write. **Never read or deleted here** — `/admin/reindex {cdc_repair:true}` (a different process, the API) lists and revision-conditionally deletes markers on drain. See [CDC Quota-Repair Drain](./backfill-reindex.md#cdc-quota-repair-drain). Also holds two marker-only types (`b2b_org_delete_access` / `project_membership_delete_access`) written on a failed `delete_access` publish — see [Delete_access failure marker](#delete_access-failure-marker) below; these are **never** drained by `/admin/reindex {cdc_repair:true}` and must be listed/republished/removed manually. | none (authoritative), `history: 1` |
| `key-contact-grants` | Records the `key_contact` FGA grant published per contact (`key_contact.{sfid}` → `{membership_uid, username}`). Written on every upsert that publishes a `member_put`; read on delete to address the `member_remove`, then deleted. Writes are revision-conditional. Also written by the API and by `/admin/reindex`. | none (authoritative), `history: 1` |

> The batch record re-fetch path itself is uncached SOQL; the `membership-cache` access is the `ProjectResolver`'s slug→UID cache, and `org-settings` is touched only when `project_uid` resolution succeeds and the key contact has a known LFID (org-dashboard provisioning).

---

## Observability

Each event is processed inside an OpenTelemetry span `salesforce.cdc.process` (`SpanKindConsumer`) with attributes: `messaging.system=salesforce`, `messaging.destination.name=<channel>`, `cdc.entity`, `cdc.change_type`, `cdc.record_count`. Handler errors are recorded on the span. Each batch logs an slog line `cdc: <entity> batch published` with `upsert_count` / `absent_delete_count`.

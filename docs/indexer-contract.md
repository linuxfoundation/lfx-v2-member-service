# Indexer Contract — Member Service

This document is the authoritative reference for all data the member service sends to the indexer service, which makes resources searchable via the [query service](https://github.com/linuxfoundation/lfx-v2-query-service).

**Update this document in the same PR as any change to indexer message construction.**

---

## Resource Types

- [B2B Org](#b2b-org)
- [Project Membership](#project-membership)
- [Key Contact](#key-contact)
- [B2B Org Settings](#b2b-org-settings)
- [Org Workspace](#org-workspace)
- [Org Workspace Project](#org-workspace-project)

---

## Delete Wire Contract (all resource types)

For `action: deleted`, the indexer-service requires the message `data` field to be a plain JSON **string** holding the OpenSearch object ID — **not** a resource object. An object payload is rejected (`data must be a string (object ID) for deleted actions`) and the target document is never tombstoned, leaving a stale ("ghost") document in the query service.

This rule applies to **every** member resource type: `b2b_org`, `project_membership`, `key_contact`, `org_workspace`, and `org_workspace_project`. The object ID equals each type's `IndexingConfig.ObjectID`:

| Object type             | Delete `data` value                         |
|-------------------------|---------------------------------------------|
| `b2b_org`               | `org.UID`                                    |
| `project_membership`    | `pm.UID`                                     |
| `key_contact`           | `kc.UID`                                     |
| `org_workspace`         | `workspace.UID`                             |
| `org_workspace_project` | `"{workspaceUID}:{projectUID}"` (composite) |

Implementation: the five resource publishers listed above (`b2b_org`, `project_membership`, `key_contact`, `org_workspace`, `org_workspace_project`) each route through a per-resource `build<Type>IndexerInput(x, action)` helper. For `b2b_org`, `project_membership`, and `key_contact` the helper delegates to the shared `buildIndexerInput` utility; workspace and workspace-project publishers apply the same branching directly. In all cases the helper returns the bare UID string on `ActionDeleted` and the struct/view on create/update. The helper returns a raw Go string — `json.Marshal` then emits `{"data":"uid"}`; do not pre-quote the UID.

> **Endpoint delete safety:** HTTP delete endpoints publish indexer/FGA cleanup only after the source record has been fetched, verified against the path parent, and deleted from the source store. If the source record is already missing or the child ID belongs under a different parent, the endpoint returns 404 and publishes no cleanup from path params. This avoids tombstoning a real document or FGA tuple owned by another membership/org. Repair for stale orphaned documents remains CDC replay, `/admin/reindex`, or an operational cleanup with authoritative ownership evidence.
>
> **Carve-out: settling an unrelated stale pair.** `DELETE /project_memberships/{membership_uid}/key_contacts/{uid}` can additionally revoke a *different* `{membership, username}` pair before the Salesforce delete, when `key-contact-grants` shows the deleting record's own entry pointing at a stale pair left over from an earlier failed reparent/rename. This does not violate the property above: it is not this record's own cleanup (that still runs only after the delete, per the rule), the sibling scan for that stale pair already excludes the record being deleted by UID regardless of ordering, and the settlement must block the delete so a failure preserves the only remaining retry address (this record's index entry) for the client's retry: deleting the record first would leave that stale pair with no address at all. See [fga-contract.md](./fga-contract.md)'s sibling-aware revoke callout.

---

## Transient Logo URL Suppression (`b2b_org`, `project_membership`, `key_contact`)

Logo uploads (`POST /b2b_orgs/{uid}/logo`) stage the uploaded bytes at a short-lived **scratch** object key before promoting them to the durable shared key. Scratch objects are deleted as soon as the upload completes, so a scratch URL that reaches OpenSearch becomes a permanently broken image. To prevent that, every publisher that carries a logo URL classifies it with `isScratchLogoURL` and suppresses transient values before building the indexer message.

**Classifier (`internal/service/messaging.go` — `isScratchLogoURL`).** It **fails closed**: with no valid configured CDN host there is no way to tell our scratch space from an unrelated site using the same path shape, and a false positive would suppress a legitimate record's publish on every retry. A URL is transient only when *all* hold:

1. `CDN_URL_PREFIX` is set and parses to a non-empty host. If it is unset or unparseable, nothing is classified as transient — the processes without that config (CDC consumer, backfill) never mint scratch URLs, and the upload path never publishes one.
2. The URL parses as absolute with scheme `http` or `https` and a non-empty host that matches the CDN host case-insensitively.
3. Its path, with the leading `/` trimmed, matches `^org-logos-public-scratch/[^/]+/[^/]+$` — the exact top-level scratch prefix, not a substring match anywhere in the path. Scratch keys carry no file extension; like the shared key, Content-Type lives on the object.

**Behavior per resource type** (applied only when `action != deleted`; delete messages carry a bare UID string and no logo field):

| Object type            | Field                       | Behavior when transient                                                      |
|------------------------|-----------------------------|------------------------------------------------------------------------------|
| `b2b_org`              | `logo_url`                  | **Publish skipped entirely** — the whole message is dropped                   |
| `b2b_org`              | `parent_detail.logo_url`    | Published, with `parent_detail.logo_url` omitted from the copied `parent_detail` |
| `project_membership`   | `company_logo_url`          | Published, with `company_logo_url` cleared                                    |
| `key_contact`          | `company_logo_url`          | Published, with `company_logo_url` cleared                                    |

Suppression mutates a **shallow copy** of the record (and of `parent_detail`), never the caller's struct, so the in-memory/cached record is unaffected.

**Recovery.** A skipped or stripped publish is logged at `warn` with `publish_failed_for_backfill_repair=true` and is self-healing: promotion commits the durable versioned URL (`https://{cdn}/b2b_org_logos/{uid}?v={nanos}`) to Salesforce, and the subsequent publish (or CDC replay / `/admin/reindex`) carries the durable value. Suppression is therefore a transient-state filter, not data loss.

**Publish ordering on the upload path.** The upload endpoint itself never publishes an unbacked URL: it persists the durable URL with `UpdateWithoutPublish`, promotes the bytes onto the shared key, and only then calls `PublishOrgUpdated`. A promotion that cannot be completed rolls the field back — also unpublished — so indexer/FGA consumers observe either the previous logo or the new one, never an intermediate state. The suppression rules above therefore act as defense in depth for records arriving from other paths (CDC, reindex).

**Recoverable pending promotions.** The scratch key is `org-logos-public-scratch/{uid}/{v}`, where `{v}` is the cache-busting token of the URL committed to Salesforce, and the scratch object is deleted only once the outcome is unambiguous (promoted, superseded by another upload, demonstrably uncommitted, or rolled back). So if the process dies — or Salesforce's PATCH lands but its re-fetch fails — between the commit and the promotion, the persisted `Logo_URL__c` alone identifies the object holding the pending bytes, and re-running the upload (or promoting that key) completes it. An ambiguous PATCH outcome is reconciled by re-reading the record rather than assumed uncommitted.

---

## B2B Org

**Object type:** `b2b_org`

**NATS subject:** `lfx.index.b2b_org`

**Source struct:** `internal/domain/model/b2b_org.go` — `B2BOrg`

**Indexed on:** create, update, delete of a B2B org — via HTTP write endpoints, CDC (`AccountChangeEvent`), and `/admin/reindex`.

### Data Schema

| Field                 | Type                | Description                                                                                                                                                  |
|-----------------------|---------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `uid`                 | string              | B2B org unique identifier                                                                                                                                    |
| `name`                | string              | Organization display name                                                                                                                                    |
| `description`         | string (optional)   | Free-text description                                                                                                                                        |
| `phone`               | string (optional)   | Contact phone number                                                                                                                                         |
| `website`             | string (optional)   | Website URL                                                                                                                                                  |
| `primary_domain`      | string (optional)   | Canonical primary domain                                                                                                                                     |
| `domain_aliases`      | []string (optional) | Additional normalized domains                                                                                                                                |
| `logo_url`            | string (optional)   | Logo image URL. A transient scratch URL suppresses the whole publish — see [Transient Logo URL Suppression](#transient-logo-url-suppression-b2b_org-project_membership-key_contact) |
| `industry`            | string (optional)   | Industry classification                                                                                                                                      |
| `sector`              | string (optional)   | Sector classification                                                                                                                                        |
| `crunch_base_url`     | string (optional)   | CrunchBase profile URL                                                                                                                                       |
| `number_of_employees` | int64 (optional)    | Employee count                                                                                                                                               |
| `status`              | string (optional)   | LF membership status                                                                                                                                         |
| `is_member`           | bool                | Whether the org is an active LF member                                                                                                                       |
| `slug`                | string (optional)   | Lowercase URL slug derived from `name` by `model.Slugify` (spec 050 DR-007: accent-fold, lowercase, `[^a-z0-9]+`→`-`, trim, word-boundary cut at 50) — the organization's identity in Org Lens addresses (`/org/{slug}/…`, lfx-self-serve#2570). Omitted when the name yields no usable slug (the UI then addresses the org by `uid`). Not a Salesforce field; not stored; changes when the name changes. |
| `parent_uid`          | string (optional)   | UID of the parent org                                                                                                                                        |
| `parent_detail`       | object (optional)   | Denormalized parent info: `uid`, `name`, `logo_url`                                                                                                          |
| `is_parent`           | bool (optional)     | `true` when this org has at least one direct eligible child (any Account holding a non-deleted Membership Asset, or a Company Account when `B2B_ORG_INCLUDE_COMPANY_ALL_ACCOUNTS=true`). Omitted when false. To retrieve children, query the index for `parent_uid = <this uid>`. |
| `created_at`          | timestamp           | Creation time (RFC3339)                                                                                                                                      |
| `updated_at`          | timestamp           | Last update time (RFC3339)                                                                                                                                   |

### Tags

| Tag Format                 | Example                           | Purpose                           |
|----------------------------|-----------------------------------|-----------------------------------|
| `{uid}`                    | `0012M00002qnukOQAQ`              | Direct lookup by UID              |
| `b2b_org_uid:{uid}`        | `b2b_org_uid:0012M00002qnukOQAQ`  | Find orgs by UID                  |
| `parent_b2b_org_uid:{uid}` | `parent_b2b_org_uid:0014100000Te2ovAAB` | Find all children of a parent org |
| `is_member:{true\|false}`  | `is_member:true`                  | Filter by LF member status        |
| `slug:{slug}`              | `slug:google-llc`                 | Resolve an Org Lens URL slug to its org. Emitted only when `slug` is non-empty; always lowercase. Because the doc carries `access_check_relation: auditor`, a lookup by this tag through the query-service returns nothing for a caller who does not hold the org — the UI relies on that to keep slug resolution access-filtered (no unfiltered slug oracle). |

> `parent_b2b_org_uid` tag is only emitted when `parent_uid` is non-empty; `slug` tag only when `slug` is non-empty.

### Access Control (IndexingConfig)

| Field                    | Value           |
|--------------------------|-----------------|
| `access_check_object`    | `b2b_org:{uid}` |
| `access_check_relation`  | `auditor`       |
| `history_check_object`   | `b2b_org:{uid}` |
| `history_check_relation` | `auditor`       |

### Search Behavior

| Field              | Value                                                         |
|--------------------|---------------------------------------------------------------|
| `fulltext`         | `name`, `primary_domain`, `description`, `industry`, `sector`, `slug` |
| `name_and_aliases` | `name`, `primary_domain`, all `domain_aliases`, `slug`        |
| `sort_name`        | `name` (lowercased)                                           |
| `public`           | `false`                                                       |

### Parent References

| Ref                    | Condition                     |
|------------------------|-------------------------------|
| `b2b_org:{parent_uid}` | Only when `parent_uid` is set |

---

## Project Membership

**Object type:** `project_membership`

**NATS subject:** `lfx.index.project_membership`

**Source struct:** `internal/domain/model/membership.go` — `ProjectMembership`

**Indexed on:** CDC (`AssetChangeEvent`) and `/admin/reindex`.

### Data Schema

| Field               | Type               | Description                                    |
|---------------------|--------------------|------------------------------------------------|
| `uid`               | string             | Membership unique identifier                   |
| `tier_uid`          | string             | UID of the associated membership tier          |
| `project_uid`       | string             | v2 project UUID (NATS slug-resolved)           |
| `project_slug`      | string (optional)  | URL slug of the project                        |
| `b2b_org_uid`       | string (optional)  | 18-char Salesforce Account SFID of the member company |
| `status`            | string             | Membership status, e.g. `Active`               |
| `year`              | string (optional)  | Membership year, e.g. `2025`                   |
| `tier`              | string (optional)  | Tier label, e.g. `Gold`                        |
| `auto_renew`        | bool               | Whether automatic renewal is enabled           |
| `renewal_type`      | string (optional)  | Renewal cadence                                |
| `price`             | float64 (optional) | Current membership price                       |
| `annual_full_price` | float64 (optional) | Full annual list price                         |
| `payment_frequency` | string (optional)  | Payment frequency                              |
| `payment_terms`     | string (optional)  | Payment terms                                  |
| `agreement_date`    | string (optional)  | Date the membership agreement was signed       |
| `purchase_date`     | string (optional)  | Effective purchase date                        |
| `start_date`        | string (optional)  | Membership start date                          |
| `end_date`          | string (optional)  | Membership end date                            |
| `company_name`      | string             | Member company name                            |
| `company_logo_url`  | string (optional)  | Member company logo URL. Cleared when transient (see [Transient Logo URL Suppression](#transient-logo-url-suppression-b2b_org-project_membership-key_contact)). |
| `company_domain`    | string (optional)  | Member company website/domain                  |
| `tier_name`         | string (optional)  | Product name, e.g. `Gold Corporate Membership` |
| `tier_family`       | string (optional)  | Product family, e.g. `Membership`              |
| `tier_product_type` | string (optional)  | Product type                                   |
| `created_at`        | timestamp          | Creation time (RFC3339)                        |
| `updated_at`        | timestamp          | Last update time (RFC3339)                     |

### Tags

| Tag Format                     | Example                                          | Purpose                            |
|--------------------------------|--------------------------------------------------|------------------------------------|
| `{uid}`                        | `02iB0000009ABCdIAM`                             | Direct lookup by UID               |
| `project_membership_uid:{uid}` | `project_membership_uid:02iB0000009ABCdIAM`      | Find memberships by UID            |
| `project_uid:{uid}`            | `project_uid:abc-...`                            | Find all memberships for a project |
| `project_sfid:{sfid}`          | `project_sfid:a2T2M000000ABCdUAG`                | Find memberships by Salesforce project SFID |
| `b2b_org_uid:{uid}`            | `b2b_org_uid:0012M00002qnukOQAQ`                 | Find all memberships for an org    |

### Access Control (IndexingConfig)

| Field                    | Value                      |
|--------------------------|----------------------------|
| `access_check_object`    | `project_membership:{uid}` |
| `access_check_relation`  | `auditor`                  |
| `history_check_object`   | `project_membership:{uid}` |
| `history_check_relation` | `auditor`                  |

### Search Behavior

| Field              | Value                                         |
|--------------------|-----------------------------------------------|
| `fulltext`         | `company_name`, `tier_name`, `status`, `year` |
| `name_and_aliases` | `company_name`, `company_domain`              |
| `sort_name`        | `company_name` (lowercased)                   |
| `public`           | `false`                                       |

### Parent References

| Ref                     | Condition                      |
|-------------------------|--------------------------------|
| `b2b_org:{b2b_org_uid}` | Only when `b2b_org_uid` is set |
| `project:{project_uid}` | Only when `project_uid` is set |

---

## Key Contact

**Object type:** `key_contact`

**NATS subject:** `lfx.index.key_contact`

**Source struct:** `internal/domain/model/key_contact.go` — `KeyContact`

**Indexed on:** create, update, delete via `/project_memberships/{uid}/key_contacts`, CDC (`Project_Role__ChangeEvent`), and `/admin/reindex`.

### Data Schema

| Field              | Type                | Description                                                                 |
|--------------------|---------------------|-----------------------------------------------------------------------------|
| `uid`              | string              | Key contact unique identifier                                               |
| `membership_uid`   | string              | UID of the associated project membership                                    |
| `tier_uid`         | string              | UID of the associated membership tier                                       |
| `project_uid`      | string              | v2 project UUID (NATS slug-resolved)                                        |
| `project_name`     | string (optional)   | Display name of the project — also indexed in `fulltext` for keyword search |
| `project_logo_url` | string (optional)   | Logo image URL for the project                                              |
| `b2b_org_uid`      | string (optional)   | 18-char Salesforce Account SFID of the member company                       |
| `role`             | string              | Contact role, e.g. `Voting Representative`                                  |
| `status`           | string              | Role record status, e.g. `Active`                                           |
| `board_member`     | bool                | Whether this contact holds a board member role                              |
| `primary_contact`  | bool                | Whether this is the primary contact for the membership                      |
| `first_name`       | string              | Contact's first name                                                        |
| `last_name`        | string              | Contact's last name                                                         |
| `title`            | string (optional)   | Contact's job title                                                         |
| `email`            | string (optional)   | Primary email address                                                       |
| `username`         | string (optional)   | Resolved LFID username                                                      |
| `emails`           | []string (optional) | Full list of email addresses                                                |
| `company_name`     | string              | Member company name                                                         |
| `company_logo_url` | string (optional)   | Member company logo URL. Cleared when transient (see [Transient Logo URL Suppression](#transient-logo-url-suppression-b2b_org-project_membership-key_contact)). |
| `company_domain`   | string (optional)   | Member company website/domain                                               |
| `created_at`       | timestamp           | Creation time (RFC3339)                                                     |
| `updated_at`       | timestamp           | Last update time (RFC3339)                                                  |

### Tags

| Tag Format                     | Example                                     | Purpose                            |
|--------------------------------|---------------------------------------------|------------------------------------|
| `{uid}`                        | `a0K2M000000ABCdUAG`                        | Direct lookup by UID               |
| `key_contact_uid:{uid}`        | `key_contact_uid:a0K2M000000ABCdUAG`        | Find contacts by UID               |
| `project_membership_uid:{uid}` | `project_membership_uid:02iB0000009ABCdIAM` | Find all contacts for a membership |
| `project_uid:{uid}`            | `project_uid:abc-...`                       | Find all contacts for a project    |
| `project_sfid:{sfid}`          | `project_sfid:a2T2M000000ABCdUAG`           | Find contacts by Salesforce project SFID |
| `b2b_org_uid:{uid}`            | `b2b_org_uid:0012M00002qnukOQAQ`            | Find all contacts for an org       |
| `role:{value}`                 | `role:Voting Representative`                | Filter contacts by role            |
| `status:{value}`               | `status:Active`                             | Filter contacts by status          |

> `project_sfid`, `role`, and `status` tags are only emitted when non-empty.

### Access Control (IndexingConfig)

| Field                    | Value                                 |
|--------------------------|---------------------------------------|
| `access_check_object`    | `project_membership:{membership_uid}` |
| `access_check_relation`  | `auditor`                             |
| `history_check_object`   | `project_membership:{membership_uid}` |
| `history_check_relation` | `auditor`                             |

### Search Behavior

| Field              | Value                                                                      |
|--------------------|----------------------------------------------------------------------------|
| `fulltext`         | `first_name`, `last_name`, `email`, `role`, `company_name`, `project_name` |
| `name_and_aliases` | Full name, `email`                                                         |
| `sort_name`        | `last_name first_name` (lowercased)                                        |
| `public`           | `false`                                                                    |
| `contacts`         | `[{lfx_principal: uid, name: full_name, emails: [...]}]`                   |

### Parent References

| Ref                                   | Condition                         |
|---------------------------------------|-----------------------------------|
| `b2b_org:{b2b_org_uid}`               | Only when `b2b_org_uid` is set    |
| `project:{project_uid}`               | Only when `project_uid` is set    |
| `project_membership:{membership_uid}` | Only when `membership_uid` is set |

---

## B2B Org Settings

**Object type:** `b2b_org_settings`

**NATS subject:** `lfx.index.b2b_org_settings`

**Source struct:** `internal/service/messaging.go` — `b2bOrgSettingsIndexerView` (adapter view; canonical state is `model.B2BOrgSettings` in the `org-settings` KV bucket)

**Trigger:** Any write that mutates org settings — `PUT /b2b_orgs/{uid}/settings`, `POST/PUT/DELETE /b2b_orgs/{uid}/settings/users`, or `invite_accepted` promotion — or `POST /admin/reindex` with `types=["b2b_org_settings"]` (backfill). The doc exists only when at least one principal has been written.

**Action mapping:** `ActionCreated` on first write (when no prior KV record exists); `ActionUpdated` on all subsequent writes.

**Note:** `ObjectID` equals the parent org UID (not a separate settings UID) so a single point-lookup retrieves both the org doc and the settings doc. Callers filter by `object_type=b2b_org_settings`.

### Payload Fields

Flat `members[]` array — role is a first-class field on each entry. Both accepted and pending entries are included; revoked and expired are excluded.

| Field        | Example value                                                |
|--------------|--------------------------------------------------------------|
| `uid`        | `0012M00002qnukOQAQ`                                                  |
| `members`    | `[{username, email, name, avatar, role, invite_status, updated_at}]`  |
| `created_at` | `2026-01-15T10:00:00Z`                                                |
| `updated_at` | `2026-05-20T14:30:00Z`                                                |

Per-member entry shape:

| Field           | Example value          | Notes                                                                 |
|-----------------|------------------------|-----------------------------------------------------------------------|
| `username`      | `<lfid>`               | Absent for pending invites                                            |
| `email`         | `user@example.org`     | Always present                                                        |
| `name`          | `Display Name`         | Optional                                                              |
| `avatar`        | `https://…/<lfid>.png` | Optional; Auth0 `user_metadata.picture`, enriched at write-time/backfill; omitted when none |
| `role`          | `writer`               | `"writer"` or `"auditor"`; writer takes precedence if user holds both |
| `invite_status` | `accepted`             | `accepted`, `pending`                                                 |
| `updated_at`    | `2026-01-15T10:00:00Z` | Last modification to this membership row                              |

### Tags

| Tag                   | Condition                                                                      |
|-----------------------|--------------------------------------------------------------------------------|
| `{uid}`               | Always — bare org UID for direct lookup                                        |
| `b2b_org_uid:{uid}`   | Always — prefixed org UID; same tag as the `b2b_org` doc for cross-type lookup |
| `has_writers`         | ≥1 writer with `invite_status=accepted`                                        |
| `has_auditors`        | ≥1 auditor with `invite_status=accepted`                                       |
| `has_pending_invites` | ≥1 entry (writer or auditor) with `invite_status=pending`                      |
| `writer:{username}`   | One tag per accepted writer with a non-empty LFID username                     |
| `auditor:{username}`  | One tag per accepted auditor with a non-empty LFID username                    |
| `member:{username}`   | One tag per accepted user — role-agnostic union, deduped across writer+auditor |

> Revoked and expired entries do not trigger any tag — they are audit-trail data, not actionable state.
> Pending users (no username) are included in `members[]` but produce no `writer:`, `auditor:`, or `member:` tags.

### Query Patterns

**"Which orgs is user X a member of?" (role-agnostic)**
```
GET /query/resources?v=1&type=b2b_org_settings&tags=member:{username}
```
Returns one doc per org where the user is an accepted writer or auditor. Each doc contains `data.uid` (the org UID) and the full `data.members[]` array. The `member:` tag covers both roles so a single call suffices.

**"Which orgs is user X a writer on?" (role-specific)**
```
GET /query/resources?v=1&type=b2b_org_settings&tags=writer:{username}
```

**"Which orgs is user X an auditor on?" (role-specific)**
```
GET /query/resources?v=1&type=b2b_org_settings&tags=auditor:{username}
```

**"How many orgs does user X belong to?"**
```
GET /query/resources/count?type=b2b_org_settings&tags=member:{username}
```
Returns `{"count": N, "has_more": false}`. `has_more` is true when the result exceeds the aggregation bucket limit.

**"Who has access to org Y?"**
```
GET /query/resources?v=1&type=b2b_org_settings&object_id={org_uid}
```
Returns the single settings doc for that org with the full `members[]` roster.

> All queries are enforced by an FGA `auditor` check on `b2b_org:{uid}` — only the calling user's accessible orgs are returned regardless of filter.
> Tag values containing `:` or `|` must be URL-encoded in query strings: `:` → `%3A`, `|` → `%7C`.

### Access / History Check

| Field                    | Value                                                                      |
|--------------------------|----------------------------------------------------------------------------|
| `access_check_object`    | `b2b_org:{uid}` (parent, not self — settings has no separate FGA type)     |
| `access_check_relation`  | `auditor`                                                                  |
| `history_check_object`   | `b2b_org:{uid}`                                                            |
| `history_check_relation` | `writer` (history = write-side concern; matches project-service precedent) |

### Name and Aliases / Fulltext

| Field              | Contents                                                                                                         |
|--------------------|------------------------------------------------------------------------------------------------------------------|
| `name_and_aliases` | `[org.Name, org.PrimaryDomain, ...org.DomainAliases]` — domain typeahead works even with no writers configured   |
| `fulltext`         | Accepted writers/auditors: `Name + Email`. Pending entries: `Email + Name-if-present`. Revoked/expired excluded. |
| `sort_name`        | `lower(org.Name)`                                                                                                |

### Parent References

| Ref                    | Condition                          |
|------------------------|------------------------------------|
| `b2b_org:{uid}`        | Always (self-ref for point-lookup) |
| `b2b_org:{parent_uid}` | Only when `parent_uid` is set      |

---

## Org Workspace

**Object type:** `org_workspace`

**NATS subject:** `lfx.index.org_workspace`

**Source struct:** `internal/domain/model/workspace.go` — `Workspace` (metadata only; project associations are indexed separately as `org_workspace_project` documents)

**Trigger:** Any write that creates, updates, or deletes workspace metadata — `POST /b2b_orgs/{uid}/workspaces`, `PUT /b2b_orgs/{uid}/workspaces/{workspace_uid}`, `DELETE /b2b_orgs/{uid}/workspaces/{workspace_uid}`. Project add/remove operations do **not** trigger this subject.

**Note:** `ObjectID` equals the workspace UID (`workspace.UID`). Each workspace is a separate indexed document. The org UID is represented via tags (`b2b_org_uid:{orgUID}`) and parent references.

### Payload Fields

The indexed view is the `Workspace` metadata struct (no projects list).

| Field        | Type      | Description                                        |
|--------------|-----------|----------------------------------------------------|
| `uid`        | string    | Workspace unique identifier (UUID)                 |
| `name`       | string    | Workspace display name (unique within the org)     |
| `created_by` | string    | Principal who created the workspace                |
| `updated_by` | string    | Principal who last modified the workspace          |
| `created_at` | timestamp | Creation time (RFC3339)                            |
| `updated_at` | timestamp | Last update time (RFC3339)                         |

### Tags

| Tag Format                    | Example                                | Purpose                            |
|-------------------------------|----------------------------------------|------------------------------------|
| `{uid}`                       | `550e8400-e29b-41d4-a716-446655440000` | Direct lookup by workspace UID     |
| `b2b_org_workspace_uid:{uid}` | `b2b_org_workspace_uid:550e8400-...`   | Find workspaces by UID             |
| `b2b_org_uid:{orgUID}`        | `b2b_org_uid:0012M00002qnukOQAQ`       | Find all workspaces for an org     |

### Access Control (IndexingConfig)

| Field                    | Value                                                                     |
|--------------------------|---------------------------------------------------------------------------|
| `access_check_object`    | `b2b_org:{orgUID}` (parent — workspaces have no separate FGA object type) |
| `access_check_relation`  | `auditor`                                                                 |
| `history_check_object`   | `b2b_org:{orgUID}`                                                        |
| `history_check_relation` | `writer`                                                                  |

### Search Behavior

| Field      | Contents           |
|------------|--------------------|
| `fulltext` | `workspace.Name`   |

### Parent References

| Ref                | Condition |
|--------------------|-----------|
| `b2b_org:{orgUID}` | Always    |

### Query Patterns

**"Which workspaces does org X have?"**
```
GET /query/resources?v=1&type=org_workspace&tags=b2b_org_uid:{orgUID}
```

> All queries are enforced by an FGA `auditor` check on `b2b_org:{uid}`.

---

## Org Workspace Project

**Object type:** `org_workspace_project`

**NATS subject:** `lfx.index.org_workspace_project`

**Source struct:** `internal/domain/model/workspace.go` — `WorkspaceProject` (one document per workspace-project association)

**Trigger:** Any write that adds or removes a project from a workspace — `POST /b2b_orgs/{uid}/workspaces/{workspace_uid}/projects`, `POST /b2b_orgs/{uid}/workspaces/{workspace_uid}/projects/bulk`, `DELETE /b2b_orgs/{uid}/workspaces/{workspace_uid}/projects/{project_uid}`. Also triggered on workspace delete (cascade: one delete event per former association).

**Note:** `ObjectID` is `"{workspaceUID}:{projectUID}"` (composite key, see `WorkspaceProject.AssociationID`). The separator is a colon: this value is used as the OpenSearch document `_id`, and a slash would be read as an extra URL path segment on the index request — the OpenSearch client does not escape it — so the write fails with 400. Each association is a separate indexed document.

**Identifier model:** The caller supplies `project_slug` (its own identifier — for example, an Org Lens project slug) and an optional `project_name`. Member-service generates `project_uid` as a UUID — the association's own primary key, stable for indexing and the key used to delete the association. The write path does not validate the slug against a project catalog or resolve it to a v2 project UUID; the consumer that supplied the slug owns any catalog lookup and hydration on read. There is no Salesforce enrichment, so `project_sfid` is not part of this contract.

### Payload Fields

| Field                   | Type      | Description                                                |
|-------------------------|-----------|------------------------------------------------------------|
| `b2b_org_uid`           | string    | Org UID (owner of the workspace)                           |
| `b2b_org_workspace_uid` | string    | Workspace UID                                              |
| `project_uid`           | string    | Association primary key — a UUID generated by member-service; stable for indexing and is the delete key |
| `project_slug`          | string    | Caller-owned project identifier supplied on add (e.g. an Org Lens project slug) |
| `project_name`          | string (optional) | Human-readable project name supplied on add; indexed in `fulltext`/`sort_name` for search |
| `created_by`            | string    | Principal who added the project to this workspace          |
| `updated_by`            | string    | Principal who last updated this association                |
| `created_at`            | timestamp | Time the project was added (RFC3339)                       |
| `updated_at`            | timestamp | Time this association was last updated (RFC3339)           |
| `collection_updated_at` | timestamp | `WorkspaceProjects.UpdatedAt` — last time any association in this workspace changed |

### Tags

| Tag Format                          | Example                                | Purpose                                            |
|-------------------------------------|----------------------------------------|----------------------------------------------------|
| `{workspaceUID}/{projectUID}`       | `550e8400-.../a1b2c3d4-...`            | Direct lookup by association (composite key); `{projectUID}` is the generated association UUID |
| `b2b_org_uid:{orgUID}`              | `b2b_org_uid:0012M00002qnukOQAQ`       | Find all associations for an org                   |
| `b2b_org_workspace_uid:{wsUID}`     | `b2b_org_workspace_uid:550e8400-...`   | Find all projects in a workspace                   |
| `project_uid:{projectUID}`          | `project_uid:a1b2c3d4-...`             | Find an association by its generated UUID          |
| `project_slug:{slug}`               | `project_slug:kubernetes`              | Find all workspaces containing a project by its caller-supplied slug |

> The bare compound lookup tag keeps the `/` separator (`{workspaceUID}/{projectUID}`). It is a tag value, not a URL path, so it is unaffected by the document `_id` escaping constraint that makes the `ObjectID` use a colon.

### Access Control (IndexingConfig)

| Field                    | Value                                                                     |
|--------------------------|---------------------------------------------------------------------------|
| `access_check_object`    | `b2b_org:{orgUID}` (parent — associations have no separate FGA object type)|
| `access_check_relation`  | `auditor`                                                                 |
| `history_check_object`   | `b2b_org:{orgUID}`                                                        |
| `history_check_relation` | `writer`                                                                  |

### Search Behavior

| Field            | Contents                                     |
|------------------|----------------------------------------------|
| `sort_name`      | `strings.ToLower(projectName)`               |
| `name_aliases`   | `[projectName]`                              |
| `fulltext`       | `projectName + " " + projectSlug`            |

> `project_slug` is always present (caller-supplied); `project_name` is optional. When the caller omits `project_name`, `sort_name` and the name portion of `fulltext` are empty for that association, but slug keyword search still works. Lookup by the generated UUID uses the `project_uid:` tag, and lookup by caller slug uses the `project_slug:` tag.

### Parent References

| Ref                          | Condition |
|------------------------------|-----------|
| `org_workspace:{wsUID}`      | Always    |
| `b2b_org:{orgUID}`           | Always    |

### Query Patterns

**"Which projects are in workspace W?"**
```
GET /query/resources?v=1&type=org_workspace_project&tags=b2b_org_workspace_uid:{wsUID}
```

**"Which workspaces contain project Y?"**
```
GET /query/resources?v=1&type=org_workspace_project&tags=project_uid:{projectUID}
```

> All queries are enforced by an FGA `auditor` check on `b2b_org:{uid}`.

---

## NATS RPC Endpoints

Inbound request/reply subjects handled by this service (see `README.md` and
`references/nats-messaging.md` for full payload shapes):

| Subject | Purpose |
| --- | --- |
| `lfx.member.project-id-map.lookup` | Resolve v2 project UID → Salesforce `Project__c.Id` |
| `lfx.member.b2b_org_lookup` | Validate `b2b_org` id → canonical 18-char Account SFID, company name, logo URL and email domains |

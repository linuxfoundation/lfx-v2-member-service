// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fgaconstants "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/infrastructure/mock"
	natsinf "github.com/linuxfoundation/lfx-v2-member-service/internal/infrastructure/nats"
	svc "github.com/linuxfoundation/lfx-v2-member-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/constants"
	pkgerrors "github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/sfuuid"
)

// sfid returns a deterministic canonical 18-char Salesforce test ID from a
// human-readable label. Non-alnum chars are stripped and lowercased, the body
// is right-padded with '0' to 15 chars, and the suffix is computed by
// sfuuid.Salesforce15To18 — the same production function used at runtime.
func sfid(label string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(label) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 15 {
		s = s[:15]
	}
	s += strings.Repeat("0", 15-len(s))
	id, _ := sfuuid.Salesforce15To18(s)
	return id
}

// ── In-process stubs ──────────────────────────────────────────────────────────

// fakeCDCSubscriber feeds a fixed slice of events then closes the channel.
type fakeCDCSubscriber struct {
	events []model.CDCEvent
}

func (f *fakeCDCSubscriber) Subscribe(_ context.Context, _ string, _ []byte, _ port.ReplayStore) (<-chan model.CDCEvent, error) {
	ch := make(chan model.CDCEvent, len(f.events))
	for _, e := range f.events {
		ch <- e
	}
	close(ch)
	return ch, nil
}

// errCDCSubscriber always returns an error from Subscribe.
type errCDCSubscriber struct{ err error }

func (e *errCDCSubscriber) Subscribe(_ context.Context, _ string, _ []byte, _ port.ReplayStore) (<-chan model.CDCEvent, error) {
	return nil, e.err
}

// fakeReplayStore records the last saved replay ID (commit-after-process check).
type fakeReplayStore struct {
	saved    []byte
	savedAll [][]byte // every Save call, in order
	loadErr  error
	saveErr  error
}

func (r *fakeReplayStore) Load(_ context.Context, _ string) ([]byte, error) {
	return nil, r.loadErr
}
func (r *fakeReplayStore) Save(_ context.Context, _ string, id []byte) error {
	if r.saveErr != nil {
		return r.saveErr
	}
	r.saved = id
	r.savedAll = append(r.savedAll, id)
	return nil
}
func (r *fakeReplayStore) Reset(_ context.Context, _ string, _ []byte) (time.Time, error) {
	r.saved = nil
	return time.Time{}, nil
}

func requireAuthorizationRetry(
	t *testing.T,
	consumer *svc.CDCConsumer,
	channel string,
	replay *fakeReplayStore,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, consumer.Run(ctx, channel, replay), context.DeadlineExceeded)
	assert.Empty(t, replay.savedAll)
}

// reparentingB2BOrgReader returns different results for GetB2BOrg on successive
// calls: first call returns the pre-change record (old parent), subsequent
// calls return the post-change record (new parent). This simulates the consumer
// reading the cached old state before eviction and then re-fetching from
// Salesforce after eviction.
type reparentingB2BOrgReader struct {
	calls    int
	preOrg   *model.B2BOrg // returned on call 0 (before eviction)
	postOrg  *model.B2BOrg // returned on call 1+ (after eviction)
	children map[string][]string
}

func (r *reparentingB2BOrgReader) GetB2BOrg(_ context.Context, _ string) (*model.B2BOrg, error) {
	defer func() { r.calls++ }()
	if r.calls == 0 {
		return r.preOrg, nil
	}
	return r.postOrg, nil
}
func (r *reparentingB2BOrgReader) FetchChildUIDsByParentUID(_ context.Context, parentUID string) ([]string, error) {
	if r.children != nil {
		return r.children[parentUID], nil
	}
	return nil, nil
}
func (r *reparentingB2BOrgReader) FetchChildUIDsByParentUIDs(_ context.Context, _ []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}
func (r *reparentingB2BOrgReader) FindByNameOrWebsite(_ context.Context, _, _ string) (*model.B2BOrg, bool, error) {
	return nil, false, nil
}

// fakeB2BOrgReader returns a pre-seeded org.
type fakeB2BOrgReader struct {
	org            *model.B2BOrg
	children       []string
	orgErr         error
	childErr       error
	childMap       map[string][]string
	batchErr       error
	getCallCount   atomic.Int32
	batchCallCount atomic.Int32
	childCallCount atomic.Int32
}

func (r *fakeB2BOrgReader) GetB2BOrg(_ context.Context, _ string) (*model.B2BOrg, error) {
	r.getCallCount.Add(1)
	return r.org, r.orgErr
}
func (r *fakeB2BOrgReader) FetchChildUIDsByParentUID(_ context.Context, _ string) ([]string, error) {
	r.childCallCount.Add(1)
	return r.children, r.childErr
}
func (r *fakeB2BOrgReader) FetchChildUIDsByParentUIDs(_ context.Context, _ []string) (map[string][]string, error) {
	r.batchCallCount.Add(1)
	if r.childMap != nil {
		return r.childMap, r.batchErr
	}
	return map[string][]string{}, r.batchErr
}
func (r *fakeB2BOrgReader) FindByNameOrWebsite(_ context.Context, _, _ string) (*model.B2BOrg, bool, error) {
	return nil, false, nil
}

// sequencedSiblingReader returns a different contact set on each successive
// call, cycling through responses, so a test can simulate a sibling
// appearing between the batched scan (an even-indexed call) and a later live
// recheck (the next, odd-indexed call) without a real race. Cycling (rather
// than a fixed list that runs out) keeps the same scan/recheck pattern on
// every redelivery a held replay cursor triggers.
type sequencedSiblingReader struct {
	responses [][]*model.KeyContact
	calls     int
}

func (r *sequencedSiblingReader) FetchKeyContactsByAssetSFIDs(
	_ context.Context,
	assetSFIDs []string,
) (map[string][]*model.KeyContact, error) {
	idx := r.calls % len(r.responses)
	r.calls++
	contacts := r.responses[idx]
	grouped := make(map[string][]*model.KeyContact, len(assetSFIDs))
	for _, sfid := range assetSFIDs {
		grouped[sfid] = nil
	}
	for _, c := range contacts {
		grouped[c.MembershipUID] = append(grouped[c.MembershipUID], c)
	}
	return grouped, nil
}

// callRecordingSiblingReader wraps a mock.MockKeyContactsByMembershipReader
// and records the exact assetSFIDs slice passed to each individual call, so a
// test can tell one call batching several memberships together apart from
// several single-membership calls that add up to the same flat total.
type callRecordingSiblingReader struct {
	inner *mock.MockKeyContactsByMembershipReader
	calls [][]string
}

func (r *callRecordingSiblingReader) FetchKeyContactsByAssetSFIDs(
	ctx context.Context,
	assetSFIDs []string,
) (map[string][]*model.KeyContact, error) {
	r.calls = append(r.calls, slices.Clone(assetSFIDs))
	return r.inner.FetchKeyContactsByAssetSFIDs(ctx, assetSFIDs)
}

// subjectCapturingPublisher captures subjects and message payloads for
// both indexer and access publish calls.
type subjectCapturingPublisher struct {
	mu              sync.Mutex
	indexer         []string // subjects
	indexerMessages []any    // payloads, parallel to indexer
	access          []string // subjects
	accessMessages  []any    // payloads, parallel to access
	flushCount      int      // upserts never flush; key_contact delete/supersede and genuine-delete purges do (see flushErr)
	flushErr        error    // returned by every Flush call when set
	accessErr       error    // returned by every Access call when set; the call is still recorded
	indexerErr      error    // returned by every Indexer call when set; the call is still recorded

	// beforeAccess, when set, runs at the top of Access and its error is
	// returned instead of accessErr. Use it to fail a specific message rather
	// than every access publish.
	beforeAccess func(subject string, msg any) error
}

func (p *subjectCapturingPublisher) Indexer(_ context.Context, subject string, msg any, _ bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indexer = append(p.indexer, subject)
	p.indexerMessages = append(p.indexerMessages, msg)
	return p.indexerErr
}
func (p *subjectCapturingPublisher) Access(_ context.Context, subject string, msg any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.access = append(p.access, subject)
	p.accessMessages = append(p.accessMessages, msg)
	if p.beforeAccess != nil {
		return p.beforeAccess(subject, msg)
	}
	return p.accessErr
}

func (p *subjectCapturingPublisher) Flush(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushCount++
	return p.flushErr
}

// hasAccess returns true if any access call subject contains the given substring.
func (p *subjectCapturingPublisher) hasAccess(sub string) bool {
	for _, s := range p.access {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// indexerAction extracts the "action" field from the i-th indexer message by
// round-tripping through JSON. Returns "" if the message is nil or the field
// is absent.
func (p *subjectCapturingPublisher) indexerAction(i int) string {
	if i >= len(p.indexerMessages) || p.indexerMessages[i] == nil {
		return ""
	}
	b, err := json.Marshal(p.indexerMessages[i])
	if err != nil {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return ""
	}
	raw, ok := m["action"]
	if !ok {
		return ""
	}
	var action string
	_ = json.Unmarshal(raw, &action)
	return action
}

// indexerDataIsString reports whether the i-th indexer message's wire "data"
// field is a JSON string (the indexer delete contract) and returns its value.
func (p *subjectCapturingPublisher) indexerDataIsString(i int) (string, bool) {
	if i >= len(p.indexerMessages) || p.indexerMessages[i] == nil {
		return "", false
	}
	b, err := json.Marshal(p.indexerMessages[i])
	if err != nil {
		return "", false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return "", false
	}
	raw, ok := m["data"]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false // data is not a JSON string (e.g. an object)
	}
	return s, true
}

// ── Constructor helper ────────────────────────────────────────────────────────

func newTestCDCConsumer(
	subscriber port.CDCSubscriber,
	orgReader *fakeB2BOrgReader,
	invalidator *mock.MockCacheInvalidator,
	pub *subjectCapturingPublisher,
	globalOrgAdminTeamName string,
	extraOpts ...svc.CDCConsumerOption,
) *svc.CDCConsumer {
	opts := []svc.CDCConsumerOption{
		svc.WithCDCSubscriber(subscriber),
		svc.WithCDCB2BOrgReader(orgReader),
		svc.WithCDCCacheInvalidator(invalidator),
		svc.WithCDCPublisher(pub),
		svc.WithCDCGlobalOrgAdminTeamName(globalOrgAdminTeamName),
	}
	return svc.NewCDCConsumer(append(opts, extraOpts...)...)
}

// ── Account (b2b_org) tests ───────────────────────────────────────────────────

// indexerIsParent extracts data.is_parent from an indexer message captured by
// subjectCapturingPublisher. Returns false if the field is absent (omitempty).
func indexerIsParent(msg any) bool {
	b, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil {
		return false
	}
	raw, ok := envelope.Data["is_parent"]
	if !ok {
		return false
	}
	var v bool
	_ = json.Unmarshal(raw, &v)
	return v
}

// TestCDCConsumer_Account_BatchSetsIsParentFromChildUIDsBatch verifies that the
// CDC batch path calls FetchChildUIDsByParentUIDs exactly once per batch via
// b2bOrgReader and uses the result to set is_parent on each org before publishing.
func TestCDCConsumer_Account_BatchSetsIsParentFromChildUIDsBatch(t *testing.T) {
	t.Parallel()

	parentOrg := &model.B2BOrg{UID: sfid("parent-org")}
	leafOrg := &model.B2BOrg{UID: sfid("leaf-org")}

	// parentOrg has a child; leafOrg does not appear in the map → is_parent=false.
	orgReader := &fakeB2BOrgReader{
		childMap: map[string][]string{
			parentOrg.UID: {"some-child-uid"},
		},
	}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate,
				RecordIDs: []string{sfid("parent-org"), sfid("leaf-org")}, ReplayID: []byte("bp1")},
		}},
		orgReader,
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{parentOrg, leafOrg}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	// FetchChildUIDsByParentUIDs called exactly once for the whole batch — not once per org.
	assert.Equal(t, int32(1), orgReader.batchCallCount.Load(),
		"FetchChildUIDsByParentUIDs must be called once per batch, not per org")

	// Two indexer messages published (one per org).
	require.Len(t, pub.indexerMessages, 2, "both orgs must publish an indexer message")

	// Identify messages by UID rather than position (order is not guaranteed).
	var gotParentIsParent, gotLeafIsParent bool
	for _, msg := range pub.indexerMessages {
		b, _ := json.Marshal(msg)
		var env struct {
			Data struct {
				UID      string `json:"uid"`
				IsParent bool   `json:"is_parent"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &env); err != nil {
			continue
		}
		if env.Data.UID == parentOrg.UID {
			gotParentIsParent = env.Data.IsParent
		}
		if env.Data.UID == leafOrg.UID {
			gotLeafIsParent = env.Data.IsParent
		}
	}
	assert.True(t, gotParentIsParent, "parent org must have is_parent=true in indexer message")
	assert.False(t, gotLeafIsParent, "leaf org must have is_parent=false in indexer message")
}

// TestCDCConsumer_Account_BatchChildFetchError_ContinuesBatchWithFalse verifies
// that a FetchChildUIDsByParentUIDs failure is non-fatal: all orgs are still
// published with is_parent=false.
func TestCDCConsumer_Account_BatchChildFetchError_ContinuesBatchWithFalse(t *testing.T) {
	t.Parallel()

	org := &model.B2BOrg{UID: sfid("parent-would-be")}

	orgReader := &fakeB2BOrgReader{
		batchErr: errors.New("salesforce timeout"),
	}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate,
				RecordIDs: []string{sfid("parent-would-be")}, ReplayID: []byte("bp2")},
		}},
		orgReader,
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	// Batch must continue despite the error — org still published.
	require.Len(t, pub.indexerMessages, 1, "org must still be published even when FetchChildUIDsByParentUIDs fails")

	// is_parent degrades to false when the fetch fails.
	assert.False(t, indexerIsParent(pub.indexerMessages[0]),
		"is_parent must be false when FetchChildUIDsByParentUIDs errors")
}

func TestCDCConsumer_Account_Upsert_PublishesIndexerAndFGA(t *testing.T) {
	org := &model.B2BOrg{UID: sfid("org-uid-1")}
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-uid-1")}, ReplayID: []byte("r1")},
		}},
		&fakeB2BOrgReader{org: org},
		invalidator,
		pub,
		"admin-team-uid",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	replay := &fakeReplayStore{}
	err := consumer.Run(context.Background(), "/data/AccountChangeEvent", replay)
	require.NoError(t, err)

	assert.NotEmpty(t, pub.indexer, "indexer must be published on account upsert")
	assert.NotEmpty(t, pub.access, "FGA access must be published on account upsert")
	assert.Equal(t, 1, invalidator.B2BOrgCalls, "cache must be invalidated once")
	assert.Equal(t, []byte("r1"), replay.saved, "replay cursor must be committed")
}

func TestCDCConsumer_Account_Upsert_PassesGlobalOrgAdminTeamName(t *testing.T) {
	// globalOrgAdminTeamName must reach BuildB2BOrgFGAMessage — verified indirectly:
	// if it were "" the FGA subject is still emitted; this test ensures the field
	// is wired at all (non-empty UID → message contains non-empty team reference).
	org := &model.B2BOrg{UID: sfid("org-uid-1")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-uid-1")}, ReplayID: []byte("r2")},
		}},
		&fakeB2BOrgReader{org: org},
		&mock.MockCacheInvalidator{},
		pub,
		"global-admin-team",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
	assert.NotEmpty(t, pub.access, "FGA access must be published")
}

// TestCDCConsumer_Account_Delete_AssertsNoTeamReferences pins the delete-path
// behaviour change. fga-sync preserves team subjects on relations not prefixed
// "global_", so an auditor-team reference asserted on an org that no longer
// exists is a permanent orphan on a dead object. Before this change the delete
// path re-asserted global_org_admin; asserting an auditor team would add a
// non-reapable orphan.
// TestCDCConsumer_Account_Delete_AssertsNoTeamReferences guards the original
// concern — a delete must not write non-global team references that nothing
// can reap — now that the delete path sends delete_access instead of
// update_access.
// Asserting the absence of any update_access is the stronger form of the old
// per-field checks: a message that is never sent can carry no orphan reference.
func TestCDCConsumer_Account_Delete_AssertsNoTeamReferences(t *testing.T) {
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("org-uid-teams")}, ReplayID: []byte("r3t")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"global-admin-team",
		svc.WithCDCB2BOrgAuditorTeams([]string{"staff-team", "second-team"}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Zero(t, pub.updateAccessCount(),
		"a delete must not write team references onto an object that no longer exists")
	assert.Equal(t, []string{sfid("org-uid-teams")}, pub.deleteAccessUIDs(t, "b2b_org"),
		"the delete must instead withdraw the org's tuples")
}

func TestCDCConsumer_Account_Delete_PublishesIndexerAndFGA(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("org-uid-del")}, ReplayID: []byte("r3")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

	assert.NotEmpty(t, pub.indexer, "indexer delete must be published")
	assert.NotEmpty(t, pub.access, "FGA access must be published on delete")
	assert.Equal(t, 1, invalidator.B2BOrgCalls, "cache must be invalidated on delete")
	assert.Equal(t, []byte("r3"), replay.saved)
	data, isStr := pub.indexerDataIsString(0)
	assert.True(t, isStr, "b2b_org delete data must be a JSON string (object ID), not an object")
	assert.Equal(t, sfid("org-uid-del"), data)
}

// ── Asset (project_membership) tests ─────────────────────────────────────────

func TestCDCConsumer_Asset_Upsert_PublishesIndexerAndFGA(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-uid-1"), B2BOrgUID: "org-uid-1"}
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-uid-1")}, ReplayID: []byte("r4")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	assert.NotEmpty(t, pub.indexer, "indexer must be published")
	assert.NotEmpty(t, pub.access, "FGA access (project_membership) must be published")
	assert.Equal(t, 1, invalidator.MembershipCalls)
	assert.Equal(t, []byte("r4"), replay.saved)
}

func TestCDCConsumer_Asset_Delete_PublishesIndexerOnly(t *testing.T) {
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("pm-uid-del")}, ReplayID: []byte("r5")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "indexer delete must be published")
	assert.Zero(t, pub.updateAccessCount(),
		"a membership delete reconciles nothing — it withdraws, via delete_access")
	data, isStr := pub.indexerDataIsString(0)
	assert.True(t, isStr, "project_membership delete data must be a JSON string (object ID), not an object")
	assert.Equal(t, sfid("pm-uid-del"), data)
}

// TestCDCConsumer_Asset_Upsert_EvictsSoftTTLMembershipCache verifies that an
// Asset upsert evicts the soft-TTL membership cache (the cache GetMemberTiers
// serves from) so a status/end-date/tier change stops being served as active
// within one CDC event, keyed by the same UID the sObject cache and indexer use.
func TestCDCConsumer_Asset_Upsert_EvictsSoftTTLMembershipCache(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-uid-evict"), B2BOrgUID: "org-uid-1"}
	pub := &subjectCapturingPublisher{}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-uid-evict")}, ReplayID: []byte("re1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, evictor.DeleteCalls, "soft-TTL membership cache must be evicted once on an Asset upsert")
	assert.Equal(t, []string{sfid("pm-uid-evict")}, evictor.DeletedUIDs,
		"eviction must target the membership UID (same identifier the sObject cache and indexer use)")
}

// TestCDCConsumer_Asset_Delete_EvictsSoftTTLMembershipCache verifies that a
// genuine Asset delete also evicts the soft-TTL membership cache, via the shared
// publishAssetDeleteIndex convergence point, so a removed membership stops being
// served as an active tier.
func TestCDCConsumer_Asset_Delete_EvictsSoftTTLMembershipCache(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("pm-uid-evict-del")}, ReplayID: []byte("re2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, evictor.DeleteCalls, "soft-TTL membership cache must be evicted on an Asset delete")
	assert.Equal(t, []string{sfid("pm-uid-evict-del")}, evictor.DeletedUIDs)
}

// TestCDCConsumer_Asset_Upsert_SoftTTLEvictionError_IsNonFatal verifies that a
// soft-TTL eviction failure is swallowed: the indexer and FGA publish still
// happen, so a transient KV error cannot stall CDC convergence.
func TestCDCConsumer_Asset_Upsert_SoftTTLEvictionError_IsNonFatal(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-uid-evict-err"), B2BOrgUID: "org-uid-1"}
	pub := &subjectCapturingPublisher{}
	evictor := &mock.MockMembershipCacheEvictor{DeleteErr: errors.New("kv unavailable")}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-uid-evict-err")}, ReplayID: []byte("re3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, evictor.DeleteCalls)
	assert.NotEmpty(t, pub.indexer, "a soft-TTL eviction failure must not block the indexer publish")
	assert.NotEmpty(t, pub.access, "a soft-TTL eviction failure must not block the FGA publish")
}

// ── Project_Role__c (key_contact) tests ──────────────────────────────────────

func TestCDCConsumer_ProjectRole_CreateMissingAsset_SkipsFetchAndLogsReason(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	reader := &countingKeyContactBatchReader{}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeCreate, RecordIDs: []string{sfid("kc-no-asset")}, ReplayID: []byte("r-na"), MissingAsset: true},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(reader),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

	assert.Equal(t, 0, reader.calls, "no Salesforce fetch for a role create with no Asset")
	assert.Empty(t, pub.indexer, "nothing published")
	assert.Equal(t, []byte("r-na"), replay.saved, "replay cursor still advances")
	out := logs.String()
	assert.Contains(t, out, `"msg":"cdc: project_role create skipped"`)
	assert.Contains(t, out, `"reason":"empty_asset_id"`)
	assert.Contains(t, out, `"record_count":1`)
}

func TestCDCConsumer_ProjectRole_CreateWithAsset_StillFetches(t *testing.T) {
	// The fetch reports the role as a conversion error, which is today's
	// outcome for an Asset-less role: marked seen, not deleted, not published.
	reader := &countingKeyContactBatchReader{convErr: []string{sfid("kc-with-asset")}}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeCreate, RecordIDs: []string{sfid("kc-with-asset")}, ReplayID: []byte("r-wa")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCKeyContactBatchReader(reader),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, reader.calls, "default path must still fetch from Salesforce")
}

func TestCDCConsumer_ProjectRole_Upsert_WithUsername_PublishesIndexerAndFGAMemberPut(t *testing.T) {
	kc := &model.KeyContact{UID: sfid("kc-uid-1"), MembershipUID: "pm-uid-1", Username: "alice"}
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-uid-1")}, ReplayID: []byte("r6")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

	assert.NotEmpty(t, pub.indexer, "indexer must be published")
	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"FGA member_put must be published for accepted key contact; access calls: %v", pub.access)
	assert.Equal(t, 1, invalidator.KeyContactCalls)
	assert.Equal(t, []byte("r6"), replay.saved)
}

func TestCDCConsumer_ProjectRole_Upsert_WithoutUsername_NoFGAMemberPut(t *testing.T) {
	// Pending/unaccepted contact — no username — must not emit FGA member_put.
	kc := &model.KeyContact{UID: sfid("kc-uid-2"), MembershipUID: "pm-uid-1", Username: ""}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-uid-2")}, ReplayID: []byte("r7")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "indexer must still be published")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"FGA member_put must NOT be published for pending contact without username")
}

// TestCDCConsumer_ProjectRole_Delete_UnrecordedGrant_PublishesNoRemove covers
// #2447: with no usable recorded grant there is no username to address the
// revoke with, and fga-sync rejects a member_remove without one. The delete
// still tombstones the index and advances the cursor, but sends no remove.
func TestCDCConsumer_ProjectRole_Delete_UnrecordedGrant_PublishesNoRemove(t *testing.T) {
	kcUID := sfid("kc-uid-del")
	for _, tc := range []struct {
		name   string
		grants map[string]port.KeyContactGrant
	}{
		{"no recorded grant", nil},
		{"recorded grant with an empty username", map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: sfid("asset-del"), Username: "", Revision: 2},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := &subjectCapturingPublisher{}
			invalidator := &mock.MockCacheInvalidator{}
			grants := &mock.MockKeyContactGrantIndex{Entries: tc.grants}

			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{
					{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8")},
				}},
				&fakeB2BOrgReader{},
				invalidator,
				pub,
				"",
				svc.WithCDCKeyContactGrantIndex(grants),
			)

			replay := &fakeReplayStore{}
			require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

			assert.NotEmpty(t, pub.indexer, "indexer delete must be published")
			data, isStr := pub.indexerDataIsString(0)
			assert.True(t, isStr, "key_contact delete data must be a JSON string (object ID), not an object")
			assert.Equal(t, kcUID, data)
			assert.Equal(t, 1, invalidator.KeyContactCalls)
			assert.False(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject),
				"no member_remove may be sent without a username; access calls: %v", pub.access)
			assert.Equal(t, []byte("r8"), replay.saved)
			assert.Empty(t, grants.Deletes, "nothing was revoked, so nothing is cleared")
		})
	}
}

// TestCDCConsumer_ProjectRole_Delete_UsesGrantIndex covers the bug this index
// exists for: the revoke must target the project_membership the grant was made
// on, not the key contact's own SFID, which OpenFGA has no tuple for.
func TestCDCConsumer_ProjectRole_Delete_UsesGrantIndex(t *testing.T) {
	kcUID := sfid("kc-uid-indexed")
	membershipUID := sfid("asset-parent")

	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "jdoe", Revision: 7},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8b")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.accessMessages)
	removeMsg, ok := pub.accessMessages[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	assert.Equal(t, "member_remove", removeMsg.Operation)
	removeData, ok := removeMsg.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, membershipUID, removeData.UID,
		"revoke must target the membership the grant was made on, not the key contact SFID")
	assert.Equal(t, "jdoe", removeData.Username,
		"fga-sync rejects a member_remove with an empty username")

	assert.Equal(t, []string{kcUID}, grants.Deletes,
		"the grant entry must be cleared once the revoke is published")
	assert.Equal(t, 1, pub.flushCount,
		"delivery must be confirmed before the only recorded address is cleared")
}

func TestCDCConsumer_ProjectRole_Upsert_EvictsGroupedKeyContactCache(t *testing.T) {
	kc := &model.KeyContact{UID: sfid("kc-uid-evict"), MembershipUID: "pm-uid-evict", Username: "alice"}
	pub := &subjectCapturingPublisher{}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-uid-evict")}, ReplayID: []byte("r6e")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Contains(t, evictor.KeyContactDeletedUIDs, "pm-uid-evict",
		"the grouped key-contacts cache for the contact's membership must be evicted on a Project_Role__c upsert")
	assert.NotEmpty(t, pub.indexer, "eviction must not block the indexer publish")
}

// TestCDCConsumer_ProjectRole_Upsert_PreGuardEvictionUsesGrantIndex verifies
// that the grouped cache is evicted from the grant index before any Salesforce
// fetch, so even a quota-guard skip of the re-fetch cannot leave stale
// eligibility data behind.
func TestCDCConsumer_ProjectRole_Upsert_PreGuardEvictionUsesGrantIndex(t *testing.T) {
	kcUID := sfid("kc-uid-preguard")
	membershipUID := sfid("asset-preguard")
	kc := &model.KeyContact{UID: kcUID, MembershipUID: membershipUID, Username: "alice"}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 3},
		},
	}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{kcUID}, ReplayID: []byte("r6f")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	// Evicted twice: once pre-guard from the grant index, once from the fetched
	// record. Both must target the granted membership UID.
	assert.GreaterOrEqual(t, evictor.KeyContactDeleteCalls, 2,
		"the grant index must drive an eviction before the fetch, in addition to the post-fetch eviction")
	for _, uid := range evictor.KeyContactDeletedUIDs {
		assert.Equal(t, membershipUID, uid)
	}
}

// TestCDCConsumer_ProjectRole_Upsert_GrantIndexReadFailure_SingleReadNonFatal
// verifies the upsert path's grant-index lookup is a single, non-retried read
// used only as an eviction hint: an index outage must not triple KV reads or
// borrow the delete path's dangling-tuple alert, and the batch must still
// converge through the fetched records.
func TestCDCConsumer_ProjectRole_Upsert_GrantIndexReadFailure_SingleReadNonFatal(t *testing.T) {
	kcUID := sfid("kc-uid-idx-down")
	membershipUID := sfid("asset-idx-down")
	// No Username, so no FGA member_put is published and its own grant-index
	// supersession read stays out of the call count.
	kc := &model.KeyContact{UID: kcUID, MembershipUID: membershipUID}
	calls := 0
	grants := &mock.MockKeyContactGrantIndex{
		GetFn: func(_ context.Context, _ string) (port.KeyContactGrant, bool, error) {
			calls++
			return port.KeyContactGrant{}, false, assert.AnError
		},
	}
	evictor := &mock.MockMembershipCacheEvictor{}
	replay := &fakeReplayStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{kcUID}, ReplayID: []byte("r6h")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

	assert.Equal(t, 1, calls, "an upsert eviction hint gets one read, never the delete path's retry budget")
	assert.Equal(t, []byte("r6h"), replay.saved, "an index outage must not block the upsert batch")
	assert.Equal(t, []string{membershipUID}, evictor.KeyContactDeletedUIDs,
		"the post-fetch eviction from the fetched record must still happen")
}

// TestCDCConsumer_ProjectRole_Delete_EvictsGroupedKeyContactCache verifies that
// a Project_Role__c delete evicts the grouped key-contacts cache for the
// membership recorded in the grant index, so a deleted contact cannot keep
// passing the member-tiers revalidation until the soft TTL lapses.
func TestCDCConsumer_ProjectRole_Delete_EvictsGroupedKeyContactCache(t *testing.T) {
	kcUID := sfid("kc-uid-evict-del")
	membershipUID := sfid("asset-evict-del")
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "jdoe", Revision: 5},
		},
	}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8e")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{membershipUID}, evictor.KeyContactDeletedUIDs,
		"the grouped key-contacts cache for the granted membership must be evicted on delete")
}

// TestCDCConsumer_ProjectRole_Upsert_GroupedEvictionError_IsNonFatal verifies a
// grouped-cache eviction failure is swallowed: indexer and FGA publishes still
// happen, so a transient KV error cannot stall CDC convergence.
func TestCDCConsumer_ProjectRole_Upsert_GroupedEvictionError_IsNonFatal(t *testing.T) {
	kc := &model.KeyContact{UID: sfid("kc-uid-evict-err"), MembershipUID: "pm-uid-evict-err", Username: "alice"}
	pub := &subjectCapturingPublisher{}
	evictor := &mock.MockMembershipCacheEvictor{DeleteErr: errors.New("kv unavailable")}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-uid-evict-err")}, ReplayID: []byte("r6g")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.GreaterOrEqual(t, evictor.KeyContactDeleteCalls, 1)
	assert.NotEmpty(t, pub.indexer, "a grouped-cache eviction failure must not block the indexer publish")
	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"a grouped-cache eviction failure must not block the FGA publish")
}

func TestCDCConsumer_ProjectRole_Delete_MultiRecordBatch_OneSiblingFetch(t *testing.T) {
	kcUID1 := sfid("kc-uid-batch-1")
	kcUID2 := sfid("kc-uid-batch-2")
	membershipUID1 := sfid("asset-batch-1")
	membershipUID2 := sfid("asset-batch-2")

	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID1: {MembershipUID: membershipUID1, Username: "alice", Revision: 1},
			kcUID2: {MembershipUID: membershipUID2, Username: "bob", Revision: 1},
		},
	}
	siblingReader := &callRecordingSiblingReader{inner: &mock.MockKeyContactsByMembershipReader{}}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID1, kcUID2}, ReplayID: []byte("r-batch")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	// Recheck stays a live, per-remove lister by design (one call per
	// successful remove), so the two removes here each add one single-
	// membership recheck call. What must be batched is the sibling SCAN: it
	// must show up as exactly one call naming both memberships together,
	// not two single-membership scan calls (which would make four calls
	// total instead of three).
	var batchedCalls int
	for _, call := range siblingReader.calls {
		if len(call) == 2 {
			batchedCalls++
			assert.ElementsMatch(t, []string{membershipUID1, membershipUID2}, call,
				"the batched scan call must cover every membership referenced by the deleted contacts' grant entries")
		}
	}
	assert.Equal(t, 1, batchedCalls,
		"the sibling scan must be a single call batching both memberships, not one call per deleted record")
	assert.Len(t, siblingReader.calls, 3,
		"expected exactly one batched scan call plus one live recheck call per successful remove")

	assert.ElementsMatch(t, []string{kcUID1, kcUID2}, grants.Deletes,
		"both entries must still be cleared once each revoke is published")
	require.Len(t, pub.accessMessages, 2)
	gotMemberships := make([]string, 0, 2)
	for _, msg := range pub.accessMessages {
		removeMsg, ok := msg.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		assert.Equal(t, "member_remove", removeMsg.Operation)
		removeData, ok := removeMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		gotMemberships = append(gotMemberships, removeData.UID)
	}
	assert.ElementsMatch(t, []string{membershipUID1, membershipUID2}, gotMemberships,
		"each deleted contact must still revoke the membership its own grant entry recorded")
}

// TestCDCConsumer_ProjectRole_Delete_RepairedRace_TransferFailure_HoldsCursor
// covers finding 1's caller-level contract: when the post-remove recheck
// finds a racing sibling and repairs the tuple, the outcome is revokeUnneeded
// carrying that sibling, not revokePublished, so this delete handler must run
// the durable-ownership transfer (pairDurablyOwned) before it may clear the
// original entry. If that transfer fails, the original entry, the only
// address that still exists for this pair, must NOT be cleared, and the
// replay cursor must be held for redelivery to retry.
func TestCDCConsumer_ProjectRole_Delete_RepairedRace_TransferFailure_HoldsCursor(t *testing.T) {
	kcUID := sfid("kc-uid-race")
	kcNewUID := sfid("kc-uid-race-new")
	membershipUID := sfid("asset-race")

	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 3},
		},
		// The racing sibling kcNewUID owns no entry yet: pairDurablyOwned must
		// create one via Put to durably transfer ownership. Force that Put to
		// fail so the transfer itself fails.
		PutErr: assert.AnError,
	}
	// Call 0 is the batched scan: no live sibling yet, so the remove proceeds.
	// Call 1 is the live recheck after the remove publishes: a racing grant
	// to kcNewUID has landed on the same membership in the meantime.
	siblingReader := &sequencedSiblingReader{
		responses: [][]*model.KeyContact{
			nil,
			{{UID: kcNewUID, MembershipUID: membershipUID, Email: "alice@example.com", Status: "Active"}},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r-race")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
		svc.WithCDCUserReader(&fakeUserReader{sub: "alice"}),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	assert.Empty(t, grants.Deletes,
		"the original entry is the pair's only known address until the transfer to the racing sibling succeeds, so it must not be cleared")

	// The remove and the compensating repair put must both have been
	// published: the repair itself succeeded, only the durable-ownership
	// transfer afterward failed.
	var sawRemove, sawRepairPut bool
	for _, msg := range pub.accessMessages {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		switch fgaMsg.Operation {
		case "member_remove":
			sawRemove = true
		case "member_put":
			sawRepairPut = true
		}
	}
	assert.True(t, sawRemove, "the initial revoke must still be published before the recheck runs")
	assert.True(t, sawRepairPut, "the recheck must repair the raced grant with a compensating member_put")
}

// TestCDCConsumer_ProjectRoleDelete_QuotaExhausted_SkipsLiveRecheckAndHoldsCursor
// covers FIX 1 (PRRT_kwDORegyoM6gzNqK) and the prefetch gate
// (PRRT_kwDORegyoM6hAOA4): the CDC delete path must consult the quota guard
// before ANY Salesforce fetch, the batched sibling prefetch included. With
// the quota gauge reporting usage at the skip threshold, the sibling reader
// must never be reached at all, and the resulting uncertainty must hold the
// replay cursor for redelivery. Once the gauge reports healthy usage again,
// the same event must settle on redelivery and clear the grant entry.
func TestCDCConsumer_ProjectRoleDelete_QuotaExhausted_SkipsLiveRecheckAndHoldsCursor(t *testing.T) {
	kcUID := sfid("kc-quota-main")
	membershipUID := sfid("asset-quota-x")

	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 1},
		},
	}
	// No siblings on this membership: the batched scan finds nothing, so the
	// revoke publishes and reaches the live post-remove recheck, which is
	// where the quota guard must intervene.
	siblingReader := &callRecordingSiblingReader{inner: &mock.MockKeyContactsByMembershipReader{}}
	gauge := &mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()} // exhausted, fresh
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r-quota")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
		svc.WithCDCUserReader(&fakeUserReader{sub: "alice"}),
		svc.WithCDCQuotaGauge(gauge),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	// With the prefetch itself now gated on the quota guard
	// (PRRT_kwDORegyoM6hAOA4), an exhausted gauge must keep the sibling
	// reader untouched entirely: no batched scan, no live recheck, and with
	// the scan inconclusive no member_remove may publish either.
	callsBeforeRecovery := len(siblingReader.calls)
	removesBeforeRecovery := countAccessOperations(pub.accessMessages, "member_remove")
	assert.Zero(t, callsBeforeRecovery, "the batched sibling prefetch must be skipped before spending Salesforce quota")
	assert.Zero(t, removesBeforeRecovery, "no remove may publish while the quota guard holds the scan inconclusive")
	assert.NotEmpty(t, grants.Entries, "the entry must be retained: an uncertain recheck must not be treated as a confirmed settle")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.True(t, found, "the entry is the retry address and must survive the held cursor")

	// Quota recovers: redelivery of the same event must now settle and clear
	// the entry, reaching the sibling reader for its live recheck this time.
	gauge.Current = 10
	consumer2 := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r-quota")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
		svc.WithCDCUserReader(&fakeUserReader{sub: "alice"}),
		svc.WithCDCQuotaGauge(gauge),
	)
	require.NoError(t, consumer2.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

	// The single successful attempt after recovery must add exactly two
	// reader calls (the batched scan plus the now-unblocked live recheck)
	// and exactly one more remove.
	assert.Equal(t, callsBeforeRecovery+2, len(siblingReader.calls),
		"the recovered redelivery must reach the sibling reader for both the scan and its live recheck")
	assert.Equal(t, removesBeforeRecovery+1, countAccessOperations(pub.accessMessages, "member_remove"),
		"the recovered redelivery must publish exactly one more remove")
	assert.Empty(t, grants.Entries, "a settled revoke must clear the entry once quota allows the recheck to run")
	assert.Equal(t, []byte("r-quota"), replay.saved)
}

// countAccessOperations counts how many published FGA access messages carry
// the given operation, so a retry-loop test can assert on the ratio between
// reader calls and publishes instead of a fixed, timing-dependent count.
func countAccessOperations(messages []interface{}, operation string) int {
	var n int
	for _, msg := range messages {
		if fgaMsg, ok := msg.(fgatypes.GenericFGAMessage); ok && fgaMsg.Operation == operation {
			n++
		}
	}
	return n
}

// TestCDCConsumer_ProjectRoleDelete_BatchedSnapshotStale_LiveRevalidationRevokes
// covers FIX 2 (PRRT_kwDORegyoM6gzNqj): a sibling that justified the pair in
// the BATCHED snapshot scan may have gone Inactive and completed its own
// revoke by the time the reassert would run. The live lister must be
// consulted before trusting the snapshot; when it shows no justifying
// sibling, the pair must actually be revoked instead of silently reasserted,
// and the entry must clear once that revoke is confirmed.
func TestCDCConsumer_ProjectRoleDelete_BatchedSnapshotStale_LiveRevalidationRevokes(t *testing.T) {
	kcUID := sfid("kc-stale-main")
	kcSibUID := sfid("kc-stale-sib")
	membershipUID := sfid("asset-stale-x")

	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 1},
		},
	}
	sib := &model.KeyContact{UID: kcSibUID, MembershipUID: membershipUID, Email: "alice@example.com", Status: "Active"}
	// Call 0: the batched scan sees the sibling and justifies the pair. Calls
	// 1 and 2: the live revalidation's own scan and post-revoke recheck both
	// see no sibling, confirming the snapshot had gone stale.
	siblingReader := &sequencedSiblingReader{
		responses: [][]*model.KeyContact{{sib}, nil, nil},
	}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r-stale-snap")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
		svc.WithCDCUserReader(&fakeUserReader{sub: "alice"}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	var sawRemove, sawReassertPut bool
	for _, msg := range pub.accessMessages {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		switch fgaMsg.Operation {
		case "member_remove":
			sawRemove = true
		case "member_put":
			sawReassertPut = true
		}
	}
	assert.True(t, sawRemove, "a stale batched snapshot must not skip the revoke: the live lister found no justifying sibling")
	assert.False(t, sawReassertPut, "a stale snapshot must not stand as a reassert once live revalidation finds no justifying sibling")
	assert.Equal(t, []string{kcUID}, grants.Deletes,
		"the entry must be cleared once the live-confirmed revoke is published")
}

// TestCDCConsumer_ProjectRoleDelete_BatchedSnapshotConfirmedLive_ReassertsAndTransfers
// covers the inverse of FIX 2: when the live lister still confirms the
// sibling the batched snapshot found, the pair must be reasserted and its
// durable address transferred to that live-confirmed sibling before the
// deleted contact's own entry clears.
func TestCDCConsumer_ProjectRoleDelete_BatchedSnapshotConfirmedLive_ReassertsAndTransfers(t *testing.T) {
	kcUID := sfid("kc-confirm-main")
	kcSibUID := sfid("kc-confirm-sib")
	membershipUID := sfid("asset-confirm-x")

	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 1},
		},
	}
	sib := &model.KeyContact{UID: kcSibUID, MembershipUID: membershipUID, Email: "alice@example.com", Status: "Active"}
	// Call 0: the batched scan sees the sibling. Call 1: the live
	// revalidation's scan sees the same sibling, confirming the snapshot.
	siblingReader := &sequencedSiblingReader{
		responses: [][]*model.KeyContact{{sib}, {sib}},
	}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r-confirmed-snap")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(siblingReader),
		svc.WithCDCUserReader(&fakeUserReader{sub: "alice"}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	var sawReassertPut bool
	for _, msg := range pub.accessMessages {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		if fgaMsg.Operation == "member_put" {
			sawReassertPut = true
		}
	}
	assert.True(t, sawReassertPut, "a live-confirmed justifying sibling must be reasserted before ownership transfers")
	assert.Equal(t, []string{kcUID}, grants.Deletes,
		"the deleted contact's own entry must clear once ownership durably transfers to the live-confirmed sibling")
	sibEntry, found, err := grants.Get(context.Background(), kcSibUID)
	require.NoError(t, err)
	require.True(t, found, "the durable address must transfer to the live-confirmed sibling's own entry")
	assert.Equal(t, membershipUID, sibEntry.MembershipUID)
	assert.Equal(t, "alice", sibEntry.Username)
}

// TestCDCConsumer_ProjectRole_Delete_FlushFailure_PreservesIndexEntry verifies
// that Access only hands the revoke to the local NATS
// connection, it does not confirm the broker received it. Deleting the index
// entry immediately after a nil Access error — without confirming delivery —
// would create a crash/disconnect window where the member_remove is lost and
// a replayed CDC delete can no longer address the tuple because its only
// address is already gone. Flush must be confirmed first, and a failed flush
// must leave the entry in place for the next delivery attempt to use. The
// unconfirmed revoke also holds the replay cursor: nothing but redelivery
// would ever retry a deleted contact.
func TestCDCConsumer_ProjectRole_Delete_FlushFailure_PreservesIndexEntry(t *testing.T) {
	kcUID := sfid("kc-uid-flushfail")
	membershipUID := sfid("asset-flushfail-parent")

	pub := &subjectCapturingPublisher{flushErr: assert.AnError}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "jdoe", Revision: 7},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8flush")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	require.NotEmpty(t, pub.accessMessages, "the revoke was handed to NATS even though delivery was never confirmed")
	assert.Empty(t, grants.Deletes,
		"an unconfirmed flush must not clear the only recorded address for this grant")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.True(t, found, "the entry must survive so a retry can still address the revoke")
}

// TestCDCConsumer_ProjectRole_Delete_MultiRecordBatch_FailedSubsetRetry_DoesNotRedoSettledID
// covers PRRT_kwDORegyoM6gyN2t (FIX 2): a multi-ID delete event where one ID
// settles fully on the first attempt and another fails with the sentinel must
// not redo the settled ID's work on redelivery. Retrying the whole original
// event would re-read the settled ID's already-deleted grant index entry,
// fall into the no-recorded-grant branch, and publish a spurious
// empty-username remove with a fga_revoke_failed_dangling_tuple alert,
// repeatedly, until the other ID recovers.
func TestCDCConsumer_ProjectRole_Delete_MultiRecordBatch_FailedSubsetRetry_DoesNotRedoSettledID(t *testing.T) {
	kcUIDA := sfid("kc-uid-subset-a")
	kcUIDB := sfid("kc-uid-subset-b")
	membershipUIDA := sfid("asset-subset-a")
	membershipUIDB := sfid("asset-subset-b")

	var removeAttemptsB int
	pub := &subjectCapturingPublisher{
		beforeAccess: func(subject string, msg any) error {
			if subject != fgaconstants.GenericMemberRemoveSubject {
				return nil
			}
			fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
			if !ok {
				return nil
			}
			removeData, ok := fgaMsg.Data.(fgatypes.GenericMemberData)
			if !ok || removeData.UID != membershipUIDB {
				return nil
			}
			removeAttemptsB++
			if removeAttemptsB == 1 {
				return assert.AnError
			}
			return nil
		},
	}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUIDA: {MembershipUID: membershipUIDA, Username: "alice", Revision: 1},
			kcUIDB: {MembershipUID: membershipUIDB, Username: "bob", Revision: 1},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUIDA, kcUIDB}, ReplayID: []byte("r-subset")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.ElementsMatch(t, []string{kcUIDA, kcUIDB}, grants.Deletes,
		"both entries must be cleared once each settles")
	assert.Equal(t, 2, removeAttemptsB, "the failed ID must be retried until it succeeds")

	var removeCountA int
	var sawDanglingFallbackForA bool
	for _, msg := range pub.accessMessages {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		if !ok || fgaMsg.Operation != "member_remove" {
			continue
		}
		removeData, ok := fgaMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		if removeData.UID == membershipUIDA {
			removeCountA++
		}
		// The no-recorded-grant fallback builds its message with the deleted
		// key contact's own UID and an empty username, since it has no
		// address left to revoke: the signature of a settled ID being
		// wrongly redone after its entry was already deleted.
		if removeData.UID == kcUIDA && removeData.Username == "" {
			sawDanglingFallbackForA = true
		}
	}
	assert.Equal(t, 1, removeCountA, "the settled ID's remove must not be redone by the retry of the failed subset")
	assert.False(t, sawDanglingFallbackForA,
		"a settled ID must not be re-read as an absent grant and hit the dangling-tuple fallback on retry")
}

// TestCDCConsumer_ProjectRole_Delete_TransientIndexReadFailure_Retries verifies
// that a grant-index read failure must not be collapsed into an
// ordinary miss on the first try — the index may still hold the exact address
// needed to revoke this grant, and once this handler returns, the replay
// cursor advances with no other chance to retry a deleted contact. A bounded
// retry that recovers within this call must still use the recorded grant.
func TestCDCConsumer_ProjectRole_Delete_TransientIndexReadFailure_Retries(t *testing.T) {
	kcUID := sfid("kc-uid-flaky")
	membershipUID := sfid("asset-flaky-parent")

	pub := &subjectCapturingPublisher{}
	calls := 0
	grants := &mock.MockKeyContactGrantIndex{
		GetFn: func(_ context.Context, _ string) (port.KeyContactGrant, bool, error) {
			calls++
			if calls == 1 {
				// One transient failure, then the read succeeds — well within
				// maxGrantIndexReadAttempts.
				return port.KeyContactGrant{}, false, assert.AnError
			}
			return port.KeyContactGrant{MembershipUID: membershipUID, Username: "jdoe", Revision: 3}, true, nil
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8flaky")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.accessMessages)
	removeMsg, ok := pub.accessMessages[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	removeData, ok := removeMsg.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, membershipUID, removeData.UID,
		"a read that recovers within the retry budget must still use the recorded grant, not the unaddressed fallback")
	assert.Equal(t, "jdoe", removeData.Username)
}

// TestCDCConsumer_ProjectRole_Delete_IndexReadFailsAllAttempts_HoldsReplayCursor
// covers the other side of the same finding: once every retry attempt fails,
// the index may still hold the exact address needed to revoke this grant, so
// the handler must hold the replay cursor for redelivery to retry rather than
// silently falling back to the (known-useless) unaddressed revoke, but only
// after exhausting the retry budget, not on the first error.
//
// Updated from the previous "falls back and exhausts retries" expectation as
// part of U1: an exhausted read failure is now distinguished from a genuine
// miss and holds the cursor instead of advancing it.
func TestCDCConsumer_ProjectRole_Delete_IndexReadFailsAllAttempts_HoldsReplayCursor(t *testing.T) {
	kcUID := sfid("kc-uid-downtime")

	pub := &subjectCapturingPublisher{}
	calls := 0
	grants := &mock.MockKeyContactGrantIndex{
		GetFn: func(_ context.Context, _ string) (port.KeyContactGrant, bool, error) {
			calls++
			return port.KeyContactGrant{}, false, assert.AnError
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{kcUID}, ReplayID: []byte("r8down")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	assert.GreaterOrEqual(t, calls, 3, "must exhaust the retry budget, not give up on the first error")
	assert.Zero(t, calls%3, "each redelivery attempt exhausts the same fixed retry budget")
	assert.Empty(t, pub.accessMessages,
		"an exhausted read failure must not fall back to an unaddressed revoke")
}

// TestCDCConsumer_ProjectRole_AbsentFromSOQL_UsesGrantIndex covers the second
// deletion trigger: a record that vanished from the upsert query rather than
// arriving as an explicit delete event. It routes through the same handler, so
// it must resolve the revoke the same way.
func TestCDCConsumer_ProjectRole_AbsentFromSOQL_UsesGrantIndex(t *testing.T) {
	kcUID := sfid("kc-uid-absent")
	membershipUID := sfid("asset-absent-parent")

	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "asmith", Revision: 2},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{kcUID}, ReplayID: []byte("r8c")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		// The batch reader returns no contact for the requested SFID, which the
		// consumer treats as a soft delete.
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.accessMessages)
	removeMsg, ok := pub.accessMessages[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	removeData, ok := removeMsg.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, membershipUID, removeData.UID)
	assert.Equal(t, "asmith", removeData.Username)
	assert.Equal(t, []string{kcUID}, grants.Deletes)
}

// TestCDCConsumer_ProjectRole_AbsentFromSOQL_FlushFailure_HoldsReplayCursor
// covers handleAbsentAsDelete propagating an unconfirmed key_contact revoke:
// the Salesforce record is already gone (absent from the upsert batch) and
// nothing will retry it except redelivery, so the replay cursor must hold
// exactly as it does for an explicit DELETE event.
func TestCDCConsumer_ProjectRole_AbsentFromSOQL_FlushFailure_HoldsReplayCursor(t *testing.T) {
	kcUID := sfid("kc-uid-absentflush")
	membershipUID := sfid("asset-absentflush-parent")

	pub := &subjectCapturingPublisher{flushErr: assert.AnError}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "asmith", Revision: 2},
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{kcUID}, ReplayID: []byte("r8cflush")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		// The batch reader returns no contact for the requested SFID, which the
		// consumer treats as a soft delete via handleAbsentAsDelete.
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	require.NotEmpty(t, pub.accessMessages, "the revoke was handed to NATS even though delivery was never confirmed")
	assert.Empty(t, grants.Deletes,
		"an unconfirmed flush on the absent-from-SOQL path must not clear the only recorded address")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.True(t, found, "the entry must survive so a retry can still address the revoke")
}

// ── Error resilience ──────────────────────────────────────────────────────────

func TestCDCConsumer_UnhandledEntity_SkipsAndAdvancesReplay(t *testing.T) {
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Opportunity", ChangeType: model.CDCChangeCreate, RecordIDs: []string{"opp-1"}, ReplayID: []byte("r9")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/ChangeEvents", replay))

	assert.Empty(t, pub.indexer, "unknown entity must produce no indexer publish")
	assert.Empty(t, pub.access, "unknown entity must produce no FGA publish")
	assert.Equal(t, []byte("r9"), replay.saved, "replay cursor must still advance on skip")
}

func TestCDCConsumer_HandlerError_ReplayStillAdvances(t *testing.T) {
	// ProjectMembershipReader returns an error (simulates Salesforce sObject fetch
	// failure after cache invalidation). The handler fails but replay must still
	// advance — at-least-once semantics; /admin/reindex recovers missed events.
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-bad")}, ReplayID: []byte("r10")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Err: pkgerrors.NewNotFound("not found")}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	assert.Empty(t, pub.indexer, "failed handler must not publish")
	assert.Equal(t, []byte("r10"), replay.saved, "replay cursor must advance even after handler error")
}

func TestCDCConsumer_MultipleRecordIDs_ProcessedAll(t *testing.T) {
	// A batch event with two record IDs must result in two cache invalidations.
	invalidator := &mock.MockCacheInvalidator{}
	pm1 := &model.ProjectMembership{UID: sfid("pm-1")}
	pm2 := &model.ProjectMembership{UID: sfid("pm-2")}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-1"), sfid("pm-2")}, ReplayID: []byte("r11")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm1, pm2}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 2, invalidator.MembershipCalls, "both record IDs in the batch must be processed")
}

// ── Create action tests ───────────────────────────────────────────────────────

func TestCDCConsumer_Asset_Create_SetsActionCreated(t *testing.T) {
	// CDCChangeCreate must result in ActionCreated in the indexer message payload,
	// not ActionUpdated. The action is encoded in the message body, not the subject.
	pm := &model.ProjectMembership{UID: sfid("pm-create-1")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeCreate, RecordIDs: []string{sfid("pm-create-1")}, ReplayID: []byte("rc1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexer, 1, "exactly one indexer call on create")
	assert.Equal(t, "created", pub.indexerAction(0),
		"indexer message action must be 'created' for CDCChangeCreate")
}

func TestCDCConsumer_ProjectRole_Create_SetsActionCreated(t *testing.T) {
	kc := &model.KeyContact{UID: sfid("kc-create-1"), MembershipUID: "pm-uid-1", Username: "bob"}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeCreate, RecordIDs: []string{sfid("kc-create-1")}, ReplayID: []byte("rc2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexer, 1, "exactly one indexer call on create")
	assert.Equal(t, "created", pub.indexerAction(0),
		"indexer message action must be 'created' for CDCChangeCreate")
}

// ── Reparenting test ──────────────────────────────────────────────────────────

func TestCDCConsumer_Account_Reparenting_EmitsMoreFGAAccessCalls(t *testing.T) {
	// Pre-change: org has old-parent. Post-change: org has new-parent.
	// The consumer reads pre-change before eviction, then post-change after.
	// BuildB2BOrgReparentingMessages should fire extra FGA access calls.
	preOrg := &model.B2BOrg{UID: sfid("org-uid-r"), ParentUID: "old-parent"}
	postOrg := &model.B2BOrg{UID: sfid("org-uid-r"), ParentUID: "new-parent"}

	reparentReader := &reparentingB2BOrgReader{
		preOrg:  preOrg,
		postOrg: postOrg,
		children: map[string][]string{
			"old-parent":      {"sibling-org"},
			"new-parent":      {},
			sfid("org-uid-r"): {},
		},
	}

	// Baseline: same parent (no reparenting) — should emit fewer FGA calls.
	sameOrg := &model.B2BOrg{UID: sfid("org-uid-s"), ParentUID: "same-parent"}
	sameReader := &reparentingB2BOrgReader{
		preOrg:  sameOrg,
		postOrg: sameOrg,
		children: map[string][]string{
			"same-parent":     {},
			sfid("org-uid-s"): {},
		},
	}

	reparentPub := &subjectCapturingPublisher{}
	reparentConsumer := svc.NewCDCConsumer(
		svc.WithCDCSubscriber(&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-uid-r")}, ReplayID: []byte("rr1")},
		}}),
		svc.WithCDCB2BOrgReader(reparentReader),
		svc.WithCDCCacheInvalidator(&mock.MockCacheInvalidator{}),
		svc.WithCDCPublisher(reparentPub),
		svc.WithCDCGlobalOrgAdminTeamName(""),
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{postOrg}}),
	)

	samePub := &subjectCapturingPublisher{}
	sameConsumer := svc.NewCDCConsumer(
		svc.WithCDCSubscriber(&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-uid-s")}, ReplayID: []byte("rr2")},
		}}),
		svc.WithCDCB2BOrgReader(sameReader),
		svc.WithCDCCacheInvalidator(&mock.MockCacheInvalidator{}),
		svc.WithCDCPublisher(samePub),
		svc.WithCDCGlobalOrgAdminTeamName(""),
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{sameOrg}}),
	)

	require.NoError(t, reparentConsumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
	require.NoError(t, sameConsumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Greater(t, len(reparentPub.access), len(samePub.access),
		"reparenting must emit more FGA access calls (%d) than a non-reparenting update (%d)",
		len(reparentPub.access), len(samePub.access))
}

// ── Guard condition tests ─────────────────────────────────────────────────────

func TestCDCConsumer_ProjectRole_Upsert_WithUsername_EmptyMembershipUID_NoFGAMemberPut(t *testing.T) {
	// Guard: kc.Username != "" && kc.MembershipUID != ""
	// A malformed record with a username but no MembershipUID must NOT emit FGA member_put.
	kc := &model.KeyContact{UID: sfid("kc-bad"), MembershipUID: "", Username: "charlie"}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-bad")}, ReplayID: []byte("rg1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "indexer must still be published even for malformed record")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"FGA member_put must NOT be published when MembershipUID is empty; access calls: %v", pub.access)
}

// ── Startup error tests ───────────────────────────────────────────────────────

func TestCDCConsumer_ReplayStore_LoadError_RunReturnsError(t *testing.T) {
	loadErr := errors.New("nats: kv unavailable")

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
	)

	replay := &fakeReplayStore{loadErr: loadErr}
	err := consumer.Run(context.Background(), "/data/AccountChangeEvent", replay)

	require.Error(t, err, "Run must return the Load error")
	assert.ErrorIs(t, err, loadErr)
}

func TestCDCConsumer_Subscriber_SubscribeError_RunReturnsError(t *testing.T) {
	subscribeErr := errors.New("grpc: connection refused")

	consumer := newTestCDCConsumer(
		&errCDCSubscriber{err: subscribeErr},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
	)

	err := consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{})

	require.Error(t, err, "Run must propagate Subscribe error")
	assert.ErrorIs(t, err, subscribeErr)
}

// ── Replay cursor durability tests ────────────────────────────────────────────

func TestCDCConsumer_ReplayStore_SaveError_NotFatal(t *testing.T) {
	// Save failures are logged and swallowed — Run must not return an error.
	pm := &model.ProjectMembership{UID: sfid("pm-save-err")}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-save-err")}, ReplayID: []byte("rs1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
	)

	replay := &fakeReplayStore{saveErr: errors.New("nats: kv write failed")}
	err := consumer.Run(context.Background(), "/data/AssetChangeEvent", replay)

	require.NoError(t, err, "Save error must not be returned from Run")
}

func TestCDCConsumer_MultipleEvents_ReplayAdvancesPerEvent(t *testing.T) {
	// Three events in sequence — replay cursor must be committed after EACH one,
	// not just at the end of the batch.
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-1")}, ReplayID: []byte("seq-1")},
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-2")}, ReplayID: []byte("seq-2")},
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-3")}, ReplayID: []byte("seq-3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		// Return empty — absent IDs route to delete, which still advances replay correctly.
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	require.Len(t, replay.savedAll, 3, "replay cursor must be committed once per event")
	assert.Equal(t, []byte("seq-1"), replay.savedAll[0])
	assert.Equal(t, []byte("seq-2"), replay.savedAll[1])
	assert.Equal(t, []byte("seq-3"), replay.savedAll[2])
}

func TestCDCConsumer_CursorOnly_SavedWithoutProcessing(t *testing.T) {
	// Entity and RecordIDs are set so that, if the item were processed, the
	// absent Asset would route to an index delete and show up in pub.indexer.
	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-ka")}, ReplayID: []byte("ka-1"), CursorOnly: true},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/ChangeEvents", replay))

	assert.Empty(t, pub.indexer, "cursor-only item must not be processed")
	assert.Empty(t, pub.access, "cursor-only item must not be processed")
	assert.Equal(t, [][]byte{[]byte("ka-1")}, replay.savedAll, "cursor-only item must be saved")
}

// ── CDCChangeType fallthrough tests ──────────────────────────────────────────

func TestCDCConsumer_Asset_Undelete_TreatedAsUpsert(t *testing.T) {
	pm := &model.ProjectMembership{
		UID:        sfid("pm-undelete"),
		B2BOrgUID:  sfid("org-undelete"),
		ProjectUID: "project-undelete",
	}
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUndelete, RecordIDs: []string{sfid("pm-undelete")}, ReplayID: []byte("ru1")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "UNDELETE must re-publish indexer (treated as upsert)")
	assert.NotEmpty(t, pub.access, "UNDELETE must publish FGA access (upsert path, not delete path)")
	assert.Equal(t, 1, invalidator.MembershipCalls, "cache must be invalidated on UNDELETE")
}

func TestCDCConsumer_Asset_GapOverflow_TreatedAsUpsert(t *testing.T) {
	// GAP_OVERFLOW also falls into the non-delete upsert path.
	pm := &model.ProjectMembership{UID: sfid("pm-gap")}
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{{
		UID: sfid("kc-gap"), MembershipUID: pm.UID, Username: "alice",
	}}}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeGapOverflow, RecordIDs: []string{sfid("pm-gap")}, ReplayID: []byte("rg2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "GAP_OVERFLOW must trigger re-fetch and re-publish (treated as upsert)")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"GAP_OVERFLOW is not a restore and must not rebuild key_contact grants")
}

func TestCDCConsumer_Asset_GapDelete_TreatedAsDelete(t *testing.T) {
	// GAP_DELETE must route to the delete path, not the upsert path.
	// Salesforce emits GAP_DELETE when a record is deleted during a CDC
	// overflow gap; treating it as an upsert would leave a ghost document.
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: "GAP_DELETE", RecordIDs: []string{sfid("pm-gapdel")}, ReplayID: []byte("rgd1")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "GAP_DELETE must publish a delete indexer event")
	assert.Equal(t, 1, invalidator.MembershipCalls, "cache must be invalidated on GAP_DELETE")
	// No re-fetch happens on the delete path, so nothing can be reconciled;
	// the only FGA traffic is the withdrawal itself.
	assert.Zero(t, pub.updateAccessCount(), "GAP_DELETE must not emit update_access (no re-fetch)")
	assert.Equal(t, []string{sfid("pm-gapdel")}, pub.deleteAccessUIDs(t, "project_membership"),
		"GAP_DELETE is a real deletion and must withdraw tuples")
}

func TestCDCConsumer_ProjectRole_GapDelete_TreatedAsDelete(t *testing.T) {
	// Same invariant for key_contact: GAP_DELETE must call the delete handler.
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: "GAP_DELETE", RecordIDs: []string{sfid("kc-gapdel")}, ReplayID: []byte("rgd2")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "GAP_DELETE must publish a delete indexer event for key_contact")
	assert.Equal(t, 1, invalidator.KeyContactCalls, "cache must be invalidated on key_contact GAP_DELETE")
}

// ── pkgerrors test helper ─────────────────────────────────────────────────────

// Verify that a batch-fetch error propagates correctly: replay advances, nothing is published.
func TestCDCConsumer_Account_OrgNotFound_AdvancesReplay(t *testing.T) {
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-missing")}, ReplayID: []byte("r12")},
		}},
		&fakeB2BOrgReader{orgErr: errors.New("not found")},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		// Batch fetch errors → no publish; error is logged, replay still advances.
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Err: errors.New("not found")}),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

	assert.Empty(t, pub.indexer, "no indexer on org not found")
	assert.Equal(t, []byte("r12"), replay.saved, "replay must advance even when org not found")
}

// ── LFID resolution + silent provisioning ────────────────────────────────────

// fakeUserReader implements port.UserReader for CDC consumer tests.
type fakeUserReader struct {
	sub string
	err error
}

func (r *fakeUserReader) UsernameByEmail(_ context.Context, _ string) (string, error) {
	return r.sub, r.err
}

func (r *fakeUserReader) UserMetadataByPrincipal(_ context.Context, _ string) (port.UserMetadata, error) {
	return port.UserMetadata{}, nil
}

// newProjectRoleCDCConsumer builds a CDCConsumer wired for a single
// Project_Role__c upsert event keyed by kc.UID. Boring mocks (PM reader,
// org reader, cache invalidator) are pre-filled so each test only passes
// the options it actually cares about via extraOpts.
func newProjectRoleCDCConsumer(
	kc *model.KeyContact,
	pub *subjectCapturingPublisher,
	extraOpts ...svc.CDCConsumerOption,
) *svc.CDCConsumer {
	base := []svc.CDCConsumerOption{
		svc.WithCDCSubscriber(&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{kc.UID}},
		}}),
		svc.WithCDCB2BOrgReader(&fakeB2BOrgReader{}),
		svc.WithCDCCacheInvalidator(&mock.MockCacheInvalidator{}),
		svc.WithCDCPublisher(pub),
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
	}
	return svc.NewCDCConsumer(append(base, extraOpts...)...)
}

func TestCDCConsumer_ProjectRole_Upsert_EmailResolves_GrantsFGAAndProvisions(t *testing.T) {
	// Email resolves to an LFID → FGA member_put published AND AddPrincipal called
	// with SuppressNotification=true (CDC must never email).
	kc := &model.KeyContact{
		UID: sfid("kc-res-1"), MembershipUID: "pm-1",
		B2BOrgUID: "001000000000001AAA", Email: "carol@example.com",
		Role: "Billing Contact",
	}
	pub := &subjectCapturingPublisher{}
	spy := &spyOrgSettings{}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{sub: "auth0|carol"}),
		svc.WithCDCOrgSettings(spy),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"FGA member_put must be published when LFID is resolved")
	require.Len(t, spy.adds, 1, "AddPrincipal must be called once")
	assert.True(t, spy.adds[0].SuppressNotification, "CDC provisioning must suppress notification")
	assert.Equal(t, "001000000000001AAA", spy.adds[0].OrgUID)
	assert.Equal(t, "carol@example.com", spy.adds[0].Email)
}

func TestCDCConsumer_ProjectRole_Upsert_EmailNotFound_NoGrantNoProvision(t *testing.T) {
	// UsernameByEmail returns NotFound → Username stays empty → FGA grant skipped;
	// no AddPrincipal call (unregistered contacts stay pending via the invite flow).
	kc := &model.KeyContact{
		UID: sfid("kc-res-2"), MembershipUID: "pm-2",
		B2BOrgUID: "001000000000002AAA", Email: "unknown@example.com",
	}
	pub := &subjectCapturingPublisher{}
	spy := &spyOrgSettings{}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: pkgerrors.NewNotFound("not found")}),
		svc.WithCDCOrgSettings(spy),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"FGA member_put must NOT be published for unresolved email")
	assert.Empty(t, spy.adds, "AddPrincipal must not be called for unregistered contact")
}

// TestCDCConsumer_ProjectRole_Upsert_InactiveRevokeFailure_HoldsReplayCursor
// covers PRRT_kwDORegyoM6gyN2t: an Inactive contact's recorded grant must be
// revoked before the replay cursor advances. Discarding the error (the
// pre-fix behaviour) would advance the cursor while the grant may remain
// live, and the retained grant-index entry is only an address, so nothing
// would ever retry it.
func TestCDCConsumer_ProjectRole_Upsert_InactiveRevokeFailure_HoldsReplayCursor(t *testing.T) {
	kcUID := sfid("kc-inactive-revoke")
	membershipUID := sfid("asset-inactive-revoke")

	kc := &model.KeyContact{
		UID:           kcUID,
		MembershipUID: membershipUID,
		Email:         "alice@example.com",
		Username:      "alice",
		Status:        "Inactive",
	}
	pub := &subjectCapturingPublisher{
		beforeAccess: func(subject string, _ any) error {
			if subject == fgaconstants.GenericMemberRemoveSubject {
				return assert.AnError
			}
			return nil
		},
	}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 3},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject),
		"the revoke attempt must have been made")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.True(t, found, "a failed revoke must leave the grant entry intact for retry")
}

// TestCDCConsumer_ProjectRole_Upsert_InactiveRevokeFailure_SucceedsOnceCleared
// covers the recovery half of the same finding: once the transient publish
// failure clears, the held replay cursor's redelivery must complete the
// revoke and clear the grant entry.
func TestCDCConsumer_ProjectRole_Upsert_InactiveRevokeFailure_SucceedsOnceCleared(t *testing.T) {
	kcUID := sfid("kc-inactive-revoke-clears")
	membershipUID := sfid("asset-inactive-revoke-clears")

	kc := &model.KeyContact{
		UID:           kcUID,
		MembershipUID: membershipUID,
		Email:         "alice@example.com",
		Username:      "alice",
		Status:        "Inactive",
	}
	var removeAttempts int
	pub := &subjectCapturingPublisher{
		beforeAccess: func(subject string, _ any) error {
			if subject == fgaconstants.GenericMemberRemoveSubject {
				removeAttempts++
				if removeAttempts == 1 {
					return assert.AnError
				}
			}
			return nil
		},
	}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: membershipUID, Username: "alice", Revision: 3},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 2, removeAttempts, "the revoke must be retried once the first failure is observed")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.False(t, found, "once the revoke succeeds, the entry must be cleared")
}

// TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMiss_RevokesRecordedGrant
// covers LFXV2-2999's remaining gap: a key contact whose email now resolves
// to no registered account (renamed or deregistered since the last
// successful grant) must have any grant still recorded for it revoked, not
// just silently skipped.
func TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMiss_RevokesRecordedGrant(t *testing.T) {
	kc := &model.KeyContact{
		UID: sfid("kc-res-4"), MembershipUID: "pm-4",
		B2BOrgUID: "001000000000004AAA", Email: "renamed@example.com",
	}
	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			sfid("kc-res-4"): {MembershipUID: "pm-4", Username: "old-alice", Revision: 1},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: pkgerrors.NewNotFound("no such user")}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	fgaMsgs := pub.fgaMessages(t)
	var removes []fgatypes.GenericMemberData
	for _, msg := range fgaMsgs {
		if msg.Operation != "member_remove" {
			continue
		}
		data, ok := msg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		removes = append(removes, data)
	}
	require.Len(t, removes, 1, "the recorded grant must be revoked on a definitive miss")
	assert.Equal(t, "pm-4", removes[0].UID)
	assert.Equal(t, "old-alice", removes[0].Username)
	assert.Equal(t, []string{sfid("kc-res-4")}, grants.Deletes, "the confirmed-revoked entry must be cleared")
}

// TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMissRevokeFailure_HoldsReplayCursor
// covers PRRT_kwDORegyoM6gyyLJ: a definitive-miss revoke failure must hold the
// replay cursor (wrapped as errKeyContactRevokeIncomplete) so the failed
// contact ID is redelivered, instead of relying on a later event or backfill.
func TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMissRevokeFailure_HoldsReplayCursor(t *testing.T) {
	kcUID := sfid("kc-res-6")
	kc := &model.KeyContact{
		UID: kcUID, MembershipUID: "pm-6",
		B2BOrgUID: "001000000000006AAA", Email: "renamed6@example.com",
	}
	pub := &subjectCapturingPublisher{
		beforeAccess: func(subject string, _ any) error {
			if subject == fgaconstants.GenericMemberRemoveSubject {
				return assert.AnError
			}
			return nil
		},
	}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: "pm-6", Username: "old-alice6", Revision: 1},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: pkgerrors.NewNotFound("no such user")}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	replay := &fakeReplayStore{}
	requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject), "the revoke attempt must have been made")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.True(t, found, "a failed revoke must leave the grant entry intact for retry")
}

// TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMissRevokeFailure_SucceedsOnceCleared
// covers the recovery half of PRRT_kwDORegyoM6gyyLJ: once the transient
// publish failure clears, the held replay cursor's redelivery must complete
// the revoke and clear the grant entry.
func TestCDCConsumer_ProjectRole_Upsert_EmailDefinitiveMissRevokeFailure_SucceedsOnceCleared(t *testing.T) {
	kcUID := sfid("kc-res-7")
	kc := &model.KeyContact{
		UID: kcUID, MembershipUID: "pm-7",
		B2BOrgUID: "001000000000007AAA", Email: "renamed7@example.com",
	}
	var removeAttempts int
	pub := &subjectCapturingPublisher{
		beforeAccess: func(subject string, _ any) error {
			if subject == fgaconstants.GenericMemberRemoveSubject {
				removeAttempts++
				if removeAttempts == 1 {
					return assert.AnError
				}
			}
			return nil
		},
	}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			kcUID: {MembershipUID: "pm-7", Username: "old-alice7", Revision: 1},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: pkgerrors.NewNotFound("no such user")}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 2, removeAttempts, "the revoke must be retried once the first failure is observed")
	_, found, err := grants.Get(context.Background(), kcUID)
	require.NoError(t, err)
	assert.False(t, found, "once the revoke succeeds, the entry must be cleared")
}

// TestCDCConsumer_ProjectRole_Upsert_InactiveContact_SkipsProvisionReconciles
// covers PRRT_kwDORegyoM6gyyLm: an Inactive contact upsert must not re-assert
// org-dashboard access, and must reconcile using remaining active siblings.
func TestCDCConsumer_ProjectRole_Upsert_InactiveContact_SkipsProvisionReconciles(t *testing.T) {
	orgUID := "001000000000008AAA"
	kc := &model.KeyContact{
		UID: sfid("kc-inactive-provision"), MembershipUID: "pm-8",
		B2BOrgUID: orgUID, Email: "dana@example.com",
		Username: "dana-sub", Status: "Inactive", Role: "Billing Contact",
	}
	pub := &subjectCapturingPublisher{}
	spy := &spyOrgSettings{}
	storage := newSeededStorage(kc) // no other active siblings for dana@example.com

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCOrgSettings(spy),
		svc.WithCDCStorage(storage),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called for an Inactive contact")
	require.Len(t, spy.removes, 1, "RemovePrincipal must be called when no active sibling shares the email")
	assert.Equal(t, "dana@example.com", spy.removes[0].Email)
}

// TestCDCConsumer_ProjectRole_Upsert_EmailTransientFailure_LeavesGrantUntouched
// covers a transport-level lookup failure: it is not evidence the email is
// unregistered and must not trigger a revoke of a still-valid grant.
func TestCDCConsumer_ProjectRole_Upsert_EmailTransientFailure_LeavesGrantUntouched(t *testing.T) {
	kc := &model.KeyContact{
		UID: sfid("kc-res-5"), MembershipUID: "pm-5",
		B2BOrgUID: "001000000000005AAA", Email: "carol@example.com",
	}
	pub := &subjectCapturingPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			sfid("kc-res-5"): {MembershipUID: "pm-5", Username: "alice", Revision: 1},
		},
	}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: pkgerrors.NewUnexpected("auth-service unreachable", nil)}),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject),
		"a transient lookup failure must not revoke a still-valid grant")
	assert.Empty(t, grants.Deletes, "the recorded grant must survive an inconclusive lookup")
}

// malformedUsernameErr has the shape of the reader's reply for a value that
// is not a well-formed LF username (#1033): an Unexpected matching the
// sentinel, never a NotFound.
func malformedUsernameErr() error {
	return errors.Join(pkgerrors.NewUnexpected("email_to_username reply is malformed"), natsinf.ErrMalformedUsername)
}

// TestCDCConsumer_ProjectRole_Upsert_MalformedUsername_GrantsNothing covers
// #1033: a reply that is not a well-formed LF username is unresolved. It must
// not grant, record or provision anything, and it is not a confirmed miss, so a
// grant already recorded for the contact stays untouched.
func TestCDCConsumer_ProjectRole_Upsert_MalformedUsername_GrantsNothing(t *testing.T) {
	kcUID := sfid("kc-malformed")
	kc := &model.KeyContact{
		UID: kcUID, MembershipUID: "pm-malformed",
		B2BOrgUID: "001000000000009AAA", Email: "spaced@example.com",
	}
	pub := &subjectCapturingPublisher{}
	spy := &spyOrgSettings{}
	recorded := port.KeyContactGrant{MembershipUID: "pm-malformed", Username: "jdoe", Revision: 1}
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{kcUID: recorded}}

	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{err: malformedUsernameErr()}),
		svc.WithCDCOrgSettings(spy),
		svc.WithCDCKeyContactGrantIndex(grants),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject), "no member_put for a malformed reply")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject), "a malformed reply is not a miss: no revoke")
	assert.Empty(t, grants.Puts, "no grant may be recorded for a malformed reply")
	assert.Empty(t, grants.Deletes, "the recorded grant must stay untouched")
	assert.Equal(t, recorded, grants.Entries[kcUID])
	assert.Empty(t, spy.adds, "no org-dashboard entry for a malformed reply")
	assert.NotEmpty(t, replay.savedAll, "a malformed reply must not hold the replay cursor")
}

func TestCDCConsumer_ProjectRole_Upsert_NilUserReader_PreservesExistingBehavior(t *testing.T) {
	// nil userReader must not regress existing behavior: a contact with a stored
	// Username still gets FGA member_put; no provisioning attempt is made.
	kc := &model.KeyContact{
		UID: sfid("kc-res-3"), MembershipUID: "pm-3", Username: "auth0|existing",
		B2BOrgUID: "001000000000003AAA", Email: "existing@example.com",
	}
	pub := &subjectCapturingPublisher{}

	consumer := newProjectRoleCDCConsumer(kc, pub) // no extraOpts — nil userReader path

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.True(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"pre-existing Username must still produce FGA member_put even without userReader")
}

// ── Quota guard tests ─────────────────────────────────────────────────────────

func TestCDCConsumer_QuotaGuard_AboveThreshold_SkipsUpsert(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-quota-1")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-1")}, ReplayID: []byte("qg1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100}), // 0.96 ≥ 0.95
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexer, "quota exceeded must suppress indexer publish")
	assert.Empty(t, pub.access, "quota exceeded must suppress FGA publish")
}

// Cache eviction costs no Salesforce quota, so it must still run even when
// the quota guard defers the SOQL re-fetch — otherwise a status, end-date, or
// tier change would keep serving stale cached data until the guard clears.
func TestCDCConsumer_QuotaGuard_AboveThreshold_StillEvictsCache(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-quota-evict")}
	pub := &subjectCapturingPublisher{}
	invalidator := &mock.MockCacheInvalidator{}
	evictor := &mock.MockMembershipCacheEvictor{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-evict")}, ReplayID: []byte("qg-evict")},
		}},
		&fakeB2BOrgReader{},
		invalidator,
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100}), // 0.96 ≥ 0.95
		svc.WithCDCMembershipCacheEvictor(evictor),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexer, "quota exceeded must still suppress indexer publish")
	assert.Equal(t, 1, invalidator.MembershipCalls, "sObject cache must still be invalidated despite the quota guard")
	assert.Equal(t, 1, evictor.DeleteCalls, "soft-TTL membership cache must still be evicted despite the quota guard")
}

func TestCDCConsumer_QuotaGuard_AtThreshold_SkipsUpsert(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-quota-2")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-2")}, ReplayID: []byte("qg2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 95, Limit: 100}), // 0.95 == threshold
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexer, "quota at exact threshold must suppress indexer publish")
	assert.Empty(t, pub.access, "quota at exact threshold must suppress FGA publish")
}

func TestCDCConsumer_QuotaGuard_BelowThreshold_Proceeds(t *testing.T) {
	pm := &model.ProjectMembership{UID: sfid("pm-quota-3")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-3")}, ReplayID: []byte("qg3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 94, Limit: 100}), // 0.94 < 0.95
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "below threshold must proceed and publish indexer")
}

func TestCDCConsumer_QuotaGuard_LimitZero_FailsOpen(t *testing.T) {
	// limit ≤ 0 means the gauge has not yet observed a response — must proceed.
	pm := &model.ProjectMembership{UID: sfid("pm-quota-4")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-4")}, ReplayID: []byte("qg4")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 100, Limit: 0}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "limit=0 (unobserved) must fail open and publish")
}

func TestCDCConsumer_QuotaGuard_NilGauge_FailsOpen(t *testing.T) {
	// No WithCDCQuotaGauge injected — nil gauge must fail open.
	pm := &model.ProjectMembership{UID: sfid("pm-quota-5")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-quota-5")}, ReplayID: []byte("qg5")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		// intentionally no WithCDCQuotaGauge
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "nil gauge must fail open and publish")
}

func TestCDCConsumer_QuotaGuard_DeleteBypassesQuota(t *testing.T) {
	// DELETE events must publish even when quota is 100% — the delete path never
	// calls quotaExceeded and must always fire for index/FGA convergence.
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("pm-quota-del")}, ReplayID: []byte("qg6")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 100, Limit: 100}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.NotEmpty(t, pub.indexer, "DELETE must always publish regardless of quota state")
}

// ── Quota stale-refresh matrix tests ──────────────────────────────────────────

func TestCDCConsumer_QuotaRefresh_Fresh_NoActiveRefresh(t *testing.T) {
	// Reading is within the staleness window — the guard must decide from the
	// existing snapshot without issuing an active refresh.
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "1h")
	pm := &model.ProjectMembership{UID: sfid("pm-refresh-fresh")}
	pub := &subjectCapturingPublisher{}
	gauge := &mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()} // fresh, ≥ threshold

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-refresh-fresh")}, ReplayID: []byte("qr1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(gauge),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 0, gauge.RefreshCalls, "a fresh reading must not trigger an active refresh")
	assert.Empty(t, pub.indexer, "fresh reading above threshold must still skip")
}

func TestCDCConsumer_QuotaRefresh_StaleAndRecovered_Proceeds(t *testing.T) {
	// Reading is stale; the active refresh reports usage back below threshold —
	// the guard must refresh-then-proceed (no skip, no repair-queue write).
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "200ms")
	pm := &model.ProjectMembership{UID: sfid("pm-refresh-recovered")}
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}
	gauge := &mock.MockSalesforceQuotaGauge{
		Current: 96, Limit: 100, ObservedAt: time.Now().Add(-time.Second), // stale, currently ≥ threshold
		RefreshFn: func(_ context.Context) (port.QuotaSnapshot, error) {
			return port.QuotaSnapshot{Current: 10, Limit: 100, ObservedAt: time.Now(), Generation: 2}, nil
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-refresh-recovered")}, ReplayID: []byte("qr2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(gauge),
		svc.WithCDCRepairStore(repairStore),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, gauge.RefreshCalls, "a stale reading must trigger exactly one active refresh")
	assert.NotEmpty(t, pub.indexer, "recovered quota after refresh must proceed and publish")
	assert.Empty(t, repairStore.Puts, "a proceeded event must not write a repair marker")
}

func TestCDCConsumer_QuotaRefresh_StaleAndExhausted_Skips(t *testing.T) {
	// Reading is stale; the active refresh confirms quota is still exhausted —
	// the guard must refresh-then-skip and queue a repair marker.
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "200ms")
	pm := &model.ProjectMembership{UID: sfid("pm-refresh-exhausted")}
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}
	gauge := &mock.MockSalesforceQuotaGauge{
		Current: 96, Limit: 100, ObservedAt: time.Now().Add(-time.Second), // stale
		RefreshFn: func(_ context.Context) (port.QuotaSnapshot, error) {
			return port.QuotaSnapshot{Current: 98, Limit: 100, ObservedAt: time.Now(), Generation: 2}, nil // still exhausted
		},
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-refresh-exhausted")}, ReplayID: []byte("qr3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(gauge),
		svc.WithCDCRepairStore(repairStore),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, gauge.RefreshCalls, "a stale reading must trigger exactly one active refresh")
	assert.Empty(t, pub.indexer, "confirmed-exhausted quota after refresh must skip")
	require.Len(t, repairStore.Puts, 1, "a skipped upsert must queue exactly one repair marker")
	assert.Equal(t, "project_membership", repairStore.Puts[0].Type)
}

func TestCDCConsumer_QuotaRefresh_RequestError_FallsBackToLastReading(t *testing.T) {
	// Reading is stale; the active refresh request itself fails — the guard must
	// evaluate the last known (stale but valid) reading rather than fail open.
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "200ms")
	pm := &model.ProjectMembership{UID: sfid("pm-refresh-err")}
	pub := &subjectCapturingPublisher{}
	gauge := &mock.MockSalesforceQuotaGauge{
		Current: 97, Limit: 100, ObservedAt: time.Now().Add(-time.Second), // stale, ≥ threshold
		RefreshErr: errors.New("salesforce: quota refresh request failed"),
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-refresh-err")}, ReplayID: []byte("qr4")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(gauge),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, gauge.RefreshCalls, "a stale reading must still attempt exactly one active refresh")
	assert.Empty(t, pub.indexer, "a failed refresh must fall back to the last (exhausted) reading and skip")
}

func TestCDCConsumer_QuotaRefresh_NeverObserved_FailsOpenAfterFailedRefresh(t *testing.T) {
	// No valid reading has ever been observed, and the active refresh attempt
	// also fails — the guard must fail open (never block on an unreadable gauge).
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "200ms")
	pm := &model.ProjectMembership{UID: sfid("pm-refresh-never")}
	pub := &subjectCapturingPublisher{}
	gauge := &mock.MockSalesforceQuotaGauge{
		Current: 0, Limit: 0, // never observed (Limit ≤ 0 ⇒ Observed() == false)
		RefreshErr: errors.New("salesforce: no route to host"),
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-refresh-never")}, ReplayID: []byte("qr5")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(gauge),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, gauge.RefreshCalls)
	assert.NotEmpty(t, pub.indexer, "never-observed + failed refresh must fail open and publish")
}

func TestCDCConsumer_QuotaRefresh_FailedAttempt_ThrottledToOncePerWindow(t *testing.T) {
	// Two events in the same window, both against a stale+failing gauge: the
	// second call must not re-attempt the refresh (throttled to once/window).
	t.Setenv("CDC_QUOTA_REFRESH_STALE_AFTER", "1h") // window long enough to span both events
	pm1 := &model.ProjectMembership{UID: sfid("pm-throttle-1")}
	pm2 := &model.ProjectMembership{UID: sfid("pm-throttle-2")}
	pub := &subjectCapturingPublisher{}
	gauge := &mock.MockSalesforceQuotaGauge{
		Current: 96, Limit: 100, ObservedAt: time.Now().Add(-time.Hour), // stale, ≥ threshold
		RefreshErr: errors.New("salesforce: rate limited"),
	}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-throttle-1")}, ReplayID: []byte("qr6a")},
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-throttle-2")}, ReplayID: []byte("qr6b")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm1, pm2}}),
		svc.WithCDCQuotaGauge(gauge),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, 1, gauge.RefreshCalls, "the second event within the same window must not re-attempt a failed refresh")
	assert.Empty(t, pub.indexer, "both events must skip: first via failed-refresh fallback, second via throttled stale reading")
}

// ── Skip mapping / repair-queue write tests ───────────────────────────────────

func TestCDCConsumer_RepairMapping_AllThreeEntitiesMapCorrectly(t *testing.T) {
	tests := []struct {
		entity   string
		wantType string
		wireOpt  func(uid string) svc.CDCConsumerOption
		channel  string
	}{
		{
			entity:   "Account",
			wantType: "b2b_org",
			channel:  "/data/AccountChangeEvent",
			wireOpt: func(uid string) svc.CDCConsumerOption {
				return svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{{UID: uid}}})
			},
		},
		{
			entity:   "Asset",
			wantType: "project_membership",
			channel:  "/data/AssetChangeEvent",
			wireOpt: func(uid string) svc.CDCConsumerOption {
				return svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{{UID: uid}}})
			},
		},
		{
			entity:   "Project_Role__c",
			wantType: "key_contact",
			channel:  "/data/ProjectRoleChangeEvent",
			wireOpt: func(uid string) svc.CDCConsumerOption {
				return svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{{UID: uid}}})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.entity, func(t *testing.T) {
			id := sfid("repair-map-" + tt.entity)
			pub := &subjectCapturingPublisher{}
			repairStore := &mock.MockCDCRepairStore{}

			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{
					{Entity: tt.entity, ChangeType: model.CDCChangeUpdate, RecordIDs: []string{id}, ReplayID: []byte("map-" + tt.entity)},
				}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				pub,
				"",
				tt.wireOpt(id),
				svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}),
				svc.WithCDCRepairStore(repairStore),
			)

			require.NoError(t, consumer.Run(context.Background(), tt.channel, &fakeReplayStore{}))

			require.Len(t, repairStore.Puts, 1)
			assert.Equal(t, tt.wantType, repairStore.Puts[0].Type)
			assert.Equal(t, id, repairStore.Puts[0].SFID)
		})
	}
}

func TestCDCConsumer_RepairMapping_PartialKVFailure_LogsOnlyFailedIDs(t *testing.T) {
	// Two IDs skipped in the same batch; the repair store fails to write the
	// first and succeeds on the second. The successful marker must remain (no
	// rollback) and the cursor must still advance.
	id1 := sfid("repair-fail-1")
	id2 := sfid("repair-fail-2")
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}
	gauge := &mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}

	// Wrap repairStore with a decorator that fails only the first PutPending
	// call, so the batch of two IDs exercises a partial (not total) failure.
	failingStore := &failFirstPutRepairStore{inner: repairStore}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{id1, id2}, ReplayID: []byte("pf1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
		svc.WithCDCQuotaGauge(gauge),
		svc.WithCDCRepairStore(failingStore),
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	require.Len(t, repairStore.Puts, 1, "only the successful marker write must be recorded by the inner store")
	assert.Equal(t, id2, repairStore.Puts[0].SFID, "the second ID's marker must be written despite the first failing")
	assert.NotEmpty(t, replay.saved, "the replay cursor must still advance despite a partial repair-queue write failure")
}

// failFirstPutRepairStore wraps a port.CDCRepairStore and fails only the first
// PutPending call, delegating all others (including the first ID) to inner.
type failFirstPutRepairStore struct {
	inner     port.CDCRepairStore
	putCalled bool
}

func (s *failFirstPutRepairStore) PutPending(ctx context.Context, reindexType, sfid string) error {
	if !s.putCalled {
		s.putCalled = true
		return errors.New("kv write failed")
	}
	return s.inner.PutPending(ctx, reindexType, sfid)
}

func (s *failFirstPutRepairStore) ListPending(ctx context.Context, reindexType string, limit int) ([]port.RepairMarker, error) {
	return s.inner.ListPending(ctx, reindexType, limit)
}

func (s *failFirstPutRepairStore) DeletePending(ctx context.Context, reindexType, sfid string, revision uint64) error {
	return s.inner.DeletePending(ctx, reindexType, sfid, revision)
}

func TestCDCConsumer_RepairMapping_NoRepairStore_StillAdvancesCursor(t *testing.T) {
	// When repairStore is nil (mock mode / not configured), a skip must still
	// advance the cursor — the repair queue is a best-effort backstop, not a
	// correctness dependency.
	pm := &model.ProjectMembership{UID: sfid("pm-no-repair-store")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-no-repair-store")}, ReplayID: []byte("nr1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}),
		// no WithCDCRepairStore
	)

	replay := &fakeReplayStore{}
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	assert.Empty(t, pub.indexer, "quota exceeded must still skip even without a repair store")
	assert.NotEmpty(t, replay.saved, "cursor must advance even when the repair store is not configured")
}

func TestCDCConsumer_RepairMapping_UnmappableEntity_NotQueued(t *testing.T) {
	// An entity with no reindexTypeForCDCEntity mapping must not attempt a
	// repair-queue write (there would be no valid reindex_type to key it by).
	// handle() dispatches only the three known entities, so this is exercised
	// indirectly by confirming an unmapped entity produces no repair Puts even
	// when everything else (quota, repair store) is wired.
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "SomeUnhandledEntity__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("unmapped-1")}, ReplayID: []byte("um1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}),
		svc.WithCDCRepairStore(repairStore),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/UnhandledChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, repairStore.Puts, "an entity outside the handled dispatch set must never reach the repair queue")
}

func TestCDCConsumer_RepairMapping_MalformedID_NotQueued(t *testing.T) {
	// A record ID that cannot be normalized to an 18-char SFID is dropped by
	// partitionRecordIDs before the quota check ever runs, so it must never
	// reach the repair queue.
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{"not-a-valid-sfid"}, ReplayID: []byte("mid1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}),
		svc.WithCDCRepairStore(repairStore),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, repairStore.Puts, "a malformed record ID must never be queued for repair")
}

func TestCDCConsumer_RepairMapping_15CharID_NormalizesTo18BeforeQueuing(t *testing.T) {
	// A raw 15-char case-sensitive SFID must be normalized to its canonical
	// 18-char form before it is written to the repair queue — the drain path
	// (and every other KV key in this bucket) keys exclusively on 18-char IDs.
	id18 := sfid("norm-15-to-18")
	raw15 := id18[:15]
	pub := &subjectCapturingPublisher{}
	repairStore := &mock.MockCDCRepairStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{raw15}, ReplayID: []byte("norm1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 96, Limit: 100, ObservedAt: time.Now()}),
		svc.WithCDCRepairStore(repairStore),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.Len(t, repairStore.Puts, 1)
	assert.Equal(t, id18, repairStore.Puts[0].SFID, "the queued marker must use the canonical 18-char SFID, not the raw 15-char input")
	assert.Len(t, repairStore.Puts[0].SFID, 18)
}

// ── Absent-from-SOQL → delete convergence tests ───────────────────────────────

func TestCDCConsumer_Asset_AbsentFromSOQL_RoutesToDelete(t *testing.T) {
	// Batch event with two IDs: SOQL only returns pm-present. pm-absent is missing
	// (soft-deleted or no longer holds a membership Asset) and must be routed to
	// the delete path for index/FGA convergence, not silently skipped.
	pmPresent := &model.ProjectMembership{UID: sfid("pm-present")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-present"), sfid("pm-absent")}, ReplayID: []byte("ab1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pmPresent}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexerMessages, 2, "both IDs must produce an indexer event")
	// absent ID fires delete first (absent loop runs before present loop)
	assert.Equal(t, "deleted", pub.indexerAction(0), "absent ID must produce ActionDeleted")
	assert.Equal(t, "updated", pub.indexerAction(1), "present ID must produce ActionUpdated")
}

func TestCDCConsumer_Account_AbsentFromSOQL_RoutesToDelete(t *testing.T) {
	// Same convergence guarantee for Account / b2b_org.
	orgPresent := &model.B2BOrg{UID: sfid("org-present")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("org-present"), sfid("org-absent")}, ReplayID: []byte("ab2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{orgPresent}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexerMessages, 2, "both account IDs must produce an indexer event")
	assert.Equal(t, "deleted", pub.indexerAction(0), "absent account must produce ActionDeleted")
	assert.Equal(t, "updated", pub.indexerAction(1), "present account must produce ActionUpdated")
}

func TestCDCConsumer_ProjectRole_AbsentFromSOQL_RoutesToDelete(t *testing.T) {
	// Same convergence guarantee for Project_Role__c / key_contact.
	kcPresent := &model.KeyContact{UID: sfid("kc-present")}
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-present"), sfid("kc-absent")}, ReplayID: []byte("ab3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kcPresent}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexerMessages, 2, "both key_contact IDs must produce an indexer event")
	assert.Equal(t, "deleted", pub.indexerAction(0), "absent key_contact must produce ActionDeleted")
	assert.Equal(t, "updated", pub.indexerAction(1), "present key_contact must produce ActionUpdated")
}

// ── Conv-error SFID → not routed to delete (Finding 3) ───────────────────────

func TestCDCConsumer_Asset_ConvErrSFID_NotRoutedToDelete(t *testing.T) {
	// A SFID that SOQL returned but the batch reader could not convert (e.g. the
	// sObject row had an unexpected shape) is reported in ConvErrSFIDs. The
	// consumer must NOT route it to the delete handler — the record exists in
	// Salesforce; it just couldn't be materialised in this batch pass.
	// /admin/reindex can repair it later.
	badID := sfid("pm-bad")
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{badID}, ReplayID: []byte("cv1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships:  nil,
			ConvErrSFIDs: []string{badID},
		}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	// The SFID is in seenButFailed → returned set contains it → absent check skips it.
	assert.Empty(t, pub.indexerMessages,
		"a conv-error SFID must NOT produce ActionDeleted; got indexer calls: %v", pub.indexer)
}

// ── project_uid resolution parity (CDC vs backfill/HTTP) ─────────────────────

// indexerTags extracts the top-level "tags" of the i-th indexer message.
func (p *subjectCapturingPublisher) indexerTags(i int) []string {
	if i >= len(p.indexerMessages) {
		return nil
	}
	msg, ok := p.indexerMessages[i].(*model.MemberIndexerMessage)
	if !ok || msg == nil {
		return nil
	}
	return msg.Tags
}

// indexerParentRefs extracts indexing_config.parent_refs of the i-th indexer message.
func (p *subjectCapturingPublisher) indexerParentRefs(i int) []string {
	if i >= len(p.indexerMessages) {
		return nil
	}
	msg, ok := p.indexerMessages[i].(*model.MemberIndexerMessage)
	if !ok || msg == nil || msg.IndexingConfig == nil {
		return nil
	}
	return msg.IndexingConfig.ParentRefs
}

// fgaMessages type-asserts all captured access payloads to fgatypes.GenericFGAMessage.
func (p *subjectCapturingPublisher) fgaMessages(t *testing.T) []fgatypes.GenericFGAMessage {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]fgatypes.GenericFGAMessage, 0, len(p.accessMessages))
	for _, m := range p.accessMessages {
		msg, ok := m.(fgatypes.GenericFGAMessage)
		require.True(t, ok, "expected fgatypes.GenericFGAMessage, got %T", m)
		out = append(out, msg)
	}
	return out
}

func TestCDCConsumer_Asset_Upsert_StampsResolvedProjectUID(t *testing.T) {
	pm := &model.ProjectMembership{
		UID: sfid("pm-res"), B2BOrgUID: "org-res",
		ProjectSlug: "jupiter", ProjectSFID: "a0p-jupiter",
	}
	resolver := mock.NewMockProjectResolver()
	resolver.SeedProject(model.ProjectInfo{UID: "proj-uuid-123", Slug: "jupiter"})

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-res")}, ReplayID: []byte("pu1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.indexerMessages)
	assert.True(t, slices.Contains(pub.indexerTags(0), "project_uid:proj-uuid-123"),
		"indexer tags must carry the resolved project_uid; got %v", pub.indexerTags(0))
	assert.Contains(t, pub.indexerParentRefs(0), "project:proj-uuid-123",
		"indexer parent_refs must carry the resolved project ref")

	var projectRef bool
	for _, m := range pub.fgaMessages(t) {
		if m.ObjectType != "project_membership" {
			continue
		}
		data, ok := m.Data.(fgatypes.GenericAccessData)
		if !ok {
			continue
		}
		if refs, ok := data.References["project"]; ok {
			assert.Equal(t, []string{"project:proj-uuid-123"}, refs)
			projectRef = true
		}
	}
	assert.True(t, projectRef, "project_membership FGA must carry the resolved project reference")
}

func TestCDCConsumer_Asset_Upsert_MixedCaseProjectSlug_StampsResolvedProjectUID(t *testing.T) {
	pm := &model.ProjectMembership{
		UID: sfid("pm-toip"), B2BOrgUID: "org-toip",
		ProjectSlug: "ToIP", ProjectSFID: "a0p-toip",
	}
	resolver := mock.NewMockProjectResolver()
	resolver.SeedProject(model.ProjectInfo{UID: "proj-uuid-toip", Slug: "toip"})

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-toip")}, ReplayID: []byte("toip1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.indexerMessages)
	assert.True(t, slices.Contains(pub.indexerTags(0), "project_uid:proj-uuid-toip"),
		"mixed-case slug must resolve; got tags %v", pub.indexerTags(0))
}

func TestCDCConsumer_Asset_Upsert_ResolverFailure_SkipsIndexerPublishesFGAOnly(t *testing.T) {
	pm := &model.ProjectMembership{
		UID: sfid("pm-nores"), B2BOrgUID: "org-nores", ProjectSlug: "unknown-slug",
	}
	// Empty resolver → UIDFromSlug returns an error for the unseeded slug.
	resolver := mock.NewMockProjectResolver()

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-nores")}, ReplayID: []byte("pu2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexerMessages, "indexer publish must be skipped when project_uid resolution fails")
	assert.NotEmpty(t, pub.access, "OpenFGA publish must still run when project_uid resolution fails")
	var sawPM bool
	for _, m := range pub.fgaMessages(t) {
		if m.ObjectType != "project_membership" {
			continue
		}
		sawPM = true
		data, ok := m.Data.(fgatypes.GenericAccessData)
		require.True(t, ok)
		_, hasProjectRef := data.References["project"]
		assert.False(t, hasProjectRef, "FGA must not carry a project ref when project_uid is unresolved")
		assert.Contains(t, data.ExcludeRelations, "project")
	}
	assert.True(t, sawPM, "project_membership OpenFGA must publish on resolver failure")
}

func TestCDCConsumer_ProjectRole_Upsert_ResolverFailure_SkipsIndexerPublishesFGAOnly(t *testing.T) {
	kc := &model.KeyContact{
		UID: sfid("kc-nores"), MembershipUID: "pm-1", B2BOrgUID: "001000000000001AAA",
		ProjectSlug: "unknown-slug", Username: "jdoe",
	}
	resolver := mock.NewMockProjectResolver()

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-nores")}, ReplayID: []byte("pu5")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexerMessages, "indexer publish must be skipped when project_uid resolution fails")
	assert.NotEmpty(t, pub.access, "key_contact OpenFGA member_put must still publish when project_uid resolution fails")
}

func TestCDCConsumer_ProjectRole_ResolverFailure_OpenFGAOnlyNoProvisioning(t *testing.T) {
	kc := &model.KeyContact{
		UID: sfid("kc-prov"), MembershipUID: "pm-1", B2BOrgUID: "001000000000001AAA",
		Email: "carol@example.com", Role: "Billing Contact",
		ProjectSlug: "unknown-slug",
	}
	resolver := mock.NewMockProjectResolver()
	spy := &spyOrgSettings{}

	pub := &subjectCapturingPublisher{}
	consumer := newProjectRoleCDCConsumer(kc, pub,
		svc.WithCDCUserReader(&fakeUserReader{sub: "auth0|carol"}),
		svc.WithCDCOrgSettings(spy),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, pub.indexerMessages, "indexer publish must be skipped when project_uid resolution fails")
	assert.NotEmpty(t, pub.access, "OpenFGA member_put must publish when project_uid resolution fails")
	assert.Empty(t, spy.adds, "org-dashboard provisioning must not run when project_uid is unresolved")
}

func TestCDCConsumer_Asset_Upsert_PreSetProjectUID_NotReResolved(t *testing.T) {
	pm := &model.ProjectMembership{
		UID: sfid("pm-preset"), B2BOrgUID: "org-preset",
		ProjectSlug: "jupiter", ProjectUID: "preset-uid",
	}
	// Resolver maps the slug to a DIFFERENT uid; it must NOT be consulted.
	resolver := mock.NewMockProjectResolver()
	resolver.SeedProject(model.ProjectInfo{UID: "resolver-uid", Slug: "jupiter"})

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("pm-preset")}, ReplayID: []byte("pu3")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.indexerMessages)
	assert.True(t, slices.Contains(pub.indexerTags(0), "project_uid:preset-uid"),
		"pre-set project_uid must be preserved (not re-resolved); got %v", pub.indexerTags(0))
}

func TestCDCConsumer_ProjectRole_Upsert_StampsResolvedProjectUID(t *testing.T) {
	kc := &model.KeyContact{
		UID: sfid("kc-res"), MembershipUID: "pm-1", B2BOrgUID: "001000000000001AAA",
		ProjectSlug: "jupiter",
	}
	resolver := mock.NewMockProjectResolver()
	resolver.SeedProject(model.ProjectInfo{UID: "proj-uuid-456", Slug: "jupiter"})

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{sfid("kc-res")}, ReplayID: []byte("pu4")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCKeyContactBatchReader(&mock.MockKeyContactBatchReader{Contacts: []*model.KeyContact{kc}}),
		svc.WithCDCProjectResolver(resolver),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	require.NotEmpty(t, pub.indexerMessages)
	assert.True(t, slices.Contains(pub.indexerTags(0), "project_uid:proj-uuid-456"),
		"key_contact indexer tags must carry the resolved project_uid; got %v", pub.indexerTags(0))
	assert.Contains(t, pub.indexerParentRefs(0), "project:proj-uuid-456",
		"key_contact indexer parent_refs must carry the resolved project ref")
}

// ── b2b_org parent hierarchy tuples (CDC) ────────────────────────────────────

func TestCDCConsumer_Account_ColdCreate_EmitsParentAndChildListTuples(t *testing.T) {
	childUID := sfid("child-org")
	parentUID := sfid("parent-org")
	childOrg := &model.B2BOrg{UID: childUID, ParentUID: parentUID}

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{childUID}, ReplayID: []byte("ph1")},
		}},
		// GetB2BOrg returns the post-change org (cold cache) → oldParent == newParent
		// → publishB2BOrgUpsertEvents emits no reparenting messages.
		&fakeB2BOrgReader{org: childOrg, childMap: map[string][]string{parentUID: {childUID}}},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{childOrg}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	msgs := pub.fgaMessages(t)
	var parentTuple, childList bool
	for _, m := range msgs {
		if m.ObjectType != "b2b_org" {
			continue
		}
		data, ok := m.Data.(fgatypes.GenericAccessData)
		if !ok {
			continue
		}
		if data.UID == childUID {
			if refs, ok := data.References["parent"]; ok && len(refs) == 1 && refs[0] == "b2b_org:"+parentUID {
				parentTuple = true
			}
		}
		if data.UID == parentUID {
			if refs, ok := data.References["child"]; ok && slices.Contains(refs, "b2b_org:"+childUID) {
				childList = true
			}
		}
	}
	assert.True(t, parentTuple, "cold-cache create must emit the child's parent tuple")
	assert.True(t, childList, "cold-cache create must emit the parent's child-list tuple")
}

func TestCDCConsumer_Account_RootOrg_NoParentTuple(t *testing.T) {
	rootUID := sfid("root-org")
	rootOrg := &model.B2BOrg{UID: rootUID} // no ParentUID

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{rootUID}, ReplayID: []byte("ph2")},
		}},
		&fakeB2BOrgReader{org: rootOrg},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{rootOrg}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	for _, m := range pub.fgaMessages(t) {
		if m.ObjectType != "b2b_org" {
			continue
		}
		data, ok := m.Data.(fgatypes.GenericAccessData)
		if !ok {
			continue
		}
		_, hasParent := data.References["parent"]
		assert.False(t, hasParent, "a root org must not emit a parent tuple; got %+v", data.References)
	}
}

func TestCDCConsumer_Account_Reparent_CleansUpOldParentChildList(t *testing.T) {
	orgUID := sfid("org-move")
	preOrg := &model.B2BOrg{UID: orgUID, ParentUID: "old-parent"}
	postOrg := &model.B2BOrg{UID: orgUID, ParentUID: "new-parent"}

	reader := &reparentingB2BOrgReader{
		preOrg:  preOrg,
		postOrg: postOrg,
		children: map[string][]string{
			"old-parent": {"sibling-org"},
			"new-parent": {},
		},
	}

	pub := &subjectCapturingPublisher{}
	consumer := svc.NewCDCConsumer(
		svc.WithCDCSubscriber(&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{orgUID}, ReplayID: []byte("ph3")},
		}}),
		svc.WithCDCB2BOrgReader(reader),
		svc.WithCDCCacheInvalidator(&mock.MockCacheInvalidator{}),
		svc.WithCDCPublisher(pub),
		svc.WithCDCGlobalOrgAdminTeamName(""),
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{postOrg}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	var oldParentCleanup bool
	for _, m := range pub.fgaMessages(t) {
		if m.ObjectType != "b2b_org" {
			continue
		}
		data, ok := m.Data.(fgatypes.GenericAccessData)
		if !ok || data.UID != "old-parent" {
			continue
		}
		if refs, ok := data.References["child"]; ok && slices.Contains(refs, "b2b_org:sibling-org") {
			oldParentCleanup = true
		}
	}
	assert.True(t, oldParentCleanup, "reparent must re-publish the old parent's child list without the moved org")
}

// ── delete_access purge on genuine CDC deletes ───────────────────────────────

// deleteAccessUIDs returns the UIDs carried by every delete_access message
// published for the given object type. Filtering on the subject rather than the
// payload keeps the helper honest: a message sent to the wrong subject is
// invisible to fga-sync, so it must be invisible here too.
func (p *subjectCapturingPublisher) deleteAccessUIDs(t *testing.T, objectType string) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	var uids []string
	for i, subject := range p.access {
		if subject != constants.FGASyncDeleteAccessSubject {
			continue
		}
		msg, ok := p.accessMessages[i].(fgatypes.GenericFGAMessage)
		require.True(t, ok, "delete_access payload must be a GenericFGAMessage")
		require.Equal(t, "delete_access", msg.Operation)
		if msg.ObjectType != objectType {
			continue
		}
		data, ok := msg.Data.(fgatypes.GenericDeleteData)
		require.True(t, ok, "delete_access must carry GenericDeleteData")
		uids = append(uids, data.UID)
	}
	return uids
}

// allAccessUIDs returns the subject UID of every FGA message published,
// whatever its operation. Used to assert that a given object was left alone
// entirely, rather than merely spared one particular operation.
func (p *subjectCapturingPublisher) allAccessUIDs(t *testing.T) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	var uids []string
	for _, raw := range p.accessMessages {
		msg, ok := raw.(fgatypes.GenericFGAMessage)
		require.True(t, ok, "every FGA payload must be a GenericFGAMessage")
		switch data := msg.Data.(type) {
		case fgatypes.GenericDeleteData:
			uids = append(uids, data.UID)
		case fgatypes.GenericAccessData:
			uids = append(uids, data.UID)
		case fgatypes.GenericMemberData:
			uids = append(uids, data.UID)
		default:
			t.Fatalf("unhandled FGA data payload %T", msg.Data)
		}
	}
	return uids
}

// updateAccessCount reports how many update_access messages were published.
func (p *subjectCapturingPublisher) updateAccessCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	n := 0
	for _, subject := range p.access {
		if subject == constants.FGASyncUpdateAccessSubject {
			n++
		}
	}
	return n
}

// runAccountChange drives a single Account CDC event through the consumer.
func runAccountChange(t *testing.T, pub *subjectCapturingPublisher, ct model.CDCChangeType, ids ...string) {
	t.Helper()
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: ct, RecordIDs: ids, ReplayID: []byte("dl-acct")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
}

// runAssetChange drives a single Asset CDC event through the consumer.
func runAssetChange(t *testing.T, pub *subjectCapturingPublisher, ct model.CDCChangeType, ids ...string) {
	t.Helper()
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: ct, RecordIDs: ids, ReplayID: []byte("dl-asset")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))
}

// TestCDCConsumer_Account_Delete_PublishesDeleteAccess covers both change types
// isDelete accepts. GAP_DELETE is included deliberately: it reaches the same
// delete path, so omitting it would leave half the purge untested.
func TestCDCConsumer_Account_Delete_PublishesDeleteAccess(t *testing.T) {
	for _, ct := range []model.CDCChangeType{model.CDCChangeDelete, model.CDCChangeGapDelete} {
		t.Run(string(ct), func(t *testing.T) {
			pub := &subjectCapturingPublisher{}
			runAccountChange(t, pub, ct, sfid("org-purge"))

			assert.Equal(t, []string{sfid("org-purge")}, pub.deleteAccessUIDs(t, "b2b_org"),
				"a genuinely deleted org must have its tuples withdrawn")
		})
	}
}

// TestCDCConsumer_Account_Delete_UIDIsNormalized guards the boundary contract:
// OpenFGA object IDs are written from the 18-char SFID, so publishing the raw
// 15-char form would target an object that holds no tuples and purge nothing,
// while still reporting success.
func TestCDCConsumer_Account_Delete_UIDIsNormalized(t *testing.T) {
	full := sfid("org-normalize")
	pub := &subjectCapturingPublisher{}
	runAccountChange(t, pub, model.CDCChangeDelete, full[:15])

	uids := pub.deleteAccessUIDs(t, "b2b_org")
	require.Len(t, uids, 1)
	assert.Equal(t, full, uids[0], "delete_access must carry the normalized 18-char SFID")
	assert.Len(t, uids[0], 18)
}

// TestCDCConsumer_Account_Delete_StillPublishesIndexerDelete pins that the
// purge is added alongside the index tombstone, not in place of it.
func TestCDCConsumer_Account_Delete_StillPublishesIndexerDelete(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	runAccountChange(t, pub, model.CDCChangeDelete, sfid("org-idx"))

	require.Len(t, pub.indexerMessages, 1, "the index tombstone must still be published")
	assert.Equal(t, "deleted", pub.indexerAction(0))
	data, isStr := pub.indexerDataIsString(0)
	assert.True(t, isStr, "delete indexer data must remain the object ID string")
	assert.Equal(t, sfid("org-idx"), data)
}

// TestCDCConsumer_Asset_Delete_PublishesDeleteAccess covers the membership
// purge. Unlike the b2b_org path this branch published no FGA message at all
// before the change, so nothing is being replaced.
func TestCDCConsumer_Asset_Delete_PublishesDeleteAccess(t *testing.T) {
	for _, ct := range []model.CDCChangeType{model.CDCChangeDelete, model.CDCChangeGapDelete} {
		t.Run(string(ct), func(t *testing.T) {
			pub := &subjectCapturingPublisher{}
			runAssetChange(t, pub, ct, sfid("pm-purge"))

			assert.Equal(t, []string{sfid("pm-purge")}, pub.deleteAccessUIDs(t, "project_membership"),
				"a genuinely deleted membership must have its tuples withdrawn")
			assert.Zero(t, pub.updateAccessCount(),
				"the membership delete path writes no update_access")
		})
	}
}

// TestCDCConsumer_Asset_Delete_StillPublishesIndexerDelete pins the same
// alongside-not-instead-of property for the membership path.
func TestCDCConsumer_Asset_Delete_StillPublishesIndexerDelete(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	runAssetChange(t, pub, model.CDCChangeDelete, sfid("pm-idx"))

	require.Len(t, pub.indexerMessages, 1, "the index tombstone must still be published")
	assert.Equal(t, "deleted", pub.indexerAction(0))
	data, isStr := pub.indexerDataIsString(0)
	assert.True(t, isStr, "delete indexer data must remain the object ID string")
	assert.Equal(t, sfid("pm-idx"), data)
}

// ── Absence must never withdraw access ───────────────────────────────────────
//
// These tests make the delete/absence distinction non-vacuous. Before the purge
// was added they would all pass trivially. They assert the constraint that a
// record merely missing from the periodic query — an org whose membership
// lapsed, a membership whose Product2.Family flipped off — keeps every tuple.

// runAbsentBatch drives an upsert event in which one ID comes back from SOQL and
// one does not, exercising the convergence path for the absent ID.
func runAbsentAccountBatch(t *testing.T, pub *subjectCapturingPublisher) (present, absent string) {
	t.Helper()
	present, absent = sfid("org-live"), sfid("org-lapsed")
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{present, absent}, ReplayID: []byte("us3a")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{{UID: present}}}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
	return present, absent
}

func runAbsentAssetBatch(t *testing.T, pub *subjectCapturingPublisher) (present, absent string) {
	t.Helper()
	present, absent = sfid("pm-live"), sfid("pm-lapsed")
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{present, absent}, ReplayID: []byte("us3b")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{{UID: present}}}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))
	return present, absent
}

// TestCDCConsumer_Account_Absent_PublishesNoDeleteAccess is the guard against
// the worst failure mode this change could introduce: stripping a live
// customer's administrators because a membership renewal lapsed.
func TestCDCConsumer_Account_Absent_PublishesNoDeleteAccess(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	runAbsentAccountBatch(t, pub)

	assert.Empty(t, pub.deleteAccessUIDs(t, "b2b_org"),
		"an org absent from SOQL may still exist — purging it locks out live admins")
}

// TestCDCConsumer_Account_DroppedByReader_DeletesIndexKeepsGrants: an Account
// the batch reader omits without a conversion error (soft-deleted, or
// reclassified to an ineligible record type; the reader-side filtering is
// covered in the salesforce package) must leave the index and keep its grants.
func TestCDCConsumer_Account_DroppedByReader_DeletesIndexKeepsGrants(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	reclassified := sfid("org-now-partner")
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{reclassified}, ReplayID: []byte("rc-partner")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"admin-team-uid",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	require.Len(t, pub.indexerMessages, 1)
	assert.Equal(t, "deleted", pub.indexerAction(0), "an ineligible Account must leave the index")
	assert.Empty(t, pub.deleteAccessUIDs(t, "b2b_org"), "an ineligible Account keeps its grants")
}

// TestCDCConsumer_Account_NonMemberCompany_PublishesIndexAndTeamGrant: a
// Company Account with no membership is eligible, so creating or editing it
// indexes it and grants the global org admin team.
func TestCDCConsumer_Account_NonMemberCompany_PublishesIndexAndTeamGrant(t *testing.T) {
	for _, change := range []model.CDCChangeType{model.CDCChangeCreate, model.CDCChangeUpdate} {
		t.Run(string(change), func(t *testing.T) {
			org := &model.B2BOrg{UID: sfid("org-non-member"), Name: "Non-member Co", IsMember: false}
			pub := &subjectCapturingPublisher{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{
					{Entity: "Account", ChangeType: change, RecordIDs: []string{org.UID}, ReplayID: []byte("nm")},
				}},
				&fakeB2BOrgReader{org: org},
				&mock.MockCacheInvalidator{},
				pub,
				"admin-team-uid",
				svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
			)
			require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

			require.Len(t, pub.indexerMessages, 1)
			assert.Equal(t, "updated", pub.indexerAction(0), "the Account path publishes updated for create and edit")
			var granted bool
			for _, data := range pub.b2bOrgUpdateAccess(t) {
				if data.UID == org.UID && len(data.References["global_org_admin"]) > 0 {
					granted = true
				}
			}
			assert.True(t, granted, "the non-member org must receive the global org admin team grant")
		})
	}
}

func TestCDCConsumer_Asset_Absent_PublishesNoDeleteAccess(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	runAbsentAssetBatch(t, pub)

	assert.Empty(t, pub.deleteAccessUIDs(t, "project_membership"),
		"a membership absent from SOQL may still exist")
}

// TestCDCConsumer_Absent_PublishesNoFGAMessageAtAll. The absent path
// previously sent an update_access stub in which every relation landed in
// ExcludeRelations, so it reconciled nothing while looking like it did. Removing
// it makes this stronger assertion available: the convergence path is inert with
// respect to authorization, so no future edit can widen it by accident.
func TestCDCConsumer_Absent_PublishesNoFGAMessageAtAll(t *testing.T) {
	// The record SOQL did return reconciles normally in the same batch, so the
	// assertion is keyed on the absent UID rather than on a message count.
	t.Run("b2b_org", func(t *testing.T) {
		pub := &subjectCapturingPublisher{}
		_, absent := runAbsentAccountBatch(t, pub)
		assert.NotContains(t, pub.allAccessUIDs(t), absent,
			"the absent path must emit no FGA message of any operation")
	})

	t.Run("project_membership", func(t *testing.T) {
		pub := &subjectCapturingPublisher{}
		_, absent := runAbsentAssetBatch(t, pub)
		assert.NotContains(t, pub.allAccessUIDs(t), absent,
			"the absent path must emit no FGA message of any operation")
	})
}

// TestCDCConsumer_Absent_StillPublishesIndexerDelete confirms the change is
// scoped to authorization. Index convergence on absence is unchanged, because a
// tombstoned document is cheaply rebuilt while a revoked grant is not.
func TestCDCConsumer_Absent_StillPublishesIndexerDelete(t *testing.T) {
	pub := &subjectCapturingPublisher{}
	runAbsentAccountBatch(t, pub)

	require.Len(t, pub.indexerMessages, 2, "both IDs must produce an indexer event")
	assert.Equal(t, "deleted", pub.indexerAction(0), "the absent ID is still tombstoned")
	assert.Equal(t, "updated", pub.indexerAction(1))
}

// TestCDCConsumer_MixedBatch_PurgesOnlyTheDeletedRecord is the discriminating
// test: both records converge through the same handler, and only the genuinely
// deleted one may lose its tuples. A regression that routed absence to the
// delete entry point would pass every single-path test above and fail here.
func TestCDCConsumer_MixedBatch_PurgesOnlyTheDeletedRecord(t *testing.T) {
	deleted, present, absent := sfid("org-gone"), sfid("org-still-here"), sfid("org-no-membership")
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{deleted}, ReplayID: []byte("mix1")},
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{present, absent}, ReplayID: []byte("mix2")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{{UID: present}}}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{deleted}, pub.deleteAccessUIDs(t, "b2b_org"),
		"exactly one purge, carrying the deleted record's UID and no other")
}

// TestCDCConsumer_Undelete_PublishesNoDeleteAccess raises the stakes on an
// existing invariant. isDelete uses exact equality rather than HasSuffix so
// UNDELETE is not caught; before this change a mis-route wrote a spurious index
// tombstone, but now it would purge every tuple from a live restored object.
// The existing UNDELETE test asserts the upsert path fires — this asserts the
// delete path stays silent, which is the half that now carries the risk.
func TestCDCConsumer_Undelete_PublishesNoDeleteAccess(t *testing.T) {
	t.Run("Account", func(t *testing.T) {
		pub := &subjectCapturingPublisher{}
		runAccountChange(t, pub, model.CDCChangeUndelete, sfid("org-restored"))
		assert.Empty(t, pub.deleteAccessUIDs(t, "b2b_org"),
			"UNDELETE restores a record — purging it would strip a live object")
	})

	t.Run("Asset", func(t *testing.T) {
		pub := &subjectCapturingPublisher{}
		runAssetChange(t, pub, model.CDCChangeUndelete, sfid("pm-restored"))
		assert.Empty(t, pub.deleteAccessUIDs(t, "project_membership"),
			"UNDELETE restores a record — purging it would strip a live object")
	})
}

// TestCDCConsumer_Delete_PublishFailureDoesNotStrandBatch. The delete-path
// handlers now return the publish error rather than swallowing it — per
// MemberPublisher's own delete policy (port.MemberPublisher), and because
// /admin/reindex cannot repair a dropped purge (a genuinely deleted record
// reindexes as outcomeNotFound, which clears any repair marker without
// re-emitting delete_access). This test package is external (service_test)
// and cdc_consumer.go's handleAccountDelete/handleAssetDelete are
// unexported, so the returned error itself isn't assertable from here;
// what this test proves is the property that made swallowing look
// necessary in the first place — that dispatchEntity's per-ID loop already
// logs and continues rather than aborting the event on a handler error, so
// propagating the error carries no batch-stranding risk.
//
// It also asserts the durable side effect that replaces the old "log and
// hope" recovery story: on a publish failure the exact (type, uid) is written
// to the CDC repair queue under a delete-specific type so an operator can
// find and manually re-purge it. This is deliberately not an automated
// retry — reindexItem's targeted repair re-fetches and re-upserts the live
// Salesforce record, which cannot repair a purge for the reason above.
func TestCDCConsumer_Delete_PublishFailureDoesNotStrandBatch(t *testing.T) {
	first, second := sfid("org-fail-1"), sfid("org-fail-2")
	pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
	repair := &mock.MockCDCRepairStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{first, second}, ReplayID: []byte("errpub")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCRepairStore(repair),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}),
		"a failed FGA publish must not fail the event")
	assert.Equal(t, []string{first, second}, pub.deleteAccessUIDs(t, "b2b_org"),
		"the second record must still be attempted after the first publish fails")
	assert.Len(t, pub.indexerMessages, 2, "index convergence must be unaffected")

	assert.Equal(t, []string{first, second}, repairPutsOfType(repair, constants.ReindexTypeB2BOrgDeleteAccess),
		"each failed delete_access publish must be durably recorded for manual recovery, under the delete-specific type")
	assert.Equal(t, []string{first, second}, repairPutsOfType(repair, "b2b_org"),
		"the index delete it shared a flush with is unconfirmed too")
}

// TestCDCConsumer_AssetDelete_PublishFailureRecordsRepairMarker mirrors the
// b2b_org case above for project_membership.
func TestCDCConsumer_AssetDelete_PublishFailureRecordsRepairMarker(t *testing.T) {
	id := sfid("pm-fail")
	pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
	repair := &mock.MockCDCRepairStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeDelete, RecordIDs: []string{id}, ReplayID: []byte("pmerrpub")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCRepairStore(repair),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{id}, repairPutsOfType(repair, constants.ReindexTypeProjectMembershipDeleteAccess))
}

// flakyRepairStore fails a fixed number of leading delete_access PutPending
// attempts, then delegates to the mock. Index-delete markers pass straight
// through uncounted: these tests measure the purge marker alone.
type flakyRepairStore struct {
	*mock.MockCDCRepairStore
	failFirst int
	attempts  int
}

func (s *flakyRepairStore) PutPending(ctx context.Context, reindexType, sfid string) error {
	if !strings.HasSuffix(reindexType, "_delete_access") {
		return s.MockCDCRepairStore.PutPending(ctx, reindexType, sfid)
	}
	s.attempts++
	if s.attempts <= s.failFirst {
		return errors.New("kv: transient write failure")
	}
	return s.MockCDCRepairStore.PutPending(ctx, reindexType, sfid)
}

// TestCDCConsumer_Delete_MarkerWriteRetry verifies that a transient KV failure
// cannot silently discard the only durable record of an unconfirmed purge.
func TestCDCConsumer_Delete_MarkerWriteRetry(t *testing.T) {
	t.Run("transient failure", func(t *testing.T) {
		id := sfid("org-transient")
		pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
		repair := &flakyRepairStore{MockCDCRepairStore: &mock.MockCDCRepairStore{}, failFirst: 2}
		consumer := newTestCDCConsumer(
			&fakeCDCSubscriber{events: []model.CDCEvent{{
				Entity: "Account", ChangeType: model.CDCChangeDelete,
				RecordIDs: []string{id}, ReplayID: []byte("transient"),
			}}},
			&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
			svc.WithCDCRepairStore(repair),
		)

		require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
		assert.Equal(t, 3, repair.attempts)
		assert.Equal(t, []string{id}, repairPutsOfType(repair.MockCDCRepairStore, constants.ReindexTypeB2BOrgDeleteAccess))
	})

	t.Run("persistent failure uses bounded attempts per event retry", func(t *testing.T) {
		pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
		repair := &flakyRepairStore{MockCDCRepairStore: &mock.MockCDCRepairStore{}, failFirst: 1000}
		consumer := newTestCDCConsumer(
			&fakeCDCSubscriber{events: []model.CDCEvent{{
				Entity: "Account", ChangeType: model.CDCChangeDelete,
				RecordIDs: []string{sfid("org-kvdown")}, ReplayID: []byte("kvdown"),
			}}},
			&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
			svc.WithCDCRepairStore(repair),
		)

		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, consumer.Run(ctx, "/data/AccountChangeEvent", &fakeReplayStore{}),
			context.DeadlineExceeded)
		assert.GreaterOrEqual(t, repair.attempts, 3)
		assert.Zero(t, repair.attempts%3)
		assert.Empty(t, repairPutsOfType(repair.MockCDCRepairStore, constants.ReindexTypeB2BOrgDeleteAccess))
	})
}

// TestCDCConsumer_Delete_DeliveryConfirmation verifies broker receipt because
// Access returning nil only proves that the purge reached the local connection.
func TestCDCConsumer_Delete_DeliveryConfirmation(t *testing.T) {
	t.Run("flush failure records repair marker", func(t *testing.T) {
		for _, tc := range []struct {
			entity, channel, reindexType string
		}{
			{"Account", "/data/AccountChangeEvent", constants.ReindexTypeB2BOrgDeleteAccess},
			{"Asset", "/data/AssetChangeEvent", constants.ReindexTypeProjectMembershipDeleteAccess},
		} {
			t.Run(tc.entity, func(t *testing.T) {
				id := sfid("flush-fail")
				pub := &subjectCapturingPublisher{flushErr: errors.New("nats: connection closed")}
				repair := &mock.MockCDCRepairStore{}
				consumer := newTestCDCConsumer(
					&fakeCDCSubscriber{events: []model.CDCEvent{{
						Entity: tc.entity, ChangeType: model.CDCChangeDelete,
						RecordIDs: []string{id}, ReplayID: []byte("flusherr"),
					}}},
					&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
					svc.WithCDCRepairStore(repair),
				)

				require.NoError(t, consumer.Run(context.Background(), tc.channel, &fakeReplayStore{}))
				assert.Contains(t, pub.access, constants.FGASyncDeleteAccessSubject)
				assert.Equal(t, []string{id}, repairPutsOfType(repair, tc.reindexType))
			})
		}
	})

	t.Run("success flushes and leaves no marker", func(t *testing.T) {
		pub := &subjectCapturingPublisher{}
		repair := &mock.MockCDCRepairStore{}
		consumer := newTestCDCConsumer(
			&fakeCDCSubscriber{events: []model.CDCEvent{{
				Entity: "Account", ChangeType: model.CDCChangeDelete,
				RecordIDs: []string{sfid("flush-ok")}, ReplayID: []byte("flushok"),
			}}},
			&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
			svc.WithCDCRepairStore(repair),
		)

		require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
		assert.Equal(t, 1, pub.flushCount)
		assert.Empty(t, repair.Puts)
	})

	for _, tc := range []struct {
		name string
		pub  *subjectCapturingPublisher
	}{
		{"flush failure without repair store", &subjectCapturingPublisher{flushErr: errors.New("nats: connection closed")}},
		{"publish failure without repair store", &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{
					Entity: "Account", ChangeType: model.CDCChangeDelete,
					RecordIDs: []string{sfid(tc.name)}, ReplayID: []byte(tc.name),
				}}},
				&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, tc.pub, "",
			)

			assert.NotPanics(t, func() {
				require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
			})
		})
	}
}

// TestCDCConsumer_ProjectRole_Delete_PublishesNoDeleteAccess. Key
// contacts are deliberately excluded from the purge: a contact grants one
// person the key_contact relation on a membership that usually outlives them,
// so the correct revocation is the targeted member_remove this path already
// sends. A delete_access would carry the membership UID and strip every other
// principal from a live object.
func TestCDCConsumer_ProjectRole_Delete_PublishesNoDeleteAccess(t *testing.T) {
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Project_Role__c", ChangeType: model.CDCChangeDelete, RecordIDs: []string{sfid("kc-purge")}, ReplayID: []byte("kcdel")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

	assert.False(t, pub.hasAccess(constants.FGASyncDeleteAccessSubject),
		"key contacts are revoked by a targeted member_remove, never by a whole-object purge")
}

// ── Lost purges hold the cursor; restores rebuild grants ─────────────────────

// TestCDCConsumer_Delete_UnrecordedFirstPurgeRetriesInProcess verifies the
// first event does not depend on a previously persisted replay cursor.
func TestCDCConsumer_Delete_UnrecordedFirstPurgeRetriesInProcess(t *testing.T) {
	for _, tc := range []struct{ entity, channel string }{
		{"Account", "/data/AccountChangeEvent"},
		{"Asset", "/data/AssetChangeEvent"},
	} {
		t.Run(tc.entity, func(t *testing.T) {
			pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
			repair := &flakyRepairStore{MockCDCRepairStore: &mock.MockCDCRepairStore{}, failFirst: 3}
			replay := &fakeReplayStore{}

			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{
					{Entity: tc.entity, ChangeType: model.CDCChangeDelete,
						RecordIDs: []string{sfid("purge-lost")}, ReplayID: []byte("lost")},
				}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				pub,
				"",
				svc.WithCDCRepairStore(repair),
			)

			require.NoError(t, consumer.Run(context.Background(), tc.channel, replay))

			assert.Equal(t, 4, repair.attempts,
				"the same first event must run again after its initial marker attempts are exhausted")
			require.Len(t, repairPutsOfType(repair.MockCDCRepairStore, map[string]string{
				"Account": constants.ReindexTypeB2BOrgDeleteAccess,
				"Asset":   constants.ReindexTypeProjectMembershipDeleteAccess,
			}[tc.entity]), 1)
			assert.Equal(t, []byte("lost"), replay.saved,
				"the first event advances only after its failed purge is durably recorded")
		})
	}
}

// TestCDCConsumer_Delete_RecordedPurgeStillAdvancesReplayCursor guards the other
// side of the rule. Holding the cursor is a heavy remedy — it stalls every later
// commit in the run — so it must fire only when the purge is genuinely
// unrecoverable. A failed purge whose marker landed is already durably captured
// and an operator can replay it from the repair bucket, so the stream must not
// stall on it.
func TestCDCConsumer_Delete_RecordedPurgeStillAdvancesReplayCursor(t *testing.T) {
	pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
	repair := &mock.MockCDCRepairStore{}
	replay := &fakeReplayStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete,
				RecordIDs: []string{sfid("purge-recorded")}, ReplayID: []byte("recorded")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCRepairStore(repair),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

	require.Len(t, repairPutsOfType(repair, constants.ReindexTypeB2BOrgDeleteAccess), 1, "precondition: the recovery marker must have landed")
	assert.Len(t, replay.savedAll, 1,
		"a failed purge that IS durably recorded needs no redelivery, so it must not stall the stream")
}

func TestCDCConsumer_Delete_RetryCompletesBeforeLaterEvents(t *testing.T) {
	org := &model.B2BOrg{UID: sfid("org-after")}
	pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
	replay := &fakeReplayStore{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete,
				RecordIDs: []string{sfid("purge-lost")}, ReplayID: []byte("lost")},
			// A later event that handles cleanly and would otherwise commit.
			{Entity: "Account", ChangeType: model.CDCChangeUpdate,
				RecordIDs: []string{sfid("org-after")}, ReplayID: []byte("after")},
		}},
		&fakeB2BOrgReader{org: org},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCRepairStore(&flakyRepairStore{
			MockCDCRepairStore: &mock.MockCDCRepairStore{},
			failFirst:          3,
		}),
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

	assert.Equal(t, [][]byte{[]byte("lost"), []byte("after")}, replay.savedAll,
		"the incomplete event must finish and commit before the next event is consumed")
}

// TestCDCConsumer_Delete_RedeliveredPurgeIsHarmless is what makes holding the
// cursor safe at all. The hold exists to force redelivery, so if replaying a
// purge were not idempotent the remedy would be worse than the fault. This is
// asserted rather than assumed because the whole cursor-hold design rests on it.
func TestCDCConsumer_Delete_RedeliveredPurgeIsHarmless(t *testing.T) {
	id := sfid("org-replayed")
	pub := &subjectCapturingPublisher{}

	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{id}, ReplayID: []byte("p1")},
			{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{id}, ReplayID: []byte("p1")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{id, id}, pub.deleteAccessUIDs(t, "b2b_org"),
		"a redelivered purge re-publishes the same withdrawal for the same UID — repeating it changes nothing")
}

// acceptedUser builds an accepted settings principal — the only kind that
// carries an FGA tuple, and therefore the only kind a restore may rebuild.
func acceptedUser(username, invitedAs string) model.B2BOrgUser {
	return model.B2BOrgUser{
		Email:        username + "@example.com",
		Username:     username,
		InvitedAs:    invitedAs,
		InviteStatus: model.InviteStatusAccepted,
	}
}

// b2bOrgUpdateAccess returns the access data of every b2b_org update_access
// message captured, in order.
func (p *subjectCapturingPublisher) b2bOrgUpdateAccess(t *testing.T) []fgatypes.GenericAccessData {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	var out []fgatypes.GenericAccessData
	for _, raw := range p.accessMessages {
		msg, ok := raw.(fgatypes.GenericFGAMessage)
		if !ok || msg.ObjectType != "b2b_org" || msg.Operation != "update_access" {
			continue
		}
		data, ok := msg.Data.(fgatypes.GenericAccessData)
		require.True(t, ok, "update_access must carry GenericAccessData")
		out = append(out, data)
	}
	return out
}

// restoredOrgConsumer wires a consumer for an org restore with the given
// settings record, which may be nil to represent no record at all.
func restoredOrgConsumer(pub *subjectCapturingPublisher, org *model.B2BOrg,
	settings port.B2BOrgSettingsReader, changeType model.CDCChangeType) *svc.CDCConsumer {
	opts := []svc.CDCConsumerOption{
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	}
	if settings != nil {
		opts = append(opts, svc.WithCDCB2BOrgSettingsReader(settings))
	}
	return newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: changeType,
				RecordIDs: []string{org.UID}, ReplayID: []byte("undel")},
		}},
		&fakeB2BOrgReader{org: org},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		opts...,
	)
}

type failingB2BOrgSettingsReader struct {
	err error
}

func (r *failingB2BOrgSettingsReader) GetSettings(
	_ context.Context,
	_ string,
) (*model.B2BOrgSettings, uint64, error) {
	return nil, 0, r.err
}

func (r *failingB2BOrgSettingsReader) ListSettingsOrgUIDs(context.Context) ([]string, error) {
	return nil, r.err
}

// TestCDCConsumer_Account_Undelete_RebuildsWriterAndAuditorGrants verifies org
// restoration. The ordinary upsert passes nil for both relations, which
// preserves whatever tuples exist — correct for a normal update, but after a
// purge there is nothing left to preserve, so the administrators stay locked
// out. The settings record survives the purge (delete_access withdraws FGA
// tuples, not KV records) and is the authoritative source for rebuilding them.
func TestCDCConsumer_Account_Undelete_RebuildsWriterAndAuditorGrants(t *testing.T) {
	for _, changeType := range []model.CDCChangeType{
		model.CDCChangeUndelete,
		model.CDCChangeGapUndelete,
	} {
		t.Run(string(changeType), func(t *testing.T) {
			id := sfid("org-restored")
			org := &model.B2BOrg{UID: id}
			settings := mock.NewMockB2BOrgSettings()
			settings.Seed(id, &model.B2BOrgSettings{
				UID:      id,
				Writers:  []model.B2BOrgUser{acceptedUser("wuser", "writer")},
				Auditors: []model.B2BOrgUser{acceptedUser("auser", "auditor")},
			}, 1)

			pub := &subjectCapturingPublisher{}
			replay := &fakeReplayStore{}
			consumer := restoredOrgConsumer(pub, org, settings, changeType)
			require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

			var restored *fgatypes.GenericAccessData
			for i, data := range pub.b2bOrgUpdateAccess(t) {
				if len(data.Relations["writer"]) > 0 {
					restored = &pub.b2bOrgUpdateAccess(t)[i]
					break
				}
			}
			require.NotNil(t, restored, "a restored org must republish its per-user grants")

			assert.Equal(t, []string{"wuser"}, restored.Relations["writer"])
			assert.Equal(t, []string{"auser"}, restored.Relations["auditor"])
			assert.NotContains(t, restored.ExcludeRelations, "writer",
				"writer must be full-synced, not excluded — an excluded relation preserves nothing after a purge")
			assert.NotContains(t, restored.ExcludeRelations, "auditor")
			assert.Equal(t, 1, pub.flushCount, "restored grants must be confirmed delivered before cursor advancement")
			assert.Equal(t, []byte("undel"), replay.saved)
		})
	}
}

func TestCDCConsumer_Account_Undelete_RebuildsCompleteManagedAccess(t *testing.T) {
	orgUID := sfid("org-restored-full")
	parentUID := sfid("org-parent")
	childUID := sfid("org-child")
	siblingUID := sfid("org-sibling")
	org := &model.B2BOrg{UID: orgUID, ParentUID: parentUID}
	settings := mock.NewMockB2BOrgSettings()
	settings.Seed(orgUID, &model.B2BOrgSettings{
		UID:      orgUID,
		Writers:  []model.B2BOrgUser{acceptedUser("wuser", "writer")},
		Auditors: []model.B2BOrgUser{acceptedUser("auser", "auditor")},
	}, 1)
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	reader := &fakeB2BOrgReader{org: org, childMap: map[string][]string{
		orgUID:    {childUID},
		parentUID: {orgUID, siblingUID},
	}}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Account", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{orgUID}, ReplayID: []byte("full-restore"),
		}}},
		reader,
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
		svc.WithCDCB2BOrgSettingsReader(settings),
		svc.WithCDCGlobalOrgAdminTeamName("global_org_admin"),
		svc.WithCDCB2BOrgAuditorTeams([]string{"org-auditors"}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))

	byUID := make(map[string][]fgatypes.GenericAccessData)
	for _, data := range pub.b2bOrgUpdateAccess(t) {
		byUID[data.UID] = append(byUID[data.UID], data)
	}
	assert.Contains(t, byUID[orgUID], fgatypes.GenericAccessData{
		UID: orgUID,
		References: map[string][]string{
			"global_org_admin": {"team:global_org_admin#member"},
			"auditor":          {"team:org-auditors#member"},
		},
		Relations:        map[string][]string{"writer": {"wuser"}, "auditor": {"auser"}},
		ExcludeRelations: []string{"parent", "child", "membership"},
	})
	assert.Contains(t, byUID[orgUID], fgatypes.GenericAccessData{
		UID: orgUID, References: map[string][]string{"parent": {"b2b_org:" + parentUID}},
		ExcludeRelations: []string{"global_org_admin", "auditor", "writer", "owner", "membership", "child"},
	})
	assert.Contains(t, byUID[orgUID], fgatypes.GenericAccessData{
		UID: orgUID, References: map[string][]string{"child": {"b2b_org:" + childUID}},
		ExcludeRelations: []string{"global_org_admin", "auditor", "writer", "owner", "membership", "parent"},
	})
	assert.Equal(t, 1, pub.flushCount)
	assert.Equal(t, []byte("full-restore"), replay.saved)
	assert.Zero(t, reader.getCallCount.Load(), "restore must not perform unused per-record old-state reads")
}

func TestCDCConsumer_Account_Undelete_RetriesOwnChildPublishFailure(t *testing.T) {
	orgUID := sfid("org-child-retry")
	childUID := sfid("child-retry")
	org := &model.B2BOrg{UID: orgUID}
	pub := &subjectCapturingPublisher{}
	childAttempts := 0
	pub.beforeAccess = func(subject string, msg any) error {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		if subject != constants.FGASyncUpdateAccessSubject || !ok || fgaMsg.ObjectType != "b2b_org" {
			return nil
		}
		data, ok := fgaMsg.Data.(fgatypes.GenericAccessData)
		if !ok || len(data.References["child"]) == 0 {
			return nil
		}
		childAttempts++
		if childAttempts == 1 {
			return errors.New("nats: connection closed")
		}
		return nil
	}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Account", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{orgUID}, ReplayID: []byte("child-retry"),
		}}},
		&fakeB2BOrgReader{org: org, childMap: map[string][]string{orgUID: {childUID}}},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))
	assert.Equal(t, 2, childAttempts)
	assert.Equal(t, 2, pub.flushCount)
	assert.Equal(t, []byte("child-retry"), replay.saved)
}

func TestCDCConsumer_Account_Undelete_HierarchyReadFailurePublishesNoPartialHierarchy(t *testing.T) {
	orgUID := sfid("org-hierarchy-read")
	org := &model.B2BOrg{UID: orgUID, ParentUID: sfid("org-parent")}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Account", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{orgUID}, ReplayID: []byte("hierarchy-read"),
		}}},
		&fakeB2BOrgReader{
			org:      org,
			childMap: map[string][]string{orgUID: {sfid("partial-child")}},
			batchErr: errors.New("salesforce: hierarchy query failed"),
		},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
	)

	requireAuthorizationRetry(t, consumer, "/data/AccountChangeEvent", replay)
	for _, data := range pub.b2bOrgUpdateAccess(t) {
		assert.Empty(t, data.References["parent"])
		assert.Empty(t, data.References["child"],
			"partial hierarchy data must not full-sync and temporarily revoke valid edges")
	}
}

func TestCDCConsumer_Account_RestoreDeliveryFailureHoldsReplayCursor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*subjectCapturingPublisher)
	}{
		{"publish failure", func(pub *subjectCapturingPublisher) {
			pub.accessErr = errors.New("nats: connection closed")
		}},
		{"flush failure", func(pub *subjectCapturingPublisher) {
			pub.flushErr = errors.New("nats: flush timeout")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := sfid("org-restore-delivery")
			org := &model.B2BOrg{UID: id}
			settings := mock.NewMockB2BOrgSettings()
			settings.Seed(id, &model.B2BOrgSettings{
				UID:     id,
				Writers: []model.B2BOrgUser{acceptedUser("wuser", "writer")},
			}, 1)

			pub := &subjectCapturingPublisher{}
			tc.configure(pub)
			replay := &fakeReplayStore{}
			consumer := restoredOrgConsumer(pub, org, settings, model.CDCChangeUndelete)
			requireAuthorizationRetry(t, consumer, "/data/AccountChangeEvent", replay)
			if tc.name == "flush failure" {
				assert.GreaterOrEqual(t, pub.flushCount, 1)
			} else {
				assert.Zero(t, pub.flushCount, "nothing accepted for restore means there is nothing to flush")
			}
		})
	}
}

func TestCDCConsumer_Account_RestoreSettingsFailureHoldsReplayCursor(t *testing.T) {
	id := sfid("org-settings-fail")
	org := &model.B2BOrg{UID: id}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := restoredOrgConsumer(pub, org,
		&failingB2BOrgSettingsReader{err: errors.New("kv: unavailable")},
		model.CDCChangeUndelete,
	)

	requireAuthorizationRetry(t, consumer, "/data/AccountChangeEvent", replay)
}

func TestCDCConsumer_RestoreRecordFetchFailureHoldsReplayCursor(t *testing.T) {
	for _, tc := range []struct {
		entity       string
		readerOption svc.CDCConsumerOption
	}{
		{"Account", svc.WithCDCAccountBatchReader(
			&mock.MockAccountBatchReader{Err: errors.New("salesforce: unavailable")})},
		{"Asset", svc.WithCDCMembershipBatchReader(
			&mock.MockMembershipBatchReader{Err: errors.New("salesforce: unavailable")})},
	} {
		t.Run(tc.entity, func(t *testing.T) {
			id := sfid(tc.entity + "-restore-fetch")
			replay := &fakeReplayStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{
					Entity: tc.entity, ChangeType: model.CDCChangeUndelete,
					RecordIDs: []string{id}, ReplayID: []byte("fetch-fail"),
				}}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				&subjectCapturingPublisher{},
				"",
				tc.readerOption,
			)

			requireAuthorizationRetry(t, consumer, "/data/"+tc.entity+"ChangeEvent", replay)
		})
	}
}

func TestCDCConsumer_RestoreAbsentNonQualifyingRecordAdvancesReplayCursor(t *testing.T) {
	for _, tc := range []struct {
		entity       string
		readerOption svc.CDCConsumerOption
	}{
		{"Account", svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{})},
		{"Asset", svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{})},
	} {
		t.Run(tc.entity, func(t *testing.T) {
			id := sfid(tc.entity + "-restore-absent")
			pub := &subjectCapturingPublisher{}
			replay := &fakeReplayStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{
					Entity: tc.entity, ChangeType: model.CDCChangeUndelete,
					RecordIDs: []string{id}, ReplayID: []byte("absent"),
				}}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				pub,
				"",
				tc.readerOption,
			)

			require.NoError(t, consumer.Run(context.Background(), "/data/"+tc.entity+"ChangeEvent", replay))
			assert.Equal(t, []byte("absent"), replay.saved,
				"a record outside the managed membership projection must not stall the shared CDC channel")
			assert.False(t, pub.hasAccess(constants.FGASyncDeleteAccessSubject),
				"restore absence converges only the index and must never withdraw authorization")
		})
	}
}

func TestCDCConsumer_RestoreDeterministicConversionFailureAdvancesReplayCursor(t *testing.T) {
	for _, tc := range []struct {
		entity       string
		readerOption func(string) svc.CDCConsumerOption
	}{
		{"Account", func(id string) svc.CDCConsumerOption {
			return svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{ConvErrSFIDs: []string{id}})
		}},
		{"Asset", func(id string) svc.CDCConsumerOption {
			return svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{ConvErrSFIDs: []string{id}})
		}},
	} {
		t.Run(tc.entity, func(t *testing.T) {
			id := sfid(tc.entity + "-restore-convert")
			replay := &fakeReplayStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{
					Entity: tc.entity, ChangeType: model.CDCChangeUndelete,
					RecordIDs: []string{id}, ReplayID: []byte("convert"),
				}}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				&subjectCapturingPublisher{},
				"",
				tc.readerOption(id),
			)

			require.NoError(t, consumer.Run(context.Background(), "/data/"+tc.entity+"ChangeEvent", replay))
			assert.Equal(t, []byte("convert"), replay.saved,
				"a deterministic conversion failure is logged by the reader and must not stall every CDC entity")
		})
	}
}

func TestCDCConsumer_Account_FirstRestoreRetriesBeforeLaterEvents(t *testing.T) {
	id := sfid("org-restore-latch")
	org := &model.B2BOrg{UID: id}
	settings := mock.NewMockB2BOrgSettings()
	settings.Seed(id, &model.B2BOrgSettings{
		UID:     id,
		Writers: []model.B2BOrgUser{acceptedUser("wuser", "writer")},
	}, 1)

	pub := &subjectCapturingPublisher{}
	restoreAttempts := 0
	pub.beforeAccess = func(subject string, msg any) error {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		if !ok || subject != constants.FGASyncUpdateAccessSubject {
			return nil
		}
		data, ok := fgaMsg.Data.(fgatypes.GenericAccessData)
		if ok && len(data.Relations["writer"]) > 0 {
			restoreAttempts++
			if restoreAttempts == 1 {
				return errors.New("nats: connection closed")
			}
		}
		return nil
	}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUndelete, RecordIDs: []string{id}, ReplayID: []byte("restore")},
			{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: []string{id}, ReplayID: []byte("later")},
		}},
		&fakeB2BOrgReader{org: org},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
		svc.WithCDCB2BOrgSettingsReader(settings),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", replay))
	assert.Equal(t, 2, restoreAttempts, "the first restore must retry in process")
	assert.Equal(t, [][]byte{[]byte("restore"), []byte("later")}, replay.savedAll,
		"the failed restore must complete before a later event advances the cursor")
}

// TestCDCConsumer_Account_Undelete_NeverReapsGrants is the safety half of the
// same change, and the reason only non-empty lists are sent. A non-nil empty
// list means "replace with nothing", so an UNDELETE that followed no purge — a
// record deleted before this consumer was subscribed, then restored — would
// revoke grants that are still legitimate. Restoring never needs to reap.
func TestCDCConsumer_Account_Undelete_NeverReapsGrants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings *model.B2BOrgSettings
	}{
		{"no settings record", nil},
		{"only pending and revoked principals", &model.B2BOrgSettings{
			Writers: []model.B2BOrgUser{
				{Email: "p@example.com", InvitedAs: "writer", InviteStatus: model.InviteStatusPending},
				{Email: "r@example.com", Username: "ruser", InvitedAs: "writer", InviteStatus: model.InviteStatusRevoked},
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := sfid("org-noreap")
			org := &model.B2BOrg{UID: id}
			store := mock.NewMockB2BOrgSettings()
			if tc.settings != nil {
				store.Seed(id, tc.settings, 1)
			}

			pub := &subjectCapturingPublisher{}
			consumer := restoredOrgConsumer(pub, org, store, model.CDCChangeUndelete)
			require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

			for _, data := range pub.b2bOrgUpdateAccess(t) {
				assert.Empty(t, data.Relations["writer"],
					"a restore with no active principals must not publish an empty writer set — that would revoke, not restore")
				assert.Contains(t, data.ExcludeRelations, "writer",
					"writer must stay excluded so existing tuples are preserved")
			}
		})
	}
}

type projectResolverError struct {
	port.ProjectResolver
	err error
}

func (r projectResolverError) UIDFromSlug(context.Context, string) (string, error) {
	return "", r.err
}

func restoredMembership(uid string) *model.ProjectMembership {
	return &model.ProjectMembership{
		UID:        uid,
		B2BOrgUID:  sfid("org-" + uid),
		ProjectUID: "project-" + uid,
	}
}

type clearFailingGrantIndex struct {
	*mock.MockKeyContactGrantIndex
	puts int
}

func (i *clearFailingGrantIndex) Put(ctx context.Context, uid string, grant port.KeyContactGrant) error {
	i.puts++
	if i.puts == 2 {
		return errors.New("kv: marker clear failed")
	}
	return i.MockKeyContactGrantIndex.Put(ctx, uid, grant)
}

// TestCDCConsumer_Asset_Undelete_RebuildsKeyContactGrants verifies membership
// restoration. Salesforce is authoritative for current key contacts; the
// grant index can be incomplete for grants created before the index existed.
func TestCDCConsumer_Asset_Undelete_RebuildsKeyContactGrants(t *testing.T) {
	for _, changeType := range []model.CDCChangeType{
		model.CDCChangeUndelete,
		model.CDCChangeGapUndelete,
	} {
		t.Run(string(changeType), func(t *testing.T) {
			membershipUID := sfid("pm-restored")
			pm := restoredMembership(membershipUID)
			contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
				{UID: sfid("kc-one"), MembershipUID: membershipUID, Username: "alice"},
				{UID: sfid("kc-two"), MembershipUID: membershipUID, Username: "bob"},
				{UID: sfid("kc-three"), MembershipUID: membershipUID, Username: "carol"},
			}}
			grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
				sfid("kc-one"): {MembershipUID: membershipUID, Username: "alice", Revision: 1},
				sfid("kc-two"): {MembershipUID: membershipUID, Username: "bob", Revision: 1},
			}}

			pub := &subjectCapturingPublisher{}
			replay := &fakeReplayStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{
					{Entity: "Asset", ChangeType: changeType,
						RecordIDs: []string{membershipUID}, ReplayID: []byte("undel-pm")},
				}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				pub,
				"",
				svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
				svc.WithCDCKeyContactGrantIndex(grants),
				svc.WithCDCKeyContactsByMembershipReader(contacts),
			)

			require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

			var restored []string
			for i, subject := range pub.access {
				if subject != fgaconstants.GenericMemberPutSubject {
					continue
				}
				msg, ok := pub.accessMessages[i].(fgatypes.GenericFGAMessage)
				require.True(t, ok, "member_put payload must be a GenericFGAMessage")
				data, ok := msg.Data.(fgatypes.GenericMemberData)
				require.True(t, ok, "member_put must carry GenericMemberData")
				restored = append(restored, data.Username)
			}

			assert.ElementsMatch(t, []string{"alice", "bob", "carol"}, restored,
				"every current Salesforce key contact must be restored even when the grant index is incomplete")
			assert.Equal(t, 1, pub.flushCount, "all restored contacts must be confirmed by one trailing flush")
			assert.Equal(t, []byte("undel-pm"), replay.saved)
		})
	}

	t.Run("batch fetches once and keeps contacts with their membership", func(t *testing.T) {
		firstUID := sfid("pm-batch-one")
		secondUID := sfid("pm-batch-two")
		contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
			{UID: sfid("kc-batch-one"), MembershipUID: firstUID, Username: "alice"},
			{UID: sfid("kc-batch-two"), MembershipUID: secondUID, Username: "bob"},
		}}
		pub := &subjectCapturingPublisher{}
		consumer := newTestCDCConsumer(
			&fakeCDCSubscriber{events: []model.CDCEvent{{
				Entity: "Asset", ChangeType: model.CDCChangeUndelete,
				RecordIDs: []string{firstUID, secondUID}, ReplayID: []byte("batch-undel"),
			}}},
			&fakeB2BOrgReader{},
			&mock.MockCacheInvalidator{},
			pub,
			"",
			svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{
				restoredMembership(firstUID),
				restoredMembership(secondUID),
			}}),
			svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
			svc.WithCDCKeyContactsByMembershipReader(contacts),
		)

		require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

		assert.Equal(t, 1, contacts.Calls, "all restored memberships must share one Salesforce contact fetch")
		assert.ElementsMatch(t, []string{firstUID, secondUID}, contacts.AssetSFIDs)
		restoredByUser := make(map[string]string)
		for i, subject := range pub.access {
			if subject != fgaconstants.GenericMemberPutSubject {
				continue
			}
			msg := pub.accessMessages[i].(fgatypes.GenericFGAMessage)
			data := msg.Data.(fgatypes.GenericMemberData)
			restoredByUser[data.Username] = data.UID
		}
		assert.Equal(t, map[string]string{"alice": firstUID, "bob": secondUID}, restoredByUser)
	})
}

func TestCDCConsumer_Asset_Undelete_ConfirmsStructuralRestoreWithoutContacts(t *testing.T) {
	membershipUID := sfid("pm-structural")
	pm := &model.ProjectMembership{
		UID:        membershipUID,
		B2BOrgUID:  sfid("org-structural"),
		ProjectUID: "project-structural",
	}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("structural"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{pm},
		}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	var restored *fgatypes.GenericAccessData
	for _, message := range pub.fgaMessages(t) {
		if message.ObjectType != "project_membership" {
			continue
		}
		data, ok := message.Data.(fgatypes.GenericAccessData)
		require.True(t, ok)
		restored = &data
	}
	require.NotNil(t, restored)
	assert.Equal(t, []string{"b2b_org:" + pm.B2BOrgUID}, restored.References["b2b_org"])
	assert.Equal(t, []string{"project:" + pm.ProjectUID}, restored.References["project"])
	assert.Equal(t, 1, pub.flushCount,
		"the structural restore must be confirmed even when there are no key contacts")
	assert.Equal(t, []byte("structural"), replay.saved)
}

func TestCDCConsumer_Asset_Undelete_RetriesStructuralPublishFailure(t *testing.T) {
	membershipUID := sfid("pm-structural-retry")
	pm := restoredMembership(membershipUID)
	pub := &subjectCapturingPublisher{}
	attempts := 0
	pub.beforeAccess = func(subject string, msg any) error {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		if subject != constants.FGASyncUpdateAccessSubject || !ok ||
			fgaMsg.ObjectType != "project_membership" {
			return nil
		}
		attempts++
		if attempts == 1 {
			return errors.New("nats: connection closed")
		}
		return nil
	}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("structural-retry"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{pm},
		}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))
	assert.Equal(t, 2, attempts)
	assert.Equal(t, 1, pub.flushCount)
	assert.Equal(t, []byte("structural-retry"), replay.saved)
}

func TestCDCConsumer_Asset_Undelete_MissingSourceReferencesAdvances(t *testing.T) {
	membershipUID := sfid("pm-missing-refs")
	pm := &model.ProjectMembership{UID: membershipUID}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("missing-refs"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{pm},
		}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))
	assert.Equal(t, []byte("missing-refs"), replay.saved,
		"missing source associations are deterministic and must not stall the channel")
	assert.Equal(t, 1, pub.flushCount)
}

func TestCDCConsumer_Asset_Undelete_ProjectResolverFailureRetries(t *testing.T) {
	membershipUID := sfid("pm-resolver-fail")
	pm := &model.ProjectMembership{
		UID:         membershipUID,
		B2BOrgUID:   sfid("org-resolver-fail"),
		ProjectSlug: "unknown-project",
	}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("resolver-fail"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		&subjectCapturingPublisher{},
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{pm},
		}),
		svc.WithCDCProjectResolver(projectResolverError{err: errors.New("project service unavailable")}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)
}

func TestCDCConsumer_Asset_Undelete_ProjectNotFoundAdvances(t *testing.T) {
	membershipUID := sfid("pm-project-miss")
	pm := &model.ProjectMembership{
		UID:         membershipUID,
		B2BOrgUID:   sfid("org-project-miss"),
		ProjectSlug: "unknown-project",
	}
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("project-miss"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{pm},
		}),
		svc.WithCDCProjectResolver(projectResolverError{
			err: pkgerrors.NewNotFound("project not found"),
		}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))
	assert.Equal(t, []byte("project-miss"), replay.saved,
		"a definitive project miss cannot recover through retry")
	assert.Equal(t, 1, pub.flushCount)
}

func TestCDCConsumer_Asset_Undelete_GrantIndexFailureHoldsReplayCursor(t *testing.T) {
	membershipUID := sfid("pm-index-fail")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: sfid("kc-index-fail"), MembershipUID: membershipUID, Username: "alice"},
	}}
	grants := &mock.MockKeyContactGrantIndex{GetErr: errors.New("kv: unavailable")}

	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("index-fail"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)
}

// TestCDCConsumer_Asset_Undelete_InactiveColdIndexRevokeFailureHoldsReplayCursor
// covers V2: a restored membership whose Inactive key contact has no grant
// index entry and whose own-pair revoke fails must hold the replay cursor,
// not advance it past a possibly still-live tuple.
func TestCDCConsumer_Asset_Undelete_InactiveColdIndexRevokeFailureHoldsReplayCursor(t *testing.T) {
	membershipUID := sfid("pm-inactive-cold")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{
			UID: sfid("kc-inactive-cold"), MembershipUID: membershipUID,
			Email: "alice@example.com", Username: "alice", Status: "Inactive",
		},
	}}

	pub := &subjectCapturingPublisher{accessErr: errors.New("nats: connection closed")}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("inactive-cold"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)
}

func TestCDCConsumer_Asset_Undelete_ConfirmedRevokeMarkerClearFailureAdvancesCursor(t *testing.T) {
	membershipUID := sfid("pm-clear-fail")
	contactUID := sfid("kc-clear-fail")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{{
		UID: contactUID, MembershipUID: membershipUID, Username: "alice",
	}}}
	grants := &clearFailingGrantIndex{MockKeyContactGrantIndex: &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			contactUID: {MembershipUID: sfid("pm-old"), Username: "alice", Revision: 1},
		},
	}}

	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("clear-fail"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))
	assert.Equal(t, []byte("clear-fail"), replay.saved,
		"a stale marker after its revoke was flushed is bookkeeping debt, not an incomplete authorization change")
	assert.NotNil(t, grants.Entries[contactUID].PendingRevoke)
}

func TestCDCConsumer_Asset_Undelete_FlushFailureHoldsReplayCursor(t *testing.T) {
	membershipUID := sfid("pm-flush-fail")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: sfid("kc-flush-fail"), MembershipUID: membershipUID, Username: "alice"},
	}}

	pub := &subjectCapturingPublisher{flushErr: errors.New("nats: flush timeout")}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("flush-fail"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)
	assert.GreaterOrEqual(t, pub.flushCount, 1)
}

// TestCDCConsumer_Asset_Undelete_PartialContactFailureRestoresRest keeps one
// unreachable contact from locking out the others: a contact that cannot be
// restored is a smaller failure than a membership that restores nobody.
func TestCDCConsumer_Asset_Undelete_PartialContactFailureRestoresRest(t *testing.T) {
	membershipUID := sfid("pm-partial")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: sfid("kc-a"), MembershipUID: membershipUID, Username: "alice"},
		{UID: sfid("kc-b"), MembershipUID: membershipUID, Username: "bob"},
	}}
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
		sfid("kc-a"): {MembershipUID: membershipUID, Username: "alice", Revision: 1},
		sfid("kc-b"): {MembershipUID: membershipUID, Username: "bob", Revision: 1},
	}}

	// Fail only the first member_put, leaving the second to succeed.
	var puts int
	pub := &subjectCapturingPublisher{}
	pub.beforeAccess = func(subject string, _ any) error {
		if subject != fgaconstants.GenericMemberPutSubject {
			return nil
		}
		puts++
		if puts == 1 {
			return errors.New("nats: connection closed")
		}
		return nil
	}

	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUndelete,
				RecordIDs: []string{membershipUID}, ReplayID: []byte("undel-partial")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	assert.Equal(t, 4, puts,
		"the first attempt must continue, then the complete event must retry")
	assert.Equal(t, 2, pub.flushCount)
	assert.Equal(t, []byte("undel-partial"), replay.saved)
}

// TestCDCConsumer_Asset_Undelete_SalesforceReadFailureRestoresNothing pins the
// no-fallback policy: stale index entries must not be restored when the
// authoritative current-contact query fails.
func TestCDCConsumer_Asset_Undelete_SalesforceReadFailureRestoresNothing(t *testing.T) {
	membershipUID := sfid("pm-listerr")
	pm := restoredMembership(membershipUID)
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
		sfid("kc-stale"): {MembershipUID: membershipUID, Username: "stale-user", Revision: 1},
	}}
	contacts := &mock.MockKeyContactsByMembershipReader{Err: errors.New("salesforce: unavailable")}

	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Asset", ChangeType: model.CDCChangeUndelete,
				RecordIDs: []string{membershipUID}, ReplayID: []byte("undel-listerr")},
		}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
	)

	requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)

	assert.Empty(t, pub.access,
		"a batch source failure must happen before structural or contact restore publishes")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"an unreadable authoritative source restores nothing rather than falling back to stale index entries")
	assert.False(t, pub.hasAccess(constants.FGASyncDeleteAccessSubject),
		"and it must never withdraw anything on a restore")
}

func TestCDCConsumer_Asset_Undelete_IdentityLookupClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lookupErr  error
		wantCursor bool
	}{
		{"transient failure holds cursor", errors.New("identity service unavailable"), false},
		{"not found advances cursor", pkgerrors.NewNotFound("no LFID for email"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			membershipUID := sfid("pm-identity")
			pm := restoredMembership(membershipUID)
			contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{{
				UID: sfid("kc-identity"), MembershipUID: membershipUID, Email: "person@example.com",
			}}}

			pub := &subjectCapturingPublisher{}
			replay := &fakeReplayStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{
					Entity: "Asset", ChangeType: model.CDCChangeUndelete,
					RecordIDs: []string{membershipUID}, ReplayID: []byte("identity"),
				}}},
				&fakeB2BOrgReader{},
				&mock.MockCacheInvalidator{},
				pub,
				"",
				svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
				svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
				svc.WithCDCKeyContactsByMembershipReader(contacts),
				svc.WithCDCUserReader(&fakeUserReader{err: tc.lookupErr}),
			)

			if tc.wantCursor {
				require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))
				assert.Equal(t, []byte("identity"), replay.saved)
			} else {
				requireAuthorizationRetry(t, consumer, "/data/AssetChangeEvent", replay)
			}
			assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject))
		})
	}
}

// TestCDCConsumer_Asset_Undelete_MalformedUsername_SkipsContact covers #1033
// on the restore path: a malformed reply grants and records nothing, leaves a
// recorded grant untouched, and advances the cursor like a miss, because
// retrying cannot change the reply.
func TestCDCConsumer_Asset_Undelete_MalformedUsername_SkipsContact(t *testing.T) {
	membershipUID := sfid("pm-malformed-restore")
	kcUID := sfid("kc-malformed-restore")
	pm := restoredMembership(membershipUID)
	contacts := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{{
		UID: kcUID, MembershipUID: membershipUID, Email: "spaced@example.com",
	}}}
	recorded := port.KeyContactGrant{MembershipUID: membershipUID, Username: "jdoe", Revision: 1}
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{kcUID: recorded}}
	spy := &spyOrgSettings{}

	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("malformed-restore"),
		}}},
		&fakeB2BOrgReader{},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCKeyContactGrantIndex(grants),
		svc.WithCDCKeyContactsByMembershipReader(contacts),
		svc.WithCDCUserReader(&fakeUserReader{err: malformedUsernameErr()}),
		svc.WithCDCOrgSettings(spy),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	assert.Equal(t, []byte("malformed-restore"), replay.saved)
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject), "no member_put for a malformed reply")
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberRemoveSubject), "a malformed reply is not a miss: no revoke")
	assert.Empty(t, grants.Puts, "no grant may be recorded for a malformed reply")
	assert.Empty(t, grants.Deletes, "the recorded grant must stay untouched")
	assert.Equal(t, recorded, grants.Entries[kcUID])
	assert.Empty(t, spy.adds, "no org-dashboard entry for a malformed reply")
}

// TestCDCConsumer_Undelete_RedeliveredRestoreIsHarmless matches the purge
// equivalent above. Holding the cursor makes replay more likely, not less, so
// restoration has to be safe to repeat.
func TestCDCConsumer_Undelete_RedeliveredRestoreIsHarmless(t *testing.T) {
	id := sfid("org-restore2x")
	org := &model.B2BOrg{UID: id}
	settings := mock.NewMockB2BOrgSettings()
	settings.Seed(id, &model.B2BOrgSettings{
		UID:     id,
		Writers: []model.B2BOrgUser{acceptedUser("wuser", "writer")},
	}, 1)

	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: "Account", ChangeType: model.CDCChangeUndelete, RecordIDs: []string{id}, ReplayID: []byte("u1")},
			{Entity: "Account", ChangeType: model.CDCChangeUndelete, RecordIDs: []string{id}, ReplayID: []byte("u1")},
		}},
		&fakeB2BOrgReader{org: org},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{Orgs: []*model.B2BOrg{org}}),
		svc.WithCDCB2BOrgSettingsReader(settings),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	var withWriters int
	for _, data := range pub.b2bOrgUpdateAccess(t) {
		if len(data.Relations["writer"]) > 0 {
			withWriters++
			assert.Equal(t, []string{"wuser"}, data.Relations["writer"],
				"each replay publishes the identical grant set — a full-sync of the same members is idempotent")
		}
	}
	assert.Equal(t, 2, withWriters, "both deliveries restore, and both restore the same thing")
}

// ── Unconfirmed index removals are queued for repair ──────────────────────────

func repairPutsOfType(store *mock.MockCDCRepairStore, reindexType string) []string {
	var ids []string
	for _, p := range store.Puts {
		if p.Type == reindexType {
			ids = append(ids, p.SFID)
		}
	}
	return ids
}

// runRemoval drives one record through the absent path (an upsert the batch
// reader does not return) or the genuine delete path, and returns its id.
func runRemoval(t *testing.T, entity string, ct model.CDCChangeType, pub *subjectCapturingPublisher, repair port.CDCRepairStore) string {
	t.Helper()
	uid := sfid("removal-" + entity)
	channel := "/data/AccountChangeEvent"
	if entity == "Asset" {
		channel = "/data/AssetChangeEvent"
	}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{
			{Entity: entity, ChangeType: ct, RecordIDs: []string{uid}, ReplayID: []byte("rm")},
		}},
		&fakeB2BOrgReader{orgErr: pkgerrors.NewNotFound("gone")},
		&mock.MockCacheInvalidator{},
		pub,
		"",
		svc.WithCDCAccountBatchReader(&mock.MockAccountBatchReader{}),
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{}),
		svc.WithCDCRepairStore(repair),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, consumer.Run(ctx, channel, &fakeReplayStore{}), "a removal must never hold the stream")
	return uid
}

func TestCDCConsumer_IndexRemoval_UnconfirmedIsQueuedForRepair(t *testing.T) {
	entities := map[string]string{"Account": "b2b_org", "Asset": "project_membership"}
	paths := map[string]model.CDCChangeType{"absent": model.CDCChangeUpdate, "delete": model.CDCChangeDelete}
	failures := map[string]func(*subjectCapturingPublisher){
		"confirmed":      func(*subjectCapturingPublisher) {},
		"publish fails":  func(p *subjectCapturingPublisher) { p.indexerErr = assert.AnError },
		"flush fails":    func(p *subjectCapturingPublisher) { p.flushErr = assert.AnError },
		"purge rejected": func(p *subjectCapturingPublisher) { p.accessErr = assert.AnError },
	}
	for entity, reindexType := range entities {
		for path, ct := range paths {
			for failure, inject := range failures {
				if failure == "purge rejected" && path == "absent" {
					continue // the absent path sends no purge
				}
				t.Run(entity+"/"+path+"/"+failure, func(t *testing.T) {
					pub := &subjectCapturingPublisher{}
					inject(pub)
					repair := &mock.MockCDCRepairStore{}
					uid := runRemoval(t, entity, ct, pub, repair)

					require.NotEmpty(t, pub.indexerMessages)
					assert.Equal(t, "deleted", pub.indexerAction(0))
					if failure == "confirmed" {
						assert.Empty(t, repairPutsOfType(repair, reindexType), "a confirmed removal leaves no marker")
						assert.Equal(t, 1, pub.flushCount, "one flush confirms the index delete (and the purge, on delete)")
						return
					}
					assert.Equal(t, []string{uid}, repairPutsOfType(repair, reindexType),
						"an unconfirmed index delete must be queued for the repair run")
				})
			}
		}
	}
}

// TestCDCConsumer_IndexRemoval_MarkerWriteFails_StreamContinues: when the
// repair marker cannot be written either, the ids are logged and the stream
// still moves on; the record's next change or a targeted reindex recovers it.
func TestCDCConsumer_IndexRemoval_MarkerWriteFails_StreamContinues(t *testing.T) {
	for entity, reindexType := range map[string]string{"Account": "b2b_org", "Asset": "project_membership"} {
		t.Run(entity, func(t *testing.T) {
			pub := &subjectCapturingPublisher{flushErr: assert.AnError}
			repair := &mock.MockCDCRepairStore{PutErr: assert.AnError}
			uid := runRemoval(t, entity, model.CDCChangeUpdate, pub, repair)
			assert.Equal(t, []string{uid}, repairPutsOfType(repair, reindexType), "the marker write was attempted")
		})
	}
}

// ── Membership owners are re-checked on membership creation ──────────────────

// recordingAccountBatch returns the seeded orgs that were requested and
// records each call's ids.
type recordingAccountBatch struct {
	orgs      map[string]*model.B2BOrg
	err       error
	errOnCall int // 1-based call that fails with err; 0 fails every call
	calls     [][]string

	deletedParents map[string]string
	deletedErr     error
	deletedCalls   [][]string
}

func (r *recordingAccountBatch) FetchDeletedAccountParents(_ context.Context, ids []string) (map[string]string, error) {
	r.deletedCalls = append(r.deletedCalls, slices.Clone(ids))
	if r.deletedErr != nil {
		return nil, r.deletedErr
	}
	out := map[string]string{}
	for _, id := range ids {
		if parent, ok := r.deletedParents[id]; ok {
			out[id] = parent
		}
	}
	return out, nil
}

func (r *recordingAccountBatch) FetchAccountsBySFIDs(_ context.Context, ids []string) ([]*model.B2BOrg, []string, error) {
	r.calls = append(r.calls, slices.Clone(ids))
	if r.err != nil && (r.errOnCall == 0 || r.errOnCall == len(r.calls)) {
		return nil, nil, r.err
	}
	var out []*model.B2BOrg
	for _, id := range ids {
		if org, ok := r.orgs[id]; ok {
			copied := *org
			out = append(out, &copied)
		}
	}
	return out, nil, nil
}

func (p *subjectCapturingPublisher) indexerCount(subject string) int {
	n := 0
	for _, s := range p.indexer {
		if s == subject {
			n++
		}
	}
	return n
}

type ownerRecheckRun struct {
	pub      *subjectCapturingPublisher
	reader   *fakeB2BOrgReader
	accounts *recordingAccountBatch
	repair   *mock.MockCDCRepairStore
}

func runAssetBatchForOwners(t *testing.T, ct model.CDCChangeType, memberships []*model.ProjectMembership, accounts *recordingAccountBatch) ownerRecheckRun {
	t.Helper()
	run := ownerRecheckRun{
		pub:      &subjectCapturingPublisher{},
		reader:   &fakeB2BOrgReader{org: &model.B2BOrg{UID: sfid("stale-cache")}},
		accounts: accounts,
		repair:   &mock.MockCDCRepairStore{},
	}
	ids := make([]string, 0, len(memberships))
	for _, pm := range memberships {
		ids = append(ids, pm.UID)
	}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Asset", ChangeType: ct, RecordIDs: ids, ReplayID: []byte("owners")}}},
		run.reader, &mock.MockCacheInvalidator{}, run.pub, "",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: memberships}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
		svc.WithCDCAccountBatchReader(accounts),
		svc.WithCDCRepairStore(run.repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}),
		"the owner re-check must never fail the Asset batch")
	return run
}

// TestCDCConsumer_AssetCreate_RechecksOwners: an Account that gains its first
// membership can become eligible with no Account event, so a membership
// creation sends its owners through the Account path, once per owner and
// without the previous-record or per-owner child reads.
func TestCDCConsumer_AssetCreate_RechecksOwners(t *testing.T) {
	ownerA, ownerB := sfid("owner-a"), sfid("owner-b")
	memberships := []*model.ProjectMembership{
		{UID: sfid("pm-a1"), B2BOrgUID: ownerA, ProjectUID: "p1"},
		{UID: sfid("pm-a2"), B2BOrgUID: ownerA, ProjectUID: "p2"},
		{UID: sfid("pm-b1"), B2BOrgUID: ownerB, ProjectUID: "p1"},
		{UID: sfid("pm-none"), ProjectUID: "p3"},
	}
	accounts := &recordingAccountBatch{orgs: map[string]*model.B2BOrg{
		ownerA: {UID: ownerA, ParentUID: sfid("owner-parent")},
		ownerB: {UID: ownerB},
	}}

	run := runAssetBatchForOwners(t, model.CDCChangeCreate, memberships, accounts)

	require.Len(t, accounts.calls, 2, "one Account read for the owners, one for their parents")
	assert.ElementsMatch(t, []string{ownerA, ownerB}, accounts.calls[0], "distinct, non-empty owners only")
	assert.Equal(t, []string{sfid("owner-parent")}, accounts.calls[1])
	assert.Zero(t, run.reader.getCallCount.Load(), "no previous-record read")
	assert.Zero(t, run.reader.childCallCount.Load(), "no per-owner child read (no reparenting)")
	assert.Equal(t, 2, run.pub.indexerCount(constants.IndexB2BOrgSubject), "each eligible owner is indexed")
	assert.Empty(t, run.repair.Puts)
}

func TestCDCConsumer_AssetNonCreate_DoesNotRecheckOwners(t *testing.T) {
	owner := sfid("owner-quiet")
	for name, ct := range map[string]model.CDCChangeType{
		"update":  model.CDCChangeUpdate,
		"restore": model.CDCChangeUndelete,
		"delete":  model.CDCChangeDelete,
	} {
		t.Run(name, func(t *testing.T) {
			accounts := &recordingAccountBatch{orgs: map[string]*model.B2BOrg{owner: {UID: owner}}}
			pm := &model.ProjectMembership{UID: sfid("pm-quiet"), B2BOrgUID: owner, ProjectUID: "p1"}

			runAssetBatchForOwners(t, ct, []*model.ProjectMembership{pm}, accounts)

			assert.Empty(t, accounts.calls, "only a creation can give an Account its first membership")
		})
	}
}

func TestCDCConsumer_AssetCreate_OwnerReadFails_QueuesOwnersForRepair(t *testing.T) {
	ownerA, ownerB := sfid("owner-fail-a"), sfid("owner-fail-b")
	memberships := []*model.ProjectMembership{
		{UID: sfid("pm-fail-a"), B2BOrgUID: ownerA, ProjectUID: "p1"},
		{UID: sfid("pm-fail-b"), B2BOrgUID: ownerB, ProjectUID: "p1"},
	}

	run := runAssetBatchForOwners(t, model.CDCChangeCreate, memberships, &recordingAccountBatch{err: assert.AnError})

	assert.ElementsMatch(t, []string{ownerA, ownerB}, repairPutsOfType(run.repair, "b2b_org"))
	assert.Equal(t, 2, run.pub.indexerCount(constants.IndexProjectMembershipSubject), "the memberships still publish")
}

// ── A parent's is_parent follows its children ────────────────────────────────

// indexedB2BOrgs maps each b2b_org indexer document's uid to its is_parent.
func indexedB2BOrgs(t *testing.T, pub *subjectCapturingPublisher) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for i, subject := range pub.indexer {
		if subject != constants.IndexB2BOrgSubject || pub.indexerAction(i) == "deleted" {
			continue
		}
		b, err := json.Marshal(pub.indexerMessages[i])
		require.NoError(t, err)
		var envelope struct {
			Data struct {
				UID string `json:"uid"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(b, &envelope))
		_, dup := out[envelope.Data.UID]
		require.False(t, dup, "each org is indexed once")
		out[envelope.Data.UID] = indexerIsParent(pub.indexerMessages[i])
	}
	return out
}

func runAccountBatch(t *testing.T, ct model.CDCChangeType, ids []string, reader *fakeB2BOrgReader, accounts *recordingAccountBatch) *subjectCapturingPublisher {
	t.Helper()
	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: ct, RecordIDs: ids, ReplayID: []byte("parents")}}},
		reader, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCAccountBatchReader(accounts),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))
	return pub
}

func TestCDCConsumer_Account_ParentRefresh(t *testing.T) {
	child, parent, oldParent := sfid("child"), sfid("parent"), sfid("oldparent")
	childOrg := &model.B2BOrg{UID: child, ParentUID: parent}
	both := map[string]*model.B2BOrg{child: childOrg, parent: {UID: parent}}
	gone := pkgerrors.NewNotFound("gone")

	tests := []struct {
		name        string
		ct          model.CDCChangeType
		ids         []string
		reader      *fakeB2BOrgReader
		orgs        map[string]*model.B2BOrg
		wantReads   [][]string
		wantIndexed map[string]bool
	}{
		{
			name: "created child refreshes its parent", ct: model.CDCChangeCreate, ids: []string{child},
			reader: &fakeB2BOrgReader{orgErr: gone, childMap: map[string][]string{parent: {child}}}, orgs: both,
			wantReads: [][]string{{child}, {parent}}, wantIndexed: map[string]bool{child: false, parent: true},
		},
		{
			name: "child that stopped qualifying refreshes its parent", ct: model.CDCChangeUpdate, ids: []string{child},
			reader: &fakeB2BOrgReader{org: childOrg}, orgs: map[string]*model.B2BOrg{parent: {UID: parent}},
			wantReads: [][]string{{child, parent}}, wantIndexed: map[string]bool{parent: false},
		},
		{
			name: "absent child with no previous record reads no parent", ct: model.CDCChangeUpdate, ids: []string{child},
			reader: &fakeB2BOrgReader{orgErr: gone}, orgs: map[string]*model.B2BOrg{parent: {UID: parent}},
			wantReads: [][]string{{child}}, wantIndexed: map[string]bool{},
		},
		{
			name: "ineligible parent is not published", ct: model.CDCChangeCreate, ids: []string{child},
			reader: &fakeB2BOrgReader{orgErr: gone}, orgs: map[string]*model.B2BOrg{child: childOrg},
			wantReads: [][]string{{child}, {parent}}, wantIndexed: map[string]bool{child: false},
		},
		{
			name: "failed child read refreshes no parent", ct: model.CDCChangeCreate, ids: []string{child},
			reader: &fakeB2BOrgReader{orgErr: gone, batchErr: assert.AnError}, orgs: both,
			wantReads: [][]string{{child}}, wantIndexed: map[string]bool{child: false},
		},
		{
			name: "edited child refreshes its parent in the same read", ct: model.CDCChangeUpdate, ids: []string{child},
			reader: &fakeB2BOrgReader{org: childOrg, childMap: map[string][]string{parent: {child}}}, orgs: both,
			wantReads: [][]string{{child, parent}}, wantIndexed: map[string]bool{child: false, parent: true},
		},
		{
			name: "edited child's ineligible parent is read once and not published", ct: model.CDCChangeUpdate, ids: []string{child},
			reader: &fakeB2BOrgReader{org: childOrg}, orgs: map[string]*model.B2BOrg{child: childOrg},
			wantReads: [][]string{{child, parent}}, wantIndexed: map[string]bool{child: false},
		},
		{
			name: "moved child refreshes its old and new parent", ct: model.CDCChangeUpdate, ids: []string{child},
			reader:    &fakeB2BOrgReader{org: &model.B2BOrg{UID: child, ParentUID: oldParent}, childMap: map[string][]string{parent: {child}}},
			orgs:      map[string]*model.B2BOrg{child: childOrg, parent: {UID: parent}, oldParent: {UID: oldParent}},
			wantReads: [][]string{{child, oldParent}, {parent}}, wantIndexed: map[string]bool{child: false, parent: true, oldParent: false},
		},
		{
			name: "restored child refreshes its parent", ct: model.CDCChangeUndelete, ids: []string{child},
			reader: &fakeB2BOrgReader{childMap: map[string][]string{parent: {child}}}, orgs: both,
			wantReads: [][]string{{child}, {parent}}, wantIndexed: map[string]bool{child: false, parent: true},
		},
		{
			name: "parent in the batch is published once", ct: model.CDCChangeCreate, ids: []string{child, parent},
			reader: &fakeB2BOrgReader{orgErr: gone, childMap: map[string][]string{parent: {child}}}, orgs: both,
			wantReads: [][]string{{child, parent}}, wantIndexed: map[string]bool{child: false, parent: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			accounts := &recordingAccountBatch{orgs: tc.orgs}
			pub := runAccountBatch(t, tc.ct, tc.ids, tc.reader, accounts)

			assert.Equal(t, tc.wantReads, accounts.calls)
			assert.Equal(t, tc.wantIndexed, indexedB2BOrgs(t, pub))
		})
	}
}

// TestCDCConsumer_Account_ParentRefresh_IndexOnly: the refresh corrects a
// search field only, so it must not add a grant or family-link message.
func TestCDCConsumer_Account_ParentRefresh_IndexOnly(t *testing.T) {
	child, parent := sfid("child-io"), sfid("parent-io")
	childOrg := &model.B2BOrg{UID: child, ParentUID: parent}
	run := func(orgs map[string]*model.B2BOrg) *subjectCapturingPublisher {
		return runAccountBatch(t, model.CDCChangeCreate, []string{child},
			&fakeB2BOrgReader{orgErr: pkgerrors.NewNotFound("gone"), childMap: map[string][]string{parent: {child}}},
			&recordingAccountBatch{orgs: orgs})
	}

	refreshed := run(map[string]*model.B2BOrg{child: childOrg, parent: {UID: parent}})
	baseline := run(map[string]*model.B2BOrg{child: childOrg})

	require.Contains(t, indexedB2BOrgs(t, refreshed), parent)
	assert.Equal(t, len(baseline.access), len(refreshed.access))
}

// TestCDCConsumer_Account_ParentRefresh_SameRead_NotAnUpsert: a parent read
// with the batch is only refreshed. It is neither removed as absent nor
// published with grants like a changed org.
func TestCDCConsumer_Account_ParentRefresh_SameRead_NotAnUpsert(t *testing.T) {
	child, parent := sfid("child-sr"), sfid("parent-sr")
	childOrg := &model.B2BOrg{UID: child, ParentUID: parent}
	run := func(orgs map[string]*model.B2BOrg) *subjectCapturingPublisher {
		return runAccountBatch(t, model.CDCChangeUpdate, []string{child},
			&fakeB2BOrgReader{org: childOrg, childMap: map[string][]string{parent: {child}}},
			&recordingAccountBatch{orgs: orgs})
	}

	refreshed := run(map[string]*model.B2BOrg{child: childOrg, parent: {UID: parent}})
	baseline := run(map[string]*model.B2BOrg{child: childOrg})

	assert.Equal(t, map[string]bool{child: false, parent: true}, indexedB2BOrgs(t, refreshed))
	assert.Equal(t, len(baseline.access), len(refreshed.access))
	for i := range baseline.indexer {
		assert.NotEqual(t, "deleted", baseline.indexerAction(i), "an ineligible parent read with the batch is not removed")
	}
}

func TestCDCConsumer_Account_Delete_RefreshesParent(t *testing.T) {
	child, parent, sibling := sfid("del-child"), sfid("del-parent"), sfid("del-sibling")
	parentOrgs := map[string]*model.B2BOrg{parent: {UID: parent}}
	childOf := map[string]string{child: parent}

	tests := []struct {
		name        string
		ids         []string
		reader      *fakeB2BOrgReader
		accounts    *recordingAccountBatch
		wantReads   [][]string
		wantIndexed map[string]bool
	}{
		{
			name: "last child deleted clears the parent's is_parent", ids: []string{child},
			reader:    &fakeB2BOrgReader{},
			accounts:  &recordingAccountBatch{orgs: parentOrgs, deletedParents: childOf},
			wantReads: [][]string{{parent}}, wantIndexed: map[string]bool{parent: false},
		},
		{
			name: "parent with another child keeps is_parent", ids: []string{child},
			reader:    &fakeB2BOrgReader{childMap: map[string][]string{parent: {sibling}}},
			accounts:  &recordingAccountBatch{orgs: parentOrgs, deletedParents: childOf},
			wantReads: [][]string{{parent}}, wantIndexed: map[string]bool{parent: true},
		},
		{
			name: "deleted root org reads no parent", ids: []string{child},
			reader:      &fakeB2BOrgReader{},
			accounts:    &recordingAccountBatch{orgs: parentOrgs},
			wantIndexed: map[string]bool{},
		},
		{
			name: "parent deleted in the same event is not refreshed", ids: []string{child, parent},
			reader:      &fakeB2BOrgReader{},
			accounts:    &recordingAccountBatch{orgs: parentOrgs, deletedParents: childOf},
			wantIndexed: map[string]bool{},
		},
		{
			name: "ineligible parent is not published", ids: []string{child},
			reader:    &fakeB2BOrgReader{},
			accounts:  &recordingAccountBatch{deletedParents: childOf},
			wantReads: [][]string{{parent}}, wantIndexed: map[string]bool{},
		},
		{
			name: "failed recycle-bin read refreshes no parent", ids: []string{child},
			reader:      &fakeB2BOrgReader{},
			accounts:    &recordingAccountBatch{orgs: parentOrgs, deletedParents: childOf, deletedErr: assert.AnError},
			wantIndexed: map[string]bool{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pub := runAccountBatch(t, model.CDCChangeDelete, tc.ids, tc.reader, tc.accounts)

			assert.Equal(t, [][]string{tc.ids}, tc.accounts.deletedCalls, "one recycle-bin read per event")
			assert.Equal(t, tc.wantReads, tc.accounts.calls)
			assert.Equal(t, tc.wantIndexed, indexedB2BOrgs(t, pub))
			assert.Equal(t, len(tc.ids), pub.indexerCount(constants.IndexB2BOrgSubject)-len(tc.wantIndexed),
				"every deleted Account is still removed from the index")
		})
	}
}

// TestCDCConsumer_Account_Delete_ParentChildReadFails_QueuesParent: without
// the child list the parent's is_parent is unknown, so the repair run
// republishes it rather than leaving it stale.
func TestCDCConsumer_Account_Delete_ParentChildReadFails_QueuesParent(t *testing.T) {
	child, parent := sfid("del-child-cf"), sfid("del-parent-cf")
	pub := &subjectCapturingPublisher{}
	repair := &mock.MockCDCRepairStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{child}, ReplayID: []byte("del-cf")}}},
		&fakeB2BOrgReader{batchErr: assert.AnError}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCAccountBatchReader(&recordingAccountBatch{
			orgs: map[string]*model.B2BOrg{parent: {UID: parent}}, deletedParents: map[string]string{child: parent},
		}),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{parent}, repairPutsOfType(repair, "b2b_org"))
	assert.Empty(t, indexedB2BOrgs(t, pub), "no parent is published with a guessed is_parent")
}

// TestCDCConsumer_Account_Delete_QuotaExceeded_SkipsParentRead: the delete
// itself bypasses the quota guard, but the extra parent reads do not.
func TestCDCConsumer_Account_Delete_QuotaExceeded_SkipsParentRead(t *testing.T) {
	child, parent := sfid("del-child-q"), sfid("del-parent-q")
	accounts := &recordingAccountBatch{orgs: map[string]*model.B2BOrg{parent: {UID: parent}}, deletedParents: map[string]string{child: parent}}
	pub := &subjectCapturingPublisher{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeDelete, RecordIDs: []string{child}, ReplayID: []byte("del-q")}}},
		&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCAccountBatchReader(accounts),
		svc.WithCDCQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 100, Limit: 100}),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Empty(t, accounts.deletedCalls)
	assert.Empty(t, accounts.calls)
	assert.Equal(t, 1, pub.indexerCount(constants.IndexB2BOrgSubject), "the delete is still published")
}

// TestCDCConsumer_AbsentBatch_OneFlushConfirmsAll: a batch's absent removals
// share one flush, and a failed flush queues every one of them.
func TestCDCConsumer_AbsentBatch_OneFlushConfirmsAll(t *testing.T) {
	ids := []string{sfid("absent-1"), sfid("absent-2"), sfid("absent-3")}
	for name, flushErr := range map[string]error{"confirmed": nil, "flush fails": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			pub := &subjectCapturingPublisher{flushErr: flushErr}
			repair := &mock.MockCDCRepairStore{}
			consumer := newTestCDCConsumer(
				&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: ids, ReplayID: []byte("absent")}}},
				&fakeB2BOrgReader{orgErr: pkgerrors.NewNotFound("gone")}, &mock.MockCacheInvalidator{}, pub, "",
				svc.WithCDCAccountBatchReader(&recordingAccountBatch{}),
				svc.WithCDCRepairStore(repair),
			)
			require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

			assert.Equal(t, 3, pub.indexerCount(constants.IndexB2BOrgSubject))
			assert.Equal(t, 1, pub.flushCount, "one flush confirms the whole batch")
			if flushErr == nil {
				assert.Empty(t, repair.Puts)
				return
			}
			assert.Equal(t, ids, repairPutsOfType(repair, "b2b_org"))
		})
	}
}

// TestCDCConsumer_AssetCreate_OwnerChildReadFails_QueuesOwners: the owners did
// not change, so a failed child read must not republish them with is_parent
// cleared; they go to the repair run instead.
func TestCDCConsumer_AssetCreate_OwnerChildReadFails_QueuesOwners(t *testing.T) {
	owner := sfid("owner-childfail")
	accounts := &recordingAccountBatch{orgs: map[string]*model.B2BOrg{owner: {UID: owner}}}
	pm := &model.ProjectMembership{UID: sfid("pm-childfail"), B2BOrgUID: owner, ProjectUID: "p1"}
	pub := &subjectCapturingPublisher{}
	repair := &mock.MockCDCRepairStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Asset", ChangeType: model.CDCChangeCreate, RecordIDs: []string{pm.UID}, ReplayID: []byte("cf")}}},
		&fakeB2BOrgReader{batchErr: assert.AnError}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCAccountBatchReader(accounts),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	assert.Zero(t, pub.indexerCount(constants.IndexB2BOrgSubject), "the owner is not republished")
	assert.Equal(t, []string{owner}, repairPutsOfType(repair, "b2b_org"))
}

func TestCDCConsumer_Account_ParentRefresh_ChildReadFails_QueuesParent(t *testing.T) {
	child, parent := sfid("child-cf"), sfid("parent-cf")
	pub := &subjectCapturingPublisher{}
	repair := &mock.MockCDCRepairStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeCreate, RecordIDs: []string{child}, ReplayID: []byte("pcf")}}},
		&fakeB2BOrgReader{orgErr: pkgerrors.NewNotFound("gone"), batchErr: assert.AnError}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCAccountBatchReader(&recordingAccountBatch{orgs: map[string]*model.B2BOrg{child: {UID: child, ParentUID: parent}, parent: {UID: parent}}}),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, []string{parent}, repairPutsOfType(repair, "b2b_org"))
}

// TestCDCConsumer_AccountUpdate_ReadFails_QueuesBatch: the stream advances past
// a failed Account read, so the changed Accounts and their previous parents are
// queued for the repair run. Without the parent, a child that stopped
// qualifying or moved would leave that parent's is_parent stale.
func TestCDCConsumer_AccountUpdate_ReadFails_QueuesBatch(t *testing.T) {
	ids := []string{sfid("update-rf-1"), sfid("update-rf-2")}
	oldParent := sfid("update-rf-parent")
	repair := &mock.MockCDCRepairStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeUpdate, RecordIDs: ids, ReplayID: []byte("urf")}}},
		&fakeB2BOrgReader{org: &model.B2BOrg{ParentUID: oldParent}}, &mock.MockCacheInvalidator{}, &subjectCapturingPublisher{}, "",
		svc.WithCDCAccountBatchReader(&recordingAccountBatch{err: assert.AnError}),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	assert.Equal(t, append(slices.Clone(ids), oldParent), repairPutsOfType(repair, "b2b_org"),
		"the shared previous parent is queued once")
}

func TestCDCConsumer_Account_ParentRefresh_ParentReadFails_QueuesParent(t *testing.T) {
	child, parent := sfid("child-pf"), sfid("parent-pf")
	accounts := &recordingAccountBatch{
		orgs:      map[string]*model.B2BOrg{child: {UID: child, ParentUID: parent}, parent: {UID: parent}},
		err:       assert.AnError,
		errOnCall: 2,
	}
	pub := &subjectCapturingPublisher{}
	repair := &mock.MockCDCRepairStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Account", ChangeType: model.CDCChangeCreate, RecordIDs: []string{child}, ReplayID: []byte("ppf")}}},
		&fakeB2BOrgReader{orgErr: pkgerrors.NewNotFound("gone"), childMap: map[string][]string{parent: {child}}}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCAccountBatchReader(accounts),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AccountChangeEvent", &fakeReplayStore{}))

	require.Len(t, accounts.calls, 2, "the child read, then the parent-only read")
	assert.Equal(t, map[string]bool{child: false}, indexedB2BOrgs(t, pub), "only the child is published")
	assert.Equal(t, []string{parent}, repairPutsOfType(repair, "b2b_org"))
}

// handlerBoundRepairStore refuses a write made on the handler's own context:
// that context's deadline may be what failed the read, so a write on it could
// fail the same way.
type handlerBoundRepairStore struct {
	mock.MockCDCRepairStore
	handlerDone func() <-chan struct{}
}

func (s *handlerBoundRepairStore) PutPending(ctx context.Context, reindexType, sfid string) error {
	if done := s.handlerDone(); done != nil && ctx.Done() == done {
		return context.DeadlineExceeded
	}
	return s.MockCDCRepairStore.PutPending(ctx, reindexType, sfid)
}

// timingOutAccountBatch fails as a read that ran into the handler deadline and
// records that handler's context.
type timingOutAccountBatch struct{ done <-chan struct{} }

func (b *timingOutAccountBatch) FetchAccountsBySFIDs(ctx context.Context, _ []string) ([]*model.B2BOrg, []string, error) {
	b.done = ctx.Done()
	return nil, nil, context.DeadlineExceeded
}

func (b *timingOutAccountBatch) FetchDeletedAccountParents(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

func TestCDCConsumer_AssetCreate_OwnerReadTimesOut_StillQueuesOwner(t *testing.T) {
	owner := sfid("owner-timeout")
	pm := &model.ProjectMembership{UID: sfid("pm-timeout"), B2BOrgUID: owner, ProjectUID: "p1"}
	accounts := &timingOutAccountBatch{}
	repair := &handlerBoundRepairStore{handlerDone: func() <-chan struct{} { return accounts.done }}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{Entity: "Asset", ChangeType: model.CDCChangeCreate, RecordIDs: []string{pm.UID}, ReplayID: []byte("to")}}},
		&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, &subjectCapturingPublisher{}, "",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{Memberships: []*model.ProjectMembership{pm}}),
		svc.WithCDCAccountBatchReader(accounts),
		svc.WithCDCRepairStore(repair),
	)
	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", &fakeReplayStore{}))

	require.NotNil(t, accounts.done, "the owner read ran")
	assert.Equal(t, []string{owner}, repairPutsOfType(&repair.MockCDCRepairStore, "b2b_org"),
		"the owner marker is written on a context detached from the handler's")
}

// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	fgaconstants "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/infrastructure/mock"
	svc "github.com/linuxfoundation/lfx-v2-member-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/constants"
	pkgerrors "github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMembershipUID = "00000000-0000-0000-0000-000000000010"
	testKCUID         = "00000000-0000-0000-0000-000000000020"
)

// ── Helpers ────────────────────────────────────────────────────────────────

// trackingPublisher records (subject, call order) to verify publish sequencing.
type trackingPublisher struct {
	mu          sync.Mutex
	log         []string // subject per call, plus "flush" entries
	flushErr    error    // returned by every Flush call when set
	indexerSync []bool   // delivery selection per Indexer call
	indexerMsgs []any    // payload per Indexer call
}

func (p *trackingPublisher) Indexer(_ context.Context, subject string, msg any, sync bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "indexer:"+subject)
	p.indexerSync = append(p.indexerSync, sync)
	p.indexerMsgs = append(p.indexerMsgs, msg)
	return nil
}

func (p *trackingPublisher) Access(_ context.Context, subject string, _ any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "access:"+subject)
	return nil
}

func (p *trackingPublisher) Flush(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "flush")
	return p.flushErr
}

func (p *trackingPublisher) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.log))
	copy(out, p.log)
	return out
}

// accessPayloadPublisher records FGA Access payloads for username assertions.
type accessPayloadPublisher struct {
	trackingPublisher
	accessMsgs []any
}

func (p *accessPayloadPublisher) Access(_ context.Context, subject string, msg any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "access:"+subject)
	if strings.Contains(subject, fgaconstants.GenericMemberRemoveSubject) ||
		strings.Contains(subject, fgaconstants.GenericMemberPutSubject) {
		p.accessMsgs = append(p.accessMsgs, msg)
	}
	return nil
}

// flushFailsOnCallPublisher fails only the Nth Flush call (1-indexed),
// letting an earlier or later flush in the same Delete succeed normally.
type flushFailsOnCallPublisher struct {
	trackingPublisher
	failOnCall int
	flushCalls int
}

func (p *flushFailsOnCallPublisher) Flush(ctx context.Context) error {
	p.mu.Lock()
	p.flushCalls++
	call := p.flushCalls
	p.mu.Unlock()
	_ = p.trackingPublisher.Flush(ctx)
	if call == p.failOnCall {
		return pkgerrors.NewUnexpected("flush failed", nil)
	}
	return nil
}

// errorFGARemovePublisher fails the immediate publish of an FGA remove — the
// message never reaches NATS — to test error propagation.
type errorFGARemovePublisher struct{ trackingPublisher }

func (p *errorFGARemovePublisher) Access(ctx context.Context, subject string, msg any) error {
	_ = p.trackingPublisher.Access(ctx, subject, msg)
	if strings.Contains(subject, fgaconstants.GenericMemberRemoveSubject) {
		return pkgerrors.NewUnexpected("nats unavailable", nil)
	}
	return nil
}

// seededStorage is a port.MemberReader that returns a fixed key contact by UID.
type seededStorage struct {
	mock.MockMembershipRepository
	kcs        map[string]*model.KeyContact
	listOrgErr error // if set, ListKeyContactsForOrg returns this error
}

func newSeededStorage(kcs ...*model.KeyContact) *seededStorage {
	s := &seededStorage{kcs: make(map[string]*model.KeyContact)}
	for _, kc := range kcs {
		s.kcs[kc.UID] = kc
	}
	return s
}

func (s *seededStorage) GetKeyContact(_ context.Context, uid string) (*model.KeyContact, error) {
	if kc, ok := s.kcs[uid]; ok {
		return kc, nil
	}
	return nil, pkgerrors.NewNotFound("key contact not found")
}

// errorGetStorage is a port.MemberReader whose GetKeyContact returns a fixed
// non-NotFound error, used to verify backend errors publish no cleanup.
type errorGetStorage struct {
	seededStorage
	err error
}

func (s *errorGetStorage) GetKeyContact(_ context.Context, _ string) (*model.KeyContact, error) {
	return nil, s.err
}

func (s *seededStorage) ListKeyContactsForMembership(_ context.Context, _ string) ([]*model.KeyContact, error) {
	var out []*model.KeyContact
	for _, kc := range s.kcs {
		out = append(out, kc)
	}
	return out, nil
}

func (s *seededStorage) ListKeyContactsForOrg(_ context.Context, orgSFID string) ([]*model.KeyContact, error) {
	if s.listOrgErr != nil {
		return nil, s.listOrgErr
	}
	var out []*model.KeyContact
	for _, kc := range s.kcs {
		if kc.B2BOrgUID == orgSFID {
			out = append(out, kc)
		}
	}
	return out, nil
}

// seededPMReader returns a fixed PM for any UID.
type seededPMReader struct{ pm *model.ProjectMembership }

func (r *seededPMReader) AssembleProjectMembership(_ context.Context, _ string) (*model.ProjectMembership, time.Time, error) {
	return r.pm, time.Time{}, nil
}

// userReaderFunc implements port.UserReader with a function.
type userReaderFunc func(ctx context.Context, email string) (string, error)

func (f userReaderFunc) UsernameByEmail(ctx context.Context, email string) (string, error) {
	return f(ctx, email)
}

func newKCWriter(storage svc.MemberStorageReader, pmReader svc.PMReader, pub svc.PublisherForKC, userReader svc.UserReaderForKC) svc.KeyContactWriter {
	return svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(pmReader),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(userReader),
	)
}

// spyOrgSettings records AddPrincipal / RemovePrincipal / ChangePrincipalRole calls.
type spyOrgSettings struct {
	mu          sync.Mutex
	adds        []svc.B2BOrgSettingsAddPrincipal
	removes     []svc.B2BOrgSettingsRemovePrincipal
	roleChanges []svc.B2BOrgSettingsChangeRole
	addErr      error
	changeErr   error
}

func (s *spyOrgSettings) AddPrincipal(_ context.Context, in svc.B2BOrgSettingsAddPrincipal) (*model.B2BOrgSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adds = append(s.adds, in)
	return &model.B2BOrgSettings{}, s.addErr
}

func (s *spyOrgSettings) RemovePrincipal(_ context.Context, in svc.B2BOrgSettingsRemovePrincipal) (*model.B2BOrgSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removes = append(s.removes, in)
	return &model.B2BOrgSettings{}, nil
}

func (s *spyOrgSettings) ChangePrincipalRole(_ context.Context, in svc.B2BOrgSettingsChangeRole) (*model.B2BOrgSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roleChanges = append(s.roleChanges, in)
	return &model.B2BOrgSettings{}, s.changeErr
}

func newKCWriterWithOrgSettings(storage svc.MemberStorageReader, pmReader svc.PMReader, pub svc.PublisherForKC, userReader svc.UserReaderForKC, orgSettings *spyOrgSettings) svc.KeyContactWriter {
	return svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(pmReader),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(userReader),
		svc.WithKCOrgSettings(orgSettings),
	)
}

// ── Create tests ──────────────────────────────────────────────────────────

func TestKeyContactWriter_Create_NormalPath_PublishesInOrder(t *testing.T) {
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: "org-1", ProjectUID: "proj-1"}
	pmReader := &seededPMReader{pm: pm}
	pub := &trackingPublisher{}
	storage := newSeededStorage() // empty — no self-heal

	w := newKCWriter(storage, pmReader, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "alice", nil
	}))

	in := svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID,
		FirstName:     "Alice",
		LastName:      "Smith",
		Email:         "alice@example.com",
		Role:          "Technical Advisory Committee (TAC) Representative",
	}
	kc, err := w.Create(context.Background(), in)

	require.NoError(t, err)
	require.NotNil(t, kc)

	// Ordering invariant: PM FGA update_access → key_contact indexer → key_contact FGA put
	calls := pub.calls()
	require.True(t, len(calls) >= 3, "expected at least 3 publish calls, got %d: %v", len(calls), calls)
	// PM FGA is first
	assert.Contains(t, calls[0], "update_access", "first call must be PM FGA update_access")
	// indexer before FGA put
	indexerIdx := -1
	putIdx := -1
	for i, c := range calls {
		if strings.Contains(c, "indexer:") {
			indexerIdx = i
		}
		if strings.Contains(c, fgaconstants.GenericMemberPutSubject) {
			putIdx = i
		}
	}
	assert.Greater(t, putIdx, indexerIdx, "FGA put must come after indexer publish")
}

func TestKeyContactWriter_Create_SelfHeal_ReturnsExistingWithoutWrite(t *testing.T) {
	existing := &model.KeyContact{
		UID:           testKCUID,
		MembershipUID: testMembershipUID,
		Email:         "alice@example.com",
		Role:          "Technical Advisory Committee (TAC) Representative",
		Status:        "Active",
		UpdatedAt:     time.Now(),
	}
	storage := newSeededStorage(existing)
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", nil
	}))

	in := svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID,
		FirstName:     "Alice",
		LastName:      "Smith",
		Email:         "alice@example.com", // same email + role → self-heal
		Role:          "Technical Advisory Committee (TAC) Representative",
	}
	kc, err := w.Create(context.Background(), in)

	require.NoError(t, err)
	assert.Equal(t, testKCUID, kc.UID, "self-heal must return existing record")
	assert.Empty(t, pub.calls(), "self-heal must not publish anything")
}

// ── Update tests ──────────────────────────────────────────────────────────

func TestKeyContactWriter_Update_NoOpETag_SkipsPublish(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Role: "role-a", Status: "Active",
		UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(kc)
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "alice", nil
	}))

	// UpdateKeyContact with same data → writer returns identical kc → ETag unchanged → skip publish
	in := svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID,
		UID:           testKCUID,
	}
	_, err := w.Update(context.Background(), in)

	require.NoError(t, err)
	assert.Empty(t, pub.calls(), "no-op update must not publish")
}

func TestKeyContactWriter_Update_EmailChange_PutBeforeRemove(t *testing.T) {
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "old@example.com", Username: "old-sub",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(oldKC)
	pub := &trackingPublisher{}
	newEmail := "new@example.com"

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, "new@example.com") {
			return "new-sub", nil
		}
		return "old-sub", nil
	}))

	in := svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID,
		UID:           testKCUID,
		Email:         &newEmail,
	}
	_, err := w.Update(context.Background(), in)

	require.NoError(t, err)

	// Ordering invariant: FGA put (new sub) BEFORE FGA remove (old sub)
	calls := pub.calls()
	putIdx := -1
	removeIdx := -1
	for i, c := range calls {
		if strings.Contains(c, fgaconstants.GenericMemberPutSubject) {
			putIdx = i
		}
		if strings.Contains(c, fgaconstants.GenericMemberRemoveSubject) {
			removeIdx = i
		}
	}
	require.NotEqual(t, -1, putIdx, "FGA put must be called")
	require.NotEqual(t, -1, removeIdx, "FGA remove must be called on email change")
	assert.Less(t, putIdx, removeIdx, "FGA put must precede FGA remove")
}

func TestKeyContactWriter_Update_EmailChange_RemoveError_NotPropagated(t *testing.T) {
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "old@example.com", Username: "old-sub",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(oldKC)
	pub := &errorFGARemovePublisher{}
	newEmail := "new@example.com"

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, "new@example.com") {
			return "new-sub", nil
		}
		return "old-sub", nil
	}))

	in := svc.KeyContactUpdateInput{UID: testKCUID, MembershipUID: testMembershipUID, Email: &newEmail}
	_, err := w.Update(context.Background(), in)

	assert.NoError(t, err, "FGA remove error on email change must NOT be propagated")
	// Guards against a vacuous pass: the removal must actually have been
	// attempted and failed. Delete propagates the same helper's failure, so the
	// two callers keep opposing policies over one publication helper.
	assert.NotEqual(t, -1, firstCallIndex(pub.calls(), fgaconstants.GenericMemberRemoveSubject),
		"the failing removal must have been attempted")
}

func TestKeyContactWriter_Update_IfMatch_Mismatch_PreconditionFailed(t *testing.T) {
	kc := &model.KeyContact{UID: testKCUID, MembershipUID: testMembershipUID, UpdatedAt: time.Now()}
	storage := newSeededStorage(kc)

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, &trackingPublisher{}, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", nil
	}))

	in := svc.KeyContactUpdateInput{UID: testKCUID, MembershipUID: testMembershipUID, IfMatch: "\"stale\""}
	_, err := w.Update(context.Background(), in)

	require.Error(t, err)
	assert.True(t, pkgerrors.IsPreconditionFailed(err))
}

// ── Delete tests ──────────────────────────────────────────────────────────

func TestKeyContactWriter_Delete_LegacyAuth0Username_ResolvesToLFID(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "auth0|alice",
	}
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, "alice@example.com") {
			return "alice", nil
		}
		return "", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.NoError(t, err)
	require.Len(t, pub.accessMsgs, 1)
	msg, ok := pub.accessMsgs[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	data, ok := msg.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, "alice", data.Username)
}

func TestKeyContactWriter_Delete_OrderingInvariant_DeleteThenIndexerThenFGARemove(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "alice",
	}
	storage := newSeededStorage(kc)
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "alice", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.NoError(t, err)
	calls := pub.calls()
	indexerIdx := -1
	removeIdx := -1
	for i, c := range calls {
		if strings.Contains(c, "indexer:") {
			indexerIdx = i
		}
		if strings.Contains(c, fgaconstants.GenericMemberRemoveSubject) {
			removeIdx = i
		}
	}
	require.NotEqual(t, -1, indexerIdx, "indexer must be called on delete")
	require.NotEqual(t, -1, removeIdx, "FGA remove must be called on delete")
	assert.Less(t, indexerIdx, removeIdx, "indexer must precede FGA remove")
}

func TestKeyContactWriter_Delete_FGARemoveError_Propagated(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "alice",
	}
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "alice", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.Error(t, err, "FGA remove failure on delete must be propagated")
}

func TestKeyContactWriter_Delete_IfMatch_Mismatch_PreconditionFailed(t *testing.T) {
	kc := &model.KeyContact{UID: testKCUID, MembershipUID: testMembershipUID, UpdatedAt: time.Now()}
	storage := newSeededStorage(kc)

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, &trackingPublisher{}, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID, IfMatch: "\"stale\""}
	err := w.Delete(context.Background(), in)

	require.Error(t, err)
	assert.True(t, pkgerrors.IsPreconditionFailed(err))
}

func TestKeyContactWriter_Delete_IfMatch_Mismatch_PublishesNothing(t *testing.T) {
	kc := &model.KeyContact{UID: testKCUID, MembershipUID: testMembershipUID, UpdatedAt: time.Now()}
	storage := newSeededStorage(kc)
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID, IfMatch: "\"stale\""}
	err := w.Delete(context.Background(), in)

	require.True(t, pkgerrors.IsPreconditionFailed(err))
	assert.Empty(t, pub.calls(), "precondition failure must publish no indexer/FGA messages")
}

// ── Missing and wrong-parent safety tests ─────────────────────────────────────
// Missing-source deletes return 404 without publishing. Without a fetched source
// record, the service cannot prove the UID is globally absent; tombstoning by path
// params could delete a real document owned by another parent.

func TestKeyContactWriter_Delete_AlreadyMissing_ReturnsNotFoundNoPublish(t *testing.T) {
	pub := &trackingPublisher{}
	w := newKCWriter(newSeededStorage(), &seededPMReader{pm: &model.ProjectMembership{}}, pub,
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil }))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.True(t, pkgerrors.IsNotFound(err), "already-missing Delete must return NotFound")
	assert.Empty(t, pub.calls(),
		"already-missing delete must not publish indexer or FGA cleanup from path params")
}

func TestKeyContactWriter_Delete_MembershipMismatch_ReturnsNotFoundNoPublish(t *testing.T) {
	// Safety invariant: when the requested contact UID exists but belongs to a
	// DIFFERENT membership, the endpoint must return 404 with NO indexer or FGA
	// publish. Tombstoning by UID here would delete the contact's real indexed
	// document and revoke FGA tuples owned by the other membership.
	kc := &model.KeyContact{UID: testKCUID, MembershipUID: testMembershipUID}
	storage := newSeededStorage(kc)
	pub := &trackingPublisher{}
	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub,
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil }))

	in := svc.KeyContactDeleteInput{MembershipUID: "other-membership-uid", UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.Error(t, err)
	assert.True(t, pkgerrors.IsNotFound(err), "cross-membership delete must return 404 not 403")
	assert.Empty(t, pub.calls(),
		"cross-membership 404 MUST NOT publish any indexer or FGA message — the record belongs to another membership")
}

// ── Delete error-propagation tests ───────────────────────────────────────────

func TestKeyContactWriter_Delete_BackendError_PropagatesError(t *testing.T) {
	// Storage returns a non-NotFound error → original error returned, nothing published.
	storage := &errorGetStorage{err: pkgerrors.NewUnexpected("nats unavailable", nil)}
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", nil
	}))

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.Error(t, err)
	assert.False(t, pkgerrors.IsNotFound(err), "a backend error must not be reported as NotFound")
	assert.Empty(t, pub.calls(), "a non-NotFound read error must publish nothing")
}

func TestKeyContactWriter_Delete_WriteFailsAfterRead_PublishesNothing(t *testing.T) {
	// GetKeyContact succeeds (record exists), but DeleteKeyContact write fails.
	// Expectation: original write error returned, no indexer-delete, no FGA-remove.
	kc := &model.KeyContact{UID: testKCUID, MembershipUID: testMembershipUID, Email: "alice@example.com", Username: "alice"}
	storage := newSeededStorage(kc)
	pub := &trackingPublisher{}

	// Wire a writer whose DeleteKeyContact always fails.
	failWriter := &failingKeyContactWriter{err: pkgerrors.NewUnexpected("salesforce write unavailable", nil)}
	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(failWriter),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice", nil })),
	)

	in := svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID}
	err := w.Delete(context.Background(), in)

	require.Error(t, err)
	assert.False(t, pkgerrors.IsNotFound(err), "a write failure must not be reported as NotFound")
	assert.Empty(t, pub.calls(), "a delete write failure must not publish any indexer or FGA messages")
}

// failingKeyContactWriter is a port.KeyContactWriter whose DeleteKeyContact always fails.
type failingKeyContactWriter struct {
	mock.MockKeyContactWriterWithOK
	err error
}

func (w *failingKeyContactWriter) DeleteKeyContact(_ context.Context, _ string, _ string) error {
	return w.err
}

// countingKeyContactWriter is a port.KeyContactWriter that records how many
// times DeleteKeyContact was called, so tests can assert that grant-index
// settlement failures block the Salesforce delete rather than racing it.
type countingKeyContactWriter struct {
	mock.MockKeyContactWriterWithOK
	deleteCalls int
}

func (w *countingKeyContactWriter) DeleteKeyContact(ctx context.Context, membershipUID, uid string) error {
	w.deleteCalls++
	return w.MockKeyContactWriterWithOK.DeleteKeyContact(ctx, membershipUID, uid)
}

// nameCapturingKeyContactWriter records the KeyContactInput passed to UpdateKeyContact.
type nameCapturingKeyContactWriter struct {
	mock.MockKeyContactWriterWithOK
	got model.KeyContactInput
}

func (w *nameCapturingKeyContactWriter) UpdateKeyContact(ctx context.Context, uid string, input model.KeyContactInput) (*model.KeyContact, error) {
	w.got = input
	return w.MockKeyContactWriterWithOK.UpdateKeyContact(ctx, uid, input)
}

func TestKeyContactWriter_Update_EmailChange_NamesForwardedToWriter(t *testing.T) {
	// A replacement with first/last name must reach the Salesforce writer so a
	// new Contact created for an unknown email carries the new person's name
	// rather than the previous holder's.
	newEmail, first, last := "new.person@example.com", "New", "Person"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "old@example.com", FirstName: "Old", LastName: "Holder", Status: "Active", Role: "Representative/Voting Contact",
	}
	cw := &nameCapturingKeyContactWriter{}
	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(newSeededStorage(kc)),
		svc.WithKCWriter(cw),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(&trackingPublisher{}),
		svc.WithKCUserReader(userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil })),
		svc.WithKCOrgSettings(&spyOrgSettings{}),
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Email: &newEmail, FirstName: &first, LastName: &last,
	})

	require.NoError(t, err)
	assert.Equal(t, "New", cw.got.FirstName)
	assert.Equal(t, "Person", cw.got.LastName)
}

func TestKeyContactWriter_Update_EmailChange_NoNames_FallsBackToCurrentNames(t *testing.T) {
	// Behavior is unchanged when the caller omits names.
	newEmail := "new.person@example.com"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "old@example.com", FirstName: "Old", LastName: "Holder", Status: "Active", Role: "Representative/Voting Contact",
	}
	cw := &nameCapturingKeyContactWriter{}
	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(newSeededStorage(kc)),
		svc.WithKCWriter(cw),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(&trackingPublisher{}),
		svc.WithKCUserReader(userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil })),
		svc.WithKCOrgSettings(&spyOrgSettings{}),
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail,
	})

	require.NoError(t, err)
	assert.Equal(t, "Old", cw.got.FirstName)
	assert.Equal(t, "Holder", cw.got.LastName)
}

func TestKeyContactWriter_Update_Names_TrimmedAndNeverBlank(t *testing.T) {
	newEmail := "new.person@example.com"
	padded, blank := "  Jane ", "   "
	kc := func() *model.KeyContact {
		return &model.KeyContact{
			UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
			Email: "old@example.com", FirstName: "Old", LastName: "Holder", Status: "Active", Role: "Representative/Voting Contact",
		}
	}
	newWriter := func(cw *nameCapturingKeyContactWriter) svc.KeyContactWriter {
		return svc.NewKeyContactWriter(
			svc.WithKCStorage(newSeededStorage(kc())),
			svc.WithKCWriter(cw),
			svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
			svc.WithKCPublisher(&trackingPublisher{}),
			svc.WithKCUserReader(userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil })),
			svc.WithKCOrgSettings(&spyOrgSettings{}),
		)
	}

	t.Run("padded names are trimmed", func(t *testing.T) {
		cw := &nameCapturingKeyContactWriter{}
		_, err := newWriter(cw).Update(context.Background(), svc.KeyContactUpdateInput{
			MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail, FirstName: &padded, LastName: &padded,
		})
		require.NoError(t, err)
		assert.Equal(t, "Jane", cw.got.FirstName)
		assert.Equal(t, "Jane", cw.got.LastName)
	})

	t.Run("blank first name is a validation error", func(t *testing.T) {
		cw := &nameCapturingKeyContactWriter{}
		_, err := newWriter(cw).Update(context.Background(), svc.KeyContactUpdateInput{
			MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail, FirstName: &blank,
		})
		require.Error(t, err)
		assert.True(t, pkgerrors.IsValidation(err))
		assert.Empty(t, cw.got.Email, "writer must not be called")
	})

	t.Run("blank last name is a validation error", func(t *testing.T) {
		cw := &nameCapturingKeyContactWriter{}
		_, err := newWriter(cw).Update(context.Background(), svc.KeyContactUpdateInput{
			MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail, LastName: &blank,
		})
		require.Error(t, err)
		assert.True(t, pkgerrors.IsValidation(err))
	})
}

// ── Org-dashboard provisioning tests (Tasks 4, 5, 6) ─────────────────────────

const testOrgSFID = "001000000000000AAA"

func TestKeyContactWriter_Create_Registered_SilentProvision(t *testing.T) {
	// Registered user + send_invite=false → AddPrincipal called with SuppressNotification=true.
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{}
	storage := newSeededStorage()

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Alice", LastName: "Smith",
		Email: "alice@example.com", Role: "Technical Contact", SendInvite: false,
	})

	require.NoError(t, err)
	require.Len(t, spy.adds, 1)
	assert.True(t, spy.adds[0].SuppressNotification, "SuppressNotification must be true when send_invite=false")
	assert.Equal(t, testOrgSFID, spy.adds[0].OrgUID)
	assert.Equal(t, model.B2BOrgRoleAuditor, spy.adds[0].InvitedAs, "non-voting role maps to auditor")
}

func TestKeyContactWriter_Create_VotingContact_MapsToWriter(t *testing.T) {
	// Representative/Voting Contact role → InvitedAs=writer.
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{}
	storage := newSeededStorage()

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "bob-sub", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Bob", LastName: "Jones",
		Email: "bob@example.com", Role: "Representative/Voting Contact", SendInvite: false,
	})

	require.NoError(t, err)
	require.Len(t, spy.adds, 1)
	assert.Equal(t, model.B2BOrgRoleWriter, spy.adds[0].InvitedAs, "voting contact must map to writer")
}

func TestKeyContactWriter_Create_Unregistered_NoInvite_NoProvision(t *testing.T) {
	// Unregistered + send_invite=false → AddPrincipal NOT called.
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{}
	storage := newSeededStorage()

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Carol", LastName: "Doe",
		Email: "carol@example.com", Role: "Technical Contact", SendInvite: false,
	})

	require.NoError(t, err)
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called for unregistered user with send_invite=false")
}

func TestKeyContactWriter_Create_Unregistered_WithInvite_CallsAdd(t *testing.T) {
	// Unregistered + send_invite=true → AddPrincipal called with SuppressNotification=false.
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{}
	storage := newSeededStorage()

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Dave", LastName: "Lee",
		Email: "dave@example.com", Role: "Technical Contact", SendInvite: true,
	})

	require.NoError(t, err)
	require.Len(t, spy.adds, 1)
	assert.False(t, spy.adds[0].SuppressNotification, "SuppressNotification must be false when send_invite=true")
}

func TestKeyContactWriter_Create_AddPrincipalConflict_CreateSucceeds(t *testing.T) {
	// AddPrincipal returning Conflict must not fail Create (same email holds another role).
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{addErr: pkgerrors.NewConflict("already has access")}
	storage := newSeededStorage()

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Alice", LastName: "Smith",
		Email: "alice@example.com", Role: "Technical Contact", SendInvite: false,
	})

	require.NoError(t, err, "Conflict from AddPrincipal must be swallowed by Create")
}

func TestKeyContactWriter_Update_RoleChange_NoEmailChange_RemapsOrgDashboard(t *testing.T) {
	// Role upgrade (Technical Contact → Representative/Voting Contact) without email change
	// → ChangePrincipalRole called with InvitedAs=writer; AddPrincipal/RemovePrincipal NOT called.
	votingRole := "Representative/Voting Contact"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Role: &votingRole,
	})

	require.NoError(t, err)
	require.Len(t, spy.roleChanges, 1, "ChangePrincipalRole must be called on role change")
	assert.Equal(t, "alice@example.com", spy.roleChanges[0].Email)
	assert.Equal(t, model.B2BOrgRoleWriter, spy.roleChanges[0].InvitedAs)
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called on role-only change")
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called on role-only change")
}

func TestKeyContactWriter_Update_NoRoleChange_NoEmailChange_SkipsRemap(t *testing.T) {
	// No role in input → ChangePrincipalRole NOT called.
	title := "CTO"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Title: &title,
	})

	require.NoError(t, err)
	assert.Empty(t, spy.roleChanges, "ChangePrincipalRole must NOT be called when role is unchanged")
}

func TestKeyContactWriter_Update_NoEmailNoRole_PreservesRole(t *testing.T) {
	// When neither email nor role changes, the returned KeyContact must still
	// carry the original role (mock returns "" for unchanged Role input — coalesce).
	title := "CTO"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		&spyOrgSettings{},
	)

	got, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Title: &title,
	})

	require.NoError(t, err)
	assert.Equal(t, "Technical Contact", got.Role, "role must be preserved when not changed")
}

func TestKeyContactWriter_Update_RoleChange_NotFound_UpdateSucceeds(t *testing.T) {
	// ChangePrincipalRole returning NotFound (contact never provisioned) is a no-op.
	votingRole := "Representative/Voting Contact"
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{changeErr: pkgerrors.NewNotFound("principal not found")}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Role: &votingRole,
	})

	require.NoError(t, err, "NotFound from ChangePrincipalRole must be swallowed")
}

func TestKeyContactWriter_Update_EmailChange_ProvisionNewRevokeOld(t *testing.T) {
	// Email change: new email provisioned + old email revoke guard run.
	// Old email is the only active contact → RemovePrincipal called.
	const orgUID = testOrgSFID
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: orgUID,
		Email: "old@example.com", Status: "Active", Role: "Technical Contact",
		FirstName: "Alice", LastName: "Smith",
	}
	storage := newSeededStorage(oldKC)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: orgUID}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "new-sub", nil }),
		spy,
	)

	newEmail := "new@example.com"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Email: &newEmail, SendInvite: false,
	})

	require.NoError(t, err)
	require.Len(t, spy.adds, 1, "new email must be provisioned")
	assert.Equal(t, "new@example.com", spy.adds[0].Email)
	require.Len(t, spy.removes, 1, "old email must be revoked (last active contact)")
	assert.Equal(t, "old@example.com", spy.removes[0].Email)
}

func TestKeyContactWriter_Create_Inactive_NoProvision(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6gyyL8: an Inactive create must never call
	// AddPrincipal, the contact never held a live key_contact tuple to match.
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	spy := &spyOrgSettings{}
	storage := newSeededStorage()
	inactive := constants.RoleStatusInactive

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: pm}, &trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "eve-sub", nil }),
		spy,
	)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID, FirstName: "Eve", LastName: "Stone",
		Email: "eve@example.com", Role: "Technical Contact", Status: &inactive, SendInvite: false,
	})

	require.NoError(t, err)
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called for an Inactive create")
}

func TestKeyContactWriter_Update_StatusOnly_ActiveToInactive_ReconcilesNoRemapNoProvision(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6gyyL8: a status-only Active->Inactive update must
	// run the active-sibling dashboard reconciliation, not remap or provision.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "frank@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{}
	inactive := constants.RoleStatusInactive

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "frank-sub", nil }),
		spy,
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Status: &inactive,
	})

	require.NoError(t, err)
	require.Len(t, spy.removes, 1, "RemovePrincipal must be called when the contact turns Inactive with no active sibling")
	assert.Equal(t, "frank@example.com", spy.removes[0].Email)
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called for a contact turning Inactive")
	assert.Empty(t, spy.roleChanges, "ChangePrincipalRole (remap) must NOT be called for a contact turning Inactive")
}

// TestKeyContactWriter_Update_StatusOnly_ActiveToInactive_RevokeFailure_StillReturnsSuccess
// characterizes reviewer PRRT_kwDORegyoM6hJTGa: the API update path calls the
// void PublishKeyContactFGA wrapper, so a failed deactivation revoke is
// logged but not propagated. Convergence is still real: the grant survives
// unrevoked in key-contact-grants for the next CDC touch, whose upsert path
// uses the error-returning form and holds the replay cursor instead (see
// TestCDCConsumer_ProjectRole_Upsert_InactiveRevokeFailure_HoldsReplayCursor).
func TestKeyContactWriter_Update_StatusOnly_ActiveToInactive_RevokeFailure_StillReturnsSuccess(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "frank@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{} // fails every FGA member_remove publish
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: testMembershipUID, Username: "frank-sub", Revision: 1},
		},
	}
	inactive := constants.RoleStatusInactive

	w := newKCWriterWithGrantIndex(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub,
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "frank-sub", nil }), grants)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Status: &inactive,
	})

	require.NoError(t, err, "the API update must still report success even though the FGA revoke failed")
	var removeAttempts int
	for _, c := range pub.calls() {
		if strings.Contains(c, fgaconstants.GenericMemberRemoveSubject) {
			removeAttempts++
		}
	}
	assert.Equal(t, 1, removeAttempts, "the revoke must have been attempted, not silently skipped")
	stillRecorded, found, getErr := grants.Get(context.Background(), testKCUID)
	require.NoError(t, getErr)
	assert.True(t, found, "an unconfirmed revoke must leave the grant recorded for a later retry")
	assert.Equal(t, "frank-sub", stillRecorded.Username)
}

func TestKeyContactWriter_Update_StatusOnly_InactiveToActive_ReprovisionsAndRemaps(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6g_iUo: a status-only Inactive->Active update must
	// restore the org-dashboard principal removed at deactivation. AddPrincipal
	// covers the removed case; the remap raises a surviving downgraded principal.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "gina@example.com", Status: constants.RoleStatusInactive, Role: "Technical Contact",
		FirstName: "Gina", LastName: "Reyes",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{}
	active := constants.RoleStatusActive

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "gina-sub", nil }),
		spy,
	)

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Status: &active,
	})

	require.NoError(t, err)
	require.Len(t, spy.adds, 1, "AddPrincipal must be called on reactivation to restore dashboard access")
	assert.Equal(t, "gina@example.com", spy.adds[0].Email)
	require.Len(t, spy.roleChanges, 1, "ChangePrincipalRole must run after provision to correct a surviving downgraded principal")
	assert.Equal(t, "gina@example.com", spy.roleChanges[0].Email)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called on reactivation")
}

func TestKeyContactWriter_Update_EmailChange_NewInactive_SkipsNewProvisionReconcilesOld(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6gyyL8: an email-changing update whose new record
	// is Inactive must not provision the new email; the old email is still
	// reconciled via the existing revokeOrDowngradeOrgDashboardRole(current) call.
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "old2@example.com", Status: "Active", Role: "Technical Contact",
		FirstName: "Grace", LastName: "Hopper",
	}
	storage := newSeededStorage(oldKC)
	spy := &spyOrgSettings{}
	inactive := constants.RoleStatusInactive

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "new-sub2", nil }),
		spy,
	)

	newEmail := "new2@example.com"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Email: &newEmail, Status: &inactive, SendInvite: false,
	})

	require.NoError(t, err)
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called for the new email when the record is Inactive")
	require.Len(t, spy.removes, 1, "old email must be revoked (last active contact)")
	assert.Equal(t, "old2@example.com", spy.removes[0].Email)
}

func TestKeyContactWriter_Update_EmailChange_AlreadyInactive_NilStatus_NoFGAPut(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6hA423: an email-changing update that leaves
	// Status nil on an already-Inactive contact must coalesce the effective
	// status before the FGA publish, so no member_put can resurrect access.
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "old3@example.com", Status: constants.RoleStatusInactive, Role: "Technical Contact",
		FirstName: "Hana", LastName: "Ito",
	}
	storage := newSeededStorage(oldKC)
	spy := &spyOrgSettings{}
	pub := &subjectCapturingPublisher{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}},
		pub,
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "new-sub3", nil }),
		spy,
	)

	newEmail := "new3@example.com"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID,
		Email: &newEmail, SendInvite: false,
	})

	require.NoError(t, err)
	assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject),
		"no member_put may publish when the contact stays Inactive through a nil-Status email change")
	assert.Empty(t, spy.adds, "AddPrincipal must NOT be called while the record stays Inactive")
}

func TestKeyContactWriter_Update_EmailChange_OldDefinitiveMiss_SameEmailSiblingDoesNotJustify(t *testing.T) {
	// Reviewer PRRT_kwDORegyoM6g_359: when the old username is only the
	// stripped auth0| fallback after a definitive LFID miss, a sibling holding
	// the same old email is no proof the old tuple is justified (that email
	// belongs to no account). The old-pair revoke must still publish.
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "gone@example.com", Status: "Active", Role: "Technical Contact",
		Username: "auth0|goneuser", FirstName: "Hana", LastName: "Cole",
	}
	sibling := &model.KeyContact{
		UID: "kc-sibling-gone", MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "gone@example.com", Status: "Active", Role: "Marketing Contact",
	}
	storage := newSeededStorage(oldKC, sibling)
	pub := &subjectCapturingPublisher{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub,
		userReaderFunc(func(_ context.Context, email string) (string, error) {
			if strings.EqualFold(email, "fresh@example.com") {
				return "fresh-sub", nil
			}
			return "", pkgerrors.NewNotFound("no registered account")
		}),
		&spyOrgSettings{},
	)

	newEmail := "fresh@example.com"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail,
	})

	require.NoError(t, err)
	found := false
	for i, subj := range pub.access {
		if subj == fgaconstants.GenericMemberRemoveSubject &&
			assert.ObjectsAreEqual(pub.accessMessages[i], svc.BuildKeyContactFGARemoveMessage(testMembershipUID, "goneuser")) {
			found = true
		}
	}
	assert.True(t, found,
		"the old pair must be revoked despite a same-email sibling: the definitive miss disproves the email-to-username link; access calls: %v", pub.access)
}

func TestKeyContactWriter_Delete_LastActive_RevokesOrgAccess(t *testing.T) {
	// Delete when email is the only active contact in org → RemovePrincipal called.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: "Technical Contact",
	}
	storage := newSeededStorage(kc)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	require.Len(t, spy.removes, 1, "RemovePrincipal must be called when no other active role remains")
	assert.Equal(t, "alice@example.com", spy.removes[0].Email)
}

func TestKeyContactWriter_Delete_OtherActiveRole_SameLevel_SkipsRevoke(t *testing.T) {
	// D=auditor, R=auditor: delete one auditor-level KC while another remains — no remove, no downgrade.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameBillingContact,
	}
	otherKC := &model.KeyContact{
		UID: "other-kc-uid", MembershipUID: "other-membership", B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameTechnicalContact,
	}
	storage := newSeededStorage(kc, otherKC)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called when another active auditor-level role remains")
	assert.Empty(t, spy.roleChanges, "ChangePrincipalRole must NOT be called when roles are at the same level")
}

func TestKeyContactWriter_Delete_SiblingStatusUppercaseActive_SkipsRevoke(t *testing.T) {
	// The sibling's Status is "ACTIVE": live under case-insensitive semantics,
	// so the reconcile scan must count it and skip both remove and downgrade.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameBillingContact,
	}
	otherKC := &model.KeyContact{
		UID: "other-kc-uid", MembershipUID: "other-membership", B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "ACTIVE", Role: constants.RoleNameTechnicalContact,
	}
	storage := newSeededStorage(kc, otherKC)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called when an ACTIVE (uppercase) same-level sibling remains")
	assert.Empty(t, spy.roleChanges, "ChangePrincipalRole must NOT be called when the live sibling holds the same level")
}

func TestKeyContactWriter_Delete_VotingContact_AuditorRemains_DowngradesRole(t *testing.T) {
	// D=writer, R=auditor: delete Voting Contact while Billing Contact stays → downgrade to auditor.
	votingKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameRepresentativeVotingContact,
	}
	billingKC := &model.KeyContact{
		UID: "billing-kc-uid", MembershipUID: "other-membership", B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameBillingContact,
	}
	storage := newSeededStorage(votingKC, billingKC)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called when another active role remains")
	require.Len(t, spy.roleChanges, 1, "ChangePrincipalRole must be called to downgrade from writer to auditor")
	assert.Equal(t, model.B2BOrgRoleAuditor, spy.roleChanges[0].InvitedAs, "must downgrade to auditor (max remaining role)")
	assert.Equal(t, "alice@example.com", spy.roleChanges[0].Email)
}

func TestKeyContactWriter_Delete_VotingContact_AnotherVotingRemains_NoChange(t *testing.T) {
	// D=writer, R=writer: delete one Voting Contact while another remains — no action.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameRepresentativeVotingContact,
	}
	otherVoting := &model.KeyContact{
		UID: "other-voting-uid", MembershipUID: "other-membership", B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active", Role: constants.RoleNameRepresentativeVotingContact,
	}
	storage := newSeededStorage(kc, otherVoting)
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called when another writer-level KC exists")
	assert.Empty(t, spy.roleChanges, "ChangePrincipalRole must NOT be called when remaining role is equal or higher")
}

func TestKeyContactWriter_Delete_OrgScanError_SkipsRevoke(t *testing.T) {
	// Fail-safe: if the org scan errors (e.g. Salesforce down), skip revoke rather
	// than revoking prematurely and stranding a legitimate access holder.
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID, B2BOrgUID: testOrgSFID,
		Email: "alice@example.com", Status: "Active",
	}
	storage := newSeededStorage(kc)
	storage.listOrgErr = errors.New("salesforce unavailable")
	spy := &spyOrgSettings{}

	w := newKCWriterWithOrgSettings(storage, &seededPMReader{pm: &model.ProjectMembership{}},
		&trackingPublisher{},
		userReaderFunc(func(_ context.Context, _ string) (string, error) { return "alice-sub", nil }),
		spy,
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, spy.removes, "RemovePrincipal must NOT be called when the org scan fails (fail-safe)")
}

// ── Asynchronous FGA membership publication ───────────────────────────────

// firstCallIndex returns the index of the first call whose entry contains sub,
// or -1 when absent.
func firstCallIndex(calls []string, sub string) int {
	for i, c := range calls {
		if strings.Contains(c, sub) {
			return i
		}
	}
	return -1
}

func kcForFGA() *model.KeyContact {
	return &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "alice",
	}
}

func resolvesTo(username string) userReaderFunc {
	return func(_ context.Context, _ string) (string, error) { return username, nil }
}

func TestKeyContactWriter_Delete_FlushesAfterFGARemove(t *testing.T) {
	storage := newSeededStorage(kcForFGA())
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, resolvesTo("alice"))

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	calls := pub.calls()
	removeIdx := firstCallIndex(calls, fgaconstants.GenericMemberRemoveSubject)
	flushIdx := firstCallIndex(calls, "flush")
	require.NotEqual(t, -1, removeIdx, "FGA remove must be published on delete")
	require.NotEqual(t, -1, flushIdx,
		"delete must flush so a crash cannot discard a revocation already reported as done")
	assert.Less(t, removeIdx, flushIdx, "flush must follow the remove it confirms")
}

func TestKeyContactWriter_Delete_FlushError_Propagated(t *testing.T) {
	storage := newSeededStorage(kcForFGA())
	pub := &trackingPublisher{flushErr: errors.New("flush timed out")}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, resolvesTo("alice"))

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "indeterminate delivery must not be reported as a successful deletion")
}

func TestKeyContactWriter_Delete_FGARemovePublishError_SkipsFlush(t *testing.T) {
	storage := newSeededStorage(kcForFGA())
	pub := &errorFGARemovePublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, resolvesTo("alice"))

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "an immediate publication failure must propagate")
	assert.Equal(t, -1, firstCallIndex(pub.calls(), "flush"),
		"nothing was published, so there is no delivery to confirm")
}

// TestKeyContactWriter_Delete_SiblingScanUncertain_ReturnsErrorNotSuccess
// covers T6: an inconclusive sibling scan on delete must report failure, not
// a false success, since the record is already gone and nothing will retry it.
func TestKeyContactWriter_Delete_SiblingScanUncertain_ReturnsErrorNotSuccess(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	siblings := &mock.MockKeyContactsByMembershipReader{Err: assert.AnError}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "an inconclusive sibling scan must not be reported as a successful delete")
	assert.Empty(t, removeMessages(t, pub), "nothing was proven unjustified, so nothing must be published")
}

// TestKeyContactWriter_Delete_StalePairJustifiedByUnindexedSibling_TransfersOwnership
// covers U4: a stale indexed pair justified by a sibling that does not yet
// durably own the index entry must transfer ownership to that sibling before
// the stale entry clears.
func TestKeyContactWriter_Delete_StalePairJustifiedByUnindexedSibling_TransfersOwnership(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: "membership-old", Username: "bob-old", Revision: 1},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{
		Contacts: []*model.KeyContact{
			{UID: "sib-uid", MembershipUID: "membership-old", Email: "bob@example.com", Status: "Active"},
		},
	}
	users := userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, "bob@example.com") {
			return "bob-old", nil
		}
		return "alice", nil
	})
	kcWriter := &countingKeyContactWriter{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(kcWriter),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(users),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	require.Len(t, grants.Puts, 1, "the justifying sibling must durably own the stale pair before the entry clears")
	assert.Equal(t, "sib-uid", grants.Puts[0].UID)
	assert.Equal(t, "membership-old", grants.Puts[0].MembershipUID)
	assert.Equal(t, "bob-old", grants.Puts[0].Username)
	assert.Contains(t, grants.Deletes, testKCUID, "the stale entry clears once transferred")
	assert.Equal(t, 1, kcWriter.deleteCalls, "settlement must succeed before the Salesforce delete runs, and the happy path still deletes")
}

// TestKeyContactWriter_Delete_StalePairTransferFails_PreservesEntry covers the
// other side of U4: when the justifying sibling's own entry already carries
// an unrelated PendingRevoke marker (a slot cannot hold two), the transfer
// fails, the stale entry must be preserved, and the delete must fail rather
// than leave the deleted UID as the pair's only address (finding C). A
// sibling entry naming a different pair with no marker of its own is
// reconciled instead (see pairDurablyOwned).
func TestKeyContactWriter_Delete_StalePairTransferFails_PreservesEntry(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	otherMarker := port.KeyContactGrantRef{MembershipUID: "yet-another-membership", Username: "carol"}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: "membership-old", Username: "bob-old", Revision: 1},
			"sib-uid": {MembershipUID: "other-membership", Username: "someone-else", PendingRevoke: &otherMarker, Revision: 5},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{
		Contacts: []*model.KeyContact{
			{UID: "sib-uid", MembershipUID: "membership-old", Email: "bob@example.com", Status: "Active"},
		},
	}
	users := userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, "bob@example.com") {
			return "bob-old", nil
		}
		return "alice", nil
	})
	kcWriter := &countingKeyContactWriter{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(kcWriter),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(users),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "a failed durable-address transfer for the stale pair must fail the delete so the client retries")
	assert.Empty(t, grants.Deletes, "a failed transfer must leave the stale entry as the pair's only durable address")
	assert.Equal(t, 0, kcWriter.deleteCalls, "settlement failure must block the Salesforce delete so a client retry can re-run it")
}

// TestKeyContactWriter_Delete_MainPairTransferFails_ReturnsError covers U5: a
// failed durable-address transfer for the main pair must fail the delete
// instead of silently skipping the index clear. The sibling's own entry
// carries an unrelated PendingRevoke marker so the transfer genuinely fails
// instead of being reconciled (see pairDurablyOwned).
func TestKeyContactWriter_Delete_MainPairTransferFails_ReturnsError(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	otherMarker := port.KeyContactGrantRef{MembershipUID: "yet-another-membership", Username: "carol"}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			"sib-uid": {MembershipUID: "other-membership", Username: "someone-else", PendingRevoke: &otherMarker, Revision: 2},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{
		Contacts: []*model.KeyContact{
			{UID: "sib-uid", MembershipUID: testMembershipUID, Email: "alice@example.com", Status: "Active"},
		},
	}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "a failed durable-address transfer must fail the delete, not silently skip the index clear")
	assert.Empty(t, removeMessages(t, pub), "the pair was justified, so no remove should have been published")
}

func TestKeyContactWriter_Update_EmailChange_DoesNotFlush(t *testing.T) {
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "old@example.com", Username: "old-sub",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(oldKC)
	pub := &trackingPublisher{}
	newEmail := "new@example.com"

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, newEmail) {
			return "new-sub", nil
		}
		return "old-sub", nil
	}))

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail,
	})

	require.NoError(t, err)
	calls := pub.calls()
	require.NotEqual(t, -1, firstCallIndex(calls, fgaconstants.GenericMemberRemoveSubject),
		"email change must still revoke the superseded username")
	assert.Equal(t, -1, firstCallIndex(calls, "flush"),
		"the email-change path shares the revoke choke point with delete but must stay publish-only")
}

func TestKeyContactWriter_Update_UnchangedUsername_EmitsNoFGARemove(t *testing.T) {
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "old@example.com", Username: "alice",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(oldKC)
	pub := &trackingPublisher{}
	newEmail := "new@example.com"

	// Both addresses resolve to the same LFID, so the grant already covers the user.
	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, resolvesTo("alice"))

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail,
	})

	require.NoError(t, err)
	calls := pub.calls()
	require.NotEqual(t, -1, firstCallIndex(calls, fgaconstants.GenericMemberPutSubject),
		"the grant is still republished")
	assert.Equal(t, -1, firstCallIndex(calls, fgaconstants.GenericMemberRemoveSubject),
		"a grant and revocation for the same object and username must never both enter the stream")
}

func TestKeyContactWriter_Update_EmailChange_MemberPutPayloadUnchanged(t *testing.T) {
	oldKC := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "old@example.com", Username: "old-sub",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(oldKC)
	pub := &accessPayloadPublisher{}
	newEmail := "new@example.com"

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(func(_ context.Context, email string) (string, error) {
		if strings.EqualFold(email, newEmail) {
			return "new-sub", nil
		}
		return "old-sub", nil
	}))

	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Email: &newEmail,
	})

	require.NoError(t, err)
	require.Len(t, pub.accessMsgs, 2, "email change emits exactly one grant and one revocation")

	put, ok := pub.accessMsgs[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	assert.Equal(t, "project_membership", put.ObjectType)
	assert.Equal(t, "member_put", put.Operation)
	putData, ok := put.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, testMembershipUID, putData.UID)
	assert.Equal(t, "new-sub", putData.Username)
	assert.Equal(t, []string{"key_contact"}, putData.Relations)

	remove, ok := pub.accessMsgs[1].(fgatypes.GenericFGAMessage)
	require.True(t, ok)
	assert.Equal(t, "member_remove", remove.Operation)
	removeData, ok := remove.Data.(fgatypes.GenericMemberData)
	require.True(t, ok)
	assert.Equal(t, testMembershipUID, removeData.UID)
	assert.Equal(t, "old-sub", removeData.Username)
}

func TestKeyContactWriter_Delete_IndexerDeliverySelectionUnchanged(t *testing.T) {
	storage := newSeededStorage(kcForFGA())
	pub := &trackingPublisher{}

	w := newKCWriter(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, resolvesTo("alice"))

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.NotEqual(t, -1, firstCallIndex(pub.calls(), "indexer:"+constants.IndexKeyContactSubject),
		"indexer subject must be unchanged by the FGA publication change")
	require.Len(t, pub.indexerSync, 1)
	assert.False(t, pub.indexerSync[0],
		"the indexer keeps its own delivery selection, independent of the FGA contract")
	assert.NotNil(t, pub.indexerMsgs[0], "indexer payload must still be built and published")
}

// ── Definitive-miss revoke wiring (LFXV2-2999) ────────────────────────────────

// TestKeyContactWriter_Create_DefinitiveMiss_RevokesStaleRecordedGrant covers
// a brand-new Create whose email resolves to no registered account: it must
// still check for (and revoke) a stale grant already recorded in the index
// for this contact UID — e.g. a re-created contact reusing a UID whose prior
// grant was never cleared.
func TestKeyContactWriter_Create_DefinitiveMiss_RevokesStaleRecordedGrant(t *testing.T) {
	// MockKeyContactWriterWithOK.CreateKeyContact always assigns this fixed UID.
	const createdUID = "00000000-0000-0000-0000-000000000099"
	pmReader := &seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: "org-1", ProjectUID: "proj-1"}}
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			createdUID: {MembershipUID: testMembershipUID, Username: "stale-alice", Revision: 1},
		},
	}

	w := newKCWriterWithGrantIndex(newSeededStorage(), pmReader, pub, userReaderFunc(
		func(_ context.Context, _ string) (string, error) { return "", pkgerrors.NewNotFound("no such user") }), grants)

	_, err := w.Create(context.Background(), svc.KeyContactCreateInput{
		MembershipUID: testMembershipUID,
		FirstName:     "New",
		LastName:      "Contact",
		Email:         "unregistered@example.com",
		Role:          "Technical Contact",
	})
	require.NoError(t, err)

	removes := removeMessages(t, pub)
	require.Len(t, removes, 1, "the stale grant recorded for this contact UID must be revoked")
	assert.Equal(t, testMembershipUID, removes[0].UID)
	assert.Equal(t, "stale-alice", removes[0].Username)
	assert.Equal(t, []string{createdUID}, grants.Deletes, "the confirmed-revoked entry must be cleared")
}

// TestKeyContactWriter_Update_EmailUnchangedBranch_DefinitiveMiss_RevokesRecordedGrant
// covers the email-unchanged Update branch: when the (unchanged) email now
// resolves to no registered account — the account was renamed or
// deregistered since the contact's last successful grant — any grant still
// recorded for it must be revoked.
func TestKeyContactWriter_Update_EmailUnchangedBranch_DefinitiveMiss_RevokesRecordedGrant(t *testing.T) {
	current := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "renamed@example.com", Username: "auth0|old-alice",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(current)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: testMembershipUID, Username: "old-alice", Revision: 1},
		},
	}

	// Legacy auth0|-prefixed stored username forces a live lookup (see
	// resolveUsernameForContact); the lookup comes back as a definitive miss.
	w := newKCWriterWithGrantIndex(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(
		func(_ context.Context, _ string) (string, error) { return "", pkgerrors.NewNotFound("no such user") }), grants)

	newRole := "role-b"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Role: &newRole,
	})
	require.NoError(t, err)

	removes := removeMessages(t, pub)
	require.Len(t, removes, 1, "the recorded grant must be revoked on a definitive miss")
	assert.Equal(t, testMembershipUID, removes[0].UID)
	assert.Equal(t, "old-alice", removes[0].Username)
	assert.Equal(t, []string{testKCUID}, grants.Deletes, "the confirmed-revoked entry must be cleared")
	assert.Len(t, pub.accessMsgs, 1,
		"only the revoke's remove must be published — a put for the stripped legacy fallback "+
			"username would reassert access for an account just confirmed unregistered")
}

// TestKeyContactWriter_Update_EmailUnchangedBranch_TransientFailure_LeavesGrantUntouched
// covers a transport-level lookup failure: it must not be treated as
// evidence the email is unregistered, so a still-valid recorded grant must
// survive.
// TestKeyContactWriter_Delete_StalePairFlushFails_FailsBeforeSalesforceDelete
// covers V4 under the pre-delete settlement ordering: the stale-pair revoke
// flushes independently (flush:true), and an unconfirmed flush now fails the
// delete before the Salesforce record is removed, so the client retry can
// re-run the settlement against a record that still exists.
func TestKeyContactWriter_Delete_StalePairFlushFails_FailsBeforeSalesforceDelete(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &flushFailsOnCallPublisher{failOnCall: 1}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: "membership-old", Username: "bob-old", Revision: 1},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}
	kcWriter := &countingKeyContactWriter{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(kcWriter),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "an unconfirmed stale-pair flush must fail the delete while the record still exists")
	assert.Equal(t, 0, kcWriter.deleteCalls, "the Salesforce delete must not run after a failed settlement")
	assert.Empty(t, grants.Deletes, "an unconfirmed stale-pair flush must preserve the entry as the retry address")
	entry, found := grants.Entries[testKCUID]
	require.True(t, found)
	assert.Equal(t, "membership-old", entry.MembershipUID, "the stale pair must remain the recorded retry address")
	assert.Equal(t, "bob-old", entry.Username)
}

// TestKeyContactWriter_Delete_MainPairRevokeFailed_StaleEntryRecordsCurrentPairAsPending
// covers V5: the main pair's revoke fails after the Salesforce record is
// already deleted. With the index holding a stale pair, the failure must not
// leave the current pair with no durable retry address: recordKeyContactGrant
// must swap the entry to the current pair, carrying the stale pair forward as
// PendingRevoke, before the revoke error is returned.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_StaleEntryRecordsCurrentPairAsPending(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: testMembershipUID, Username: "alice", Revision: 1},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "the revoke failure must still surface to the caller")
	assert.Empty(t, grants.Deletes, "the entry must never be cleared on a failed revoke")
	entry, found := grants.Entries[testKCUID]
	require.True(t, found, "the current pair must be recorded as a durable retry address")
	assert.Equal(t, testMembershipUID, entry.MembershipUID)
	assert.Equal(t, "alice", entry.Username)
}

// TestKeyContactWriter_Delete_MainPairRevokeFailed_StaleIndexedPair_RecordsCurrentPair
// covers V5's stale-pair composition under the pre-delete settlement
// ordering: the stale pair is confirmed-revoked before the Salesforce delete,
// so when the main pair's own revoke then fails, recordKeyContactGrant must
// record the current pair as the durable retry address. The stale pair needs
// no marker: its revoke was already confirmed during settlement.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_StaleIndexedPair_RecordsCurrentPair(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	// Only the main pair's remove fails; the stale pair's settlement succeeds.
	pub := &failOnMembershipRemovePublisher{failMembershipUID: testMembershipUID}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: "membership-old", Username: "bob-old", Revision: 1},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}
	kcWriter := &countingKeyContactWriter{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(kcWriter),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "the main pair's revoke failure must still surface to the caller")
	assert.Equal(t, 1, kcWriter.deleteCalls, "the stale pair settled, so the Salesforce delete must have run")
	entry, found := grants.Entries[testKCUID]
	require.True(t, found, "the current pair must be recorded as a durable retry address")
	assert.Equal(t, testMembershipUID, entry.MembershipUID, "the entry must swap to the current pair")
	assert.Equal(t, "alice", entry.Username)
}

// TestKeyContactWriter_Delete_MainPairRevokeFailed_NoIndexEntry_RecordsCurrentPair
// covers V5 with no index entry at all: the revoke failure must still leave a
// durable retry address behind for the current pair.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_NoIndexEntry_RecordsCurrentPair(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{}
	grants := &mock.MockKeyContactGrantIndex{}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err)
	entry, found := grants.Entries[testKCUID]
	require.True(t, found, "a durable retry address must be recorded even with no prior entry")
	assert.Equal(t, testMembershipUID, entry.MembershipUID)
	assert.Equal(t, "alice", entry.Username)
	assert.Nil(t, entry.PendingRevoke, "there was no prior pair to supersede")
}

// TestKeyContactWriter_Delete_MainPairRevokeFailed_RecordFailure_StillReturnsRevokeError
// covers V5's failure composition: when recordKeyContactGrant itself cannot
// write the retry address, the original revoke error must still be returned
// rather than a recording error masking it.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_RecordFailure_StillReturnsRevokeError(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{}
	grants := &mock.MockKeyContactGrantIndex{PutErr: assert.AnError}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "the original revoke failure must still surface even when recording the retry address also fails")
}

// nthRemoveFailsPublisher fails only the Nth member_remove Access call
// (1-indexed), letting an earlier or later remove in the same Delete succeed.
type nthRemoveFailsPublisher struct {
	trackingPublisher
	accessMsgs   []any
	failOnRemove int
	removeCalls  int
}

func (p *nthRemoveFailsPublisher) Access(ctx context.Context, subject string, msg any) error {
	_ = p.trackingPublisher.Access(ctx, subject, msg)
	if !strings.Contains(subject, fgaconstants.GenericMemberRemoveSubject) {
		return nil
	}
	p.accessMsgs = append(p.accessMsgs, msg)
	p.removeCalls++
	if p.removeCalls == p.failOnRemove {
		return pkgerrors.NewUnexpected("nats unavailable", nil)
	}
	return nil
}

// ── W3: PendingRevoke marker drain on API delete ─────────────────────────────

// TestKeyContactWriter_Delete_PendingRevokeMarker_DrainsBeforeIndexClear
// covers W3: a PendingRevoke marker for a superseded pair, unrelated to the
// live pair being deleted, must have its own member_remove published and
// confirmed before the whole entry is erased.
func TestKeyContactWriter_Delete_PendingRevokeMarker_DrainsBeforeIndexClear(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {
				MembershipUID: testMembershipUID, Username: "alice", Revision: 1,
				PendingRevoke: &port.KeyContactGrantRef{MembershipUID: "old-membership", Username: "old-bob"},
			},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	removes := removeMessages(t, pub)
	require.Len(t, removes, 2, "both the live pair and the marker's pair must be revoked")
	assert.Equal(t, testMembershipUID, removes[0].UID, "the live pair is revoked first")
	assert.Equal(t, "alice", removes[0].Username)
	assert.Equal(t, "old-membership", removes[1].UID, "the marker's pair is drained afterward")
	assert.Equal(t, "old-bob", removes[1].Username)
	require.Len(t, grants.Deletes, 1, "the entry is erased once the marker is confirmed drained")
	assert.Equal(t, testKCUID, grants.Deletes[0])
}

// TestKeyContactWriter_Delete_PendingRevokeMarkerDrainFails_PreservesMarker
// covers W3's failure path: when the marker's own revoke cannot be
// confirmed, the entry must be preserved (live pair cleared, marker kept)
// rather than erased outright, and the delete must report an error.
func TestKeyContactWriter_Delete_PendingRevokeMarkerDrainFails_PreservesMarker(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &nthRemoveFailsPublisher{failOnRemove: 2}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {
				MembershipUID: testMembershipUID, Username: "alice", Revision: 1,
				PendingRevoke: &port.KeyContactGrantRef{MembershipUID: "old-membership", Username: "old-bob"},
			},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "an unconfirmed marker drain must fail the delete, not erase its only retry address")
	assert.Empty(t, grants.Deletes, "the entry must never be erased while the marker is unconfirmed")
	entry, found := grants.Entries[testKCUID]
	require.True(t, found, "the entry must be preserved for the marker's own future retry")
	assert.Empty(t, entry.MembershipUID, "the live pair, already confirmed revoked, is cleared")
	assert.Empty(t, entry.Username)
	require.NotNil(t, entry.PendingRevoke, "the unconfirmed marker must remain as the retry address")
	assert.Equal(t, "old-membership", entry.PendingRevoke.MembershipUID)
	assert.Equal(t, "old-bob", entry.PendingRevoke.Username)
}

// TestKeyContactWriter_Delete_PendingRevokeMarkerJustifiedByUnindexedSibling_TransfersOwnership
// covers W3's justified path: a live sibling on the marker's own membership
// still justifies its pair, so ownership transfers to that sibling instead
// of publishing a remove, and the entry is still cleared afterward.
func TestKeyContactWriter_Delete_PendingRevokeMarkerJustifiedByUnindexedSibling_TransfersOwnership(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {
				MembershipUID: testMembershipUID, Username: "alice", Revision: 1,
				PendingRevoke: &port.KeyContactGrantRef{MembershipUID: "old-membership", Username: "old-bob"},
			},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: "sib-x", MembershipUID: "old-membership", Email: "bob@example.com", Status: "Active"},
	}}
	users := userReaderFunc(func(_ context.Context, email string) (string, error) {
		if email == "bob@example.com" {
			return "old-bob", nil
		}
		return "alice", nil
	})

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(users),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	removes := removeMessages(t, pub)
	require.Len(t, removes, 1, "the justified marker pair is not revoked, only the live pair is")
	assert.Equal(t, testMembershipUID, removes[0].UID)
	sibEntry, found := grants.Entries["sib-x"]
	require.True(t, found, "the justifying sibling must be given a durable entry for the marker's pair")
	assert.Equal(t, "old-membership", sibEntry.MembershipUID)
	assert.Equal(t, "old-bob", sibEntry.Username)
	require.Len(t, grants.Deletes, 1, "the entry is erased once the marker's ownership transfer confirms")
	assert.Equal(t, testKCUID, grants.Deletes[0])
}

func TestKeyContactWriter_Update_EmailUnchangedBranch_TransientFailure_LeavesGrantUntouched(t *testing.T) {
	current := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "auth0|alice",
		Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
	}
	storage := newSeededStorage(current)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: testMembershipUID, Username: "alice", Revision: 1},
		},
	}

	w := newKCWriterWithGrantIndex(storage, &seededPMReader{pm: &model.ProjectMembership{}}, pub, userReaderFunc(
		func(_ context.Context, _ string) (string, error) {
			return "", pkgerrors.NewUnexpected("auth-service unreachable", nil)
		}), grants)

	newRole := "role-b"
	_, err := w.Update(context.Background(), svc.KeyContactUpdateInput{
		MembershipUID: testMembershipUID, UID: testKCUID, Role: &newRole,
	})
	require.NoError(t, err)

	assert.Empty(t, removeMessages(t, pub), "a transient lookup failure must not revoke a still-valid grant")
	assert.Empty(t, grants.Deletes, "the recorded grant must survive an inconclusive lookup")
}

// ── #1033: a username that is not a well-formed LF username is unresolved ───

// putMessages returns the member_put payloads the publisher received.
func putMessages(t *testing.T, p *accessPayloadPublisher) []fgatypes.GenericMemberData {
	t.Helper()
	var out []fgatypes.GenericMemberData
	for _, msg := range p.accessMsgs {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		if !ok || fgaMsg.Operation != "member_put" {
			continue
		}
		data, ok := fgaMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		out = append(out, data)
	}
	return out
}

// TestKeyContactWriter_MalformedUsername_SavedWithoutGrant covers #1033 on the
// create and update paths: a malformed reply, a malformed stored username, and
// a malformed auth0|-stripped value all leave the contact saved with no
// username, no member_put, no recorded grant and no org-dashboard entry.
func TestKeyContactWriter_MalformedUsername_SavedWithoutGrant(t *testing.T) {
	pm := &model.ProjectMembership{UID: testMembershipUID, B2BOrgUID: testOrgSFID}
	malformedReply := userReaderFunc(func(_ context.Context, _ string) (string, error) {
		return "", malformedUsernameErr()
	})
	newWriter := func(storage svc.MemberStorageReader, pub *accessPayloadPublisher, reader userReaderFunc, grants port.KeyContactGrantIndex, spy *spyOrgSettings) svc.KeyContactWriter {
		return svc.NewKeyContactWriter(
			svc.WithKCStorage(storage),
			svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
			svc.WithKCProjectMembershipReader(&seededPMReader{pm: pm}),
			svc.WithKCPublisher(pub),
			svc.WithKCUserReader(reader),
			svc.WithKCGrantIndex(grants),
			svc.WithKCOrgSettings(spy),
		)
	}
	assertNoGrant := func(t *testing.T, pub *accessPayloadPublisher, grants *mock.MockKeyContactGrantIndex, spy *spyOrgSettings) {
		t.Helper()
		assert.Empty(t, putMessages(t, pub), "no member_put may carry a malformed username")
		assert.Empty(t, grants.Puts, "no grant may be recorded")
		assert.Empty(t, spy.adds, "no org-dashboard entry may be provisioned")
	}

	t.Run("create with a malformed reply", func(t *testing.T) {
		pub := &accessPayloadPublisher{}
		grants := &mock.MockKeyContactGrantIndex{}
		spy := &spyOrgSettings{}
		created, err := newWriter(newSeededStorage(), pub, malformedReply, grants, spy).Create(context.Background(), svc.KeyContactCreateInput{
			MembershipUID: testMembershipUID, FirstName: "John", LastName: "Doe",
			Email: "spaced@example.com", Role: "Technical Contact",
		})
		require.NoError(t, err, "the key contact is saved")
		require.NotNil(t, created)
		assert.Empty(t, created.Username)
		assertNoGrant(t, pub, grants, spy)
	})

	for _, tc := range []struct {
		name            string
		currentUsername string
		reader          userReaderFunc
	}{
		{
			name:            "update with a malformed stored username",
			currentUsername: "john doe",
			reader: userReaderFunc(func(_ context.Context, _ string) (string, error) {
				return "jdoe", nil
			}),
		},
		{
			name:            "update with a malformed auth0|-stripped username",
			currentUsername: "auth0|john doe",
			reader:          malformedReply,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &model.KeyContact{
				UID: testKCUID, MembershipUID: testMembershipUID,
				Email: "spaced@example.com", Username: tc.currentUsername,
				Role: "role-a", Status: "Active", UpdatedAt: time.Now(),
			}
			pub := &accessPayloadPublisher{}
			grants := &mock.MockKeyContactGrantIndex{}
			spy := &spyOrgSettings{}
			newRole := "role-b"
			updated, err := newWriter(newSeededStorage(current), pub, tc.reader, grants, spy).Update(context.Background(), svc.KeyContactUpdateInput{
				MembershipUID: testMembershipUID, UID: testKCUID, Role: &newRole,
			})
			require.NoError(t, err, "the key contact is saved")
			require.NotNil(t, updated)
			assert.Empty(t, updated.Username)
			assertNoGrant(t, pub, grants, spy)
		})
	}
}

// ── X1: index-fallback username must not accept email-only justification ────

// TestKeyContactWriter_Delete_IndexFallbackUsername_SameEmailSiblingDoesNotJustify
// covers X1: when live resolution of the contact's own email comes up empty
// (a definitive miss) and the username used for the main-pair revoke falls
// back to the grant index's recorded username, a sibling that merely shares
// the same (unregistered) email must not directly justify that pair. Direct
// email justification is reserved for a pair whose username came from live
// resolution; the fallback username's own email is not proof the sibling is
// the same registered person.
func TestKeyContactWriter_Delete_IndexFallbackUsername_SameEmailSiblingDoesNotJustify(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "dup@example.com", Username: "",
	}
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {MembershipUID: testMembershipUID, Username: "old-lfid", Revision: 1},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: "sib-uid", MembershipUID: testMembershipUID, Email: "dup@example.com", Status: "Active"},
	}}
	users := userReaderFunc(func(_ context.Context, _ string) (string, error) {
		// The shared email resolves to no registered account at all, for
		// both this contact and its duplicate-email sibling.
		return "", pkgerrors.NewNotFound("no such user")
	})

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(users),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	removes := removeMessages(t, pub)
	require.Len(t, removes, 1,
		"the stale LFID's own pair must be revoked, not falsely justified by a same-email sibling that itself resolves to no registered account")
	assert.Equal(t, testMembershipUID, removes[0].UID)
	assert.Equal(t, "old-lfid", removes[0].Username)
	assert.Equal(t, []string{testKCUID}, grants.Deletes, "the confirmed-revoked entry must be cleared")
}

// TestKeyContactWriter_Delete_LiveResolvedUsername_SameEmailSiblingJustifies is
// the positive control for X1: when the username comes from live resolution
// (not the index fallback), a sibling record sharing that same email still
// directly justifies the pair, preserving prior behavior.
func TestKeyContactWriter_Delete_LiveResolvedUsername_SameEmailSiblingJustifies(t *testing.T) {
	kc := &model.KeyContact{
		UID: testKCUID, MembershipUID: testMembershipUID,
		Email: "alice@example.com", Username: "alice",
	}
	storage := newSeededStorage(kc)
	pub := &accessPayloadPublisher{}
	siblings := &mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
		{UID: "sib-uid", MembershipUID: testMembershipUID, Email: "alice@example.com", Status: "Active"},
	}}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.NoError(t, err)
	assert.Empty(t, removeMessages(t, pub),
		"a live-resolved username's own email may still directly justify a same-email sibling")
}

// ── X2: a PendingRevoke marker must be drained, not dropped, before a ────────
// ── main-pair revoke failure records a new supersede over it ────────────────

// TestKeyContactWriter_Delete_MainPairRevokeFailed_ExistingMarkerDrainedBeforeRecord
// covers X2's success path: the entry holds a stale live pair plus an
// existing PendingRevoke marker for an unrelated pair, and the main-pair
// revoke fails. Before recordKeyContactGrant would supersede the stale live
// pair into that single marker slot (dropping the existing marker's pair
// unaddressed), the existing marker must be drained: its own member_remove
// must be published.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_ExistingMarkerDrainedBeforeRecord(t *testing.T) {
	kc := kcForFGA() // MembershipUID: testMembershipUID, Username: "alice"
	storage := newSeededStorage(kc)
	pub := &nthRemoveFailsPublisher{failOnRemove: 2}
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {
				MembershipUID: "membership-old", Username: "bob-old", Revision: 1,
				PendingRevoke: &port.KeyContactGrantRef{MembershipUID: "membership-older", Username: "carol-older"},
			},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "the main-pair revoke failure must still surface to the caller")

	var drainedMarker bool
	for _, raw := range pub.accessMsgs {
		msg, ok := raw.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		data, ok := msg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		if data.UID == "membership-older" && data.Username == "carol-older" {
			drainedMarker = true
		}
	}
	assert.True(t, drainedMarker,
		"the existing marker's pair must be revoked (drained) before recordKeyContactGrant runs, not silently overwritten")

	entry, found := grants.Entries[testKCUID]
	require.True(t, found)
	if entry.PendingRevoke != nil {
		assert.NotEqual(t, "membership-older", entry.PendingRevoke.MembershipUID,
			"the old marker must not still occupy the marker slot: it was drained, not overwritten in place")
	}
}

// TestKeyContactWriter_Delete_MainPairRevokeFailed_MarkerDrainFails_SkipsRecord
// covers X2's failure path: when the existing marker's own drain cannot be
// confirmed, recordKeyContactGrant must not run at all (it would drop the
// marker's only durable address). The entry must be left exactly as read.
func TestKeyContactWriter_Delete_MainPairRevokeFailed_MarkerDrainFails_SkipsRecord(t *testing.T) {
	kc := kcForFGA()
	storage := newSeededStorage(kc)
	pub := &errorFGARemovePublisher{} // fails every FGA member_remove publish
	grants := &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{
			testKCUID: {
				MembershipUID: "membership-old", Username: "bob-old", Revision: 1,
				PendingRevoke: &port.KeyContactGrantRef{MembershipUID: "membership-older", Username: "carol-older"},
			},
		},
	}
	siblings := &mock.MockKeyContactsByMembershipReader{}

	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(storage),
		svc.WithKCWriter(mock.NewMockKeyContactWriterWithOK()),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(resolvesTo("alice")),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(siblings),
	)

	err := w.Delete(context.Background(), svc.KeyContactDeleteInput{MembershipUID: testMembershipUID, UID: testKCUID})

	require.Error(t, err, "the delete must still report an error")
	entry, found := grants.Entries[testKCUID]
	require.True(t, found, "the entry must be preserved, not cleared")
	assert.Equal(t, "membership-old", entry.MembershipUID, "the live pair must be left exactly as read")
	assert.Equal(t, "bob-old", entry.Username)
	require.NotNil(t, entry.PendingRevoke, "the existing marker must not be dropped when its drain fails")
	assert.Equal(t, "membership-older", entry.PendingRevoke.MembershipUID)
	assert.Equal(t, "carol-older", entry.PendingRevoke.Username)
}

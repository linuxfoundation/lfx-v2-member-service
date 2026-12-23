// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service_test

import (
	"context"
	"slices"
	"strconv"
	"testing"

	fgaconstants "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-member-service/internal/infrastructure/mock"
	natsinf "github.com/linuxfoundation/lfx-v2-member-service/internal/infrastructure/nats"
	svc "github.com/linuxfoundation/lfx-v2-member-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/constants"
	pkgerrors "github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover permissions written before malformed usernames were
// rejected (#1033) and never recorded in the grant index: the rejected reply is
// then the only address left for the revoke.

const (
	atSignReply = "user@example.org"
	oldEmail    = "old@example.com"
	newEmail    = "new@example.com"
)

// replyReader answers each email with a raw reply, rejecting malformed ones the
// way the real reader does. An unlisted email is a confirmed miss.
func replyReader(replies map[string]string) userReaderFunc {
	return func(_ context.Context, email string) (string, error) {
		reply, ok := replies[email]
		if !ok {
			return "", pkgerrors.NewNotFound("user not found")
		}
		if !natsinf.IsWellFormedLFUsername(reply) {
			return "", natsinf.NewMalformedUsernameError("malformed reply", reply)
		}
		return reply, nil
	}
}

func removedUsernames(t *testing.T, pub *accessPayloadPublisher) []string {
	t.Helper()
	var out []string
	for _, remove := range removeMessages(t, pub) {
		assert.Equal(t, testMembershipUID, remove.UID)
		out = append(out, remove.Username)
	}
	return out
}

func assertNoMemberPut(t *testing.T, pub *accessPayloadPublisher) {
	t.Helper()
	assert.NotContains(t, pub.calls(), "access:"+fgaconstants.GenericMemberPutSubject,
		"a malformed username must never be granted")
}

func TestKeyContactWriter_Delete_MalformedReply_RevokesUnrecordedGrant(t *testing.T) {
	sibling := &model.KeyContact{UID: "kc-2", MembershipUID: testMembershipUID, Email: newEmail, Status: "Active"}
	inactiveSibling := &model.KeyContact{UID: "kc-2", MembershipUID: testMembershipUID, Email: newEmail, Status: constants.RoleStatusInactive}
	recorded := map[string]port.KeyContactGrant{"kc-1": {MembershipUID: testMembershipUID, Username: "alice", Revision: 1}}
	tests := []struct {
		name     string
		replies  map[string]string
		grants   map[string]port.KeyContactGrant
		siblings []*model.KeyContact
		want     []string
	}{
		{name: "at sign", replies: map[string]string{oldEmail: atSignReply}, want: []string{atSignReply}},
		{name: "padded", replies: map[string]string{oldEmail: " alice\n"}, want: []string{"alice"}},
		{name: "inner space was never granted", replies: map[string]string{oldEmail: "john doe"}},
		{name: "recorded pair is revoked too", replies: map[string]string{oldEmail: atSignReply}, grants: recorded,
			want: []string{atSignReply, "alice"}},
		{name: "live sibling with the same reply keeps it", replies: map[string]string{oldEmail: atSignReply, newEmail: atSignReply},
			siblings: []*model.KeyContact{sibling}},
		{name: "live sibling with another reply does not", replies: map[string]string{oldEmail: atSignReply, newEmail: "bob@example.org"},
			siblings: []*model.KeyContact{sibling}, want: []string{atSignReply}},
		{name: "inactive sibling does not", replies: map[string]string{oldEmail: atSignReply, newEmail: atSignReply},
			siblings: []*model.KeyContact{inactiveSibling}, want: []string{atSignReply}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
			pub := &accessPayloadPublisher{}
			grants := &mock.MockKeyContactGrantIndex{Entries: tt.grants}
			w := newKCWriterWithSiblingReader(newSeededStorage(current), pub, replyReader(tt.replies), grants,
				&mock.MockKeyContactsByMembershipReader{Contacts: tt.siblings})

			require.NoError(t, w.Delete(context.Background(), svc.KeyContactDeleteInput{UID: "kc-1", MembershipUID: testMembershipUID}))

			assert.Equal(t, tt.want, removedUsernames(t, pub))
			assertNoMemberPut(t, pub)
		})
	}
}

// removeFailingPublisher fails the member_remove of the listed usernames.
type removeFailingPublisher struct {
	accessPayloadPublisher
	failUsernames []string
}

func (p *removeFailingPublisher) Access(ctx context.Context, subject string, msg any) error {
	if err := p.accessPayloadPublisher.Access(ctx, subject, msg); err != nil {
		return err
	}
	if fgaMsg, ok := msg.(fgatypes.GenericFGAMessage); ok && fgaMsg.Operation == "member_remove" {
		if data, ok := fgaMsg.Data.(fgatypes.GenericMemberData); ok && slices.Contains(p.failUsernames, data.Username) {
			return assert.AnError
		}
	}
	return nil
}

// The recorded grant is the contact's valid access: a malformed reply must not
// get it revoked ahead of a Salesforce delete that can still be refused.
func TestKeyContactWriter_Delete_MalformedReply_RefusedDeleteKeepsRecordedGrant(t *testing.T) {
	current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
		"kc-1": {MembershipUID: testMembershipUID, Username: "alice", Revision: 1}}}
	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(newSeededStorage(current)),
		svc.WithKCWriter(&failingKeyContactWriter{err: pkgerrors.NewUnexpected("salesforce refused the delete")}),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(replyReader(map[string]string{oldEmail: atSignReply})),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(&mock.MockKeyContactsByMembershipReader{}),
	)

	require.Error(t, w.Delete(context.Background(), svc.KeyContactDeleteInput{UID: "kc-1", MembershipUID: testMembershipUID}))

	assert.Empty(t, removedUsernames(t, pub))
	assert.Equal(t, "alice", grants.Entries["kc-1"].Username)
}

func TestKeyContactWriter_Delete_MalformedReply_FailedRevokeKeepsRetryAddress(t *testing.T) {
	alice := port.KeyContactGrantRef{MembershipUID: testMembershipUID, Username: "alice"}
	rejected := port.KeyContactGrantRef{MembershipUID: testMembershipUID, Username: atSignReply}
	bob := port.KeyContactGrantRef{MembershipUID: testMembershipUID, Username: "bob"}
	tests := []struct {
		name       string
		fail       []string
		marker     *port.KeyContactGrantRef
		wantLive   string
		wantMarker *port.KeyContactGrantRef
	}{
		{name: "rejected username only", fail: []string{atSignReply}, wantMarker: &rejected},
		{name: "recorded username only", fail: []string{"alice"}, wantLive: alice.Username},
		{name: "both", fail: []string{"alice", atSignReply}, wantLive: alice.Username, wantMarker: &rejected},
		{name: "an earlier marker holds the slot", fail: []string{atSignReply}, marker: &bob, wantMarker: &rejected},
		{name: "an earlier marker that cannot be drained keeps the slot", fail: []string{atSignReply, "bob"}, marker: &bob, wantMarker: &bob},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
			pub := &removeFailingPublisher{failUsernames: tt.fail}
			grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
				"kc-1": {MembershipUID: alice.MembershipUID, Username: alice.Username, Revision: 1, PendingRevoke: tt.marker}}}
			w := newKCWriterWithSiblingReader(newSeededStorage(current), pub,
				replyReader(map[string]string{oldEmail: atSignReply}), grants, &mock.MockKeyContactsByMembershipReader{})

			require.Error(t, w.Delete(context.Background(), svc.KeyContactDeleteInput{UID: "kc-1", MembershipUID: testMembershipUID}),
				"a failed revoke must not be reported as done")

			removed := removedUsernames(t, &pub.accessPayloadPublisher)
			assert.Contains(t, removed, "alice")
			assert.Contains(t, removed, atSignReply)
			assert.Equal(t, tt.wantLive, grants.Entries["kc-1"].Username)
			assert.Equal(t, tt.wantMarker, grants.Entries["kc-1"].PendingRevoke)
		})
	}
}

// putFailingGrantIndex fails Put for one uid.
type putFailingGrantIndex struct {
	*mock.MockKeyContactGrantIndex
	failUID string
}

func (i *putFailingGrantIndex) Put(ctx context.Context, uid string, grant port.KeyContactGrant) error {
	if uid == i.failUID {
		return assert.AnError
	}
	return i.MockKeyContactGrantIndex.Put(ctx, uid, grant)
}

// A sibling justifies the recorded pair but cannot take ownership of it, so the
// delete returns early: the rejected username must already be addressable.
func TestKeyContactWriter_Delete_MalformedReply_FailedTransferKeepsRetryAddress(t *testing.T) {
	current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
	pub := &removeFailingPublisher{failUsernames: []string{atSignReply}}
	grants := &putFailingGrantIndex{failUID: "kc-2", MockKeyContactGrantIndex: &mock.MockKeyContactGrantIndex{
		Entries: map[string]port.KeyContactGrant{"kc-1": {MembershipUID: testMembershipUID, Username: "alice", Revision: 1}}}}
	w := svc.NewKeyContactWriter(
		svc.WithKCStorage(newSeededStorage(current)),
		svc.WithKCWriter(&countingKeyContactWriter{}),
		svc.WithKCProjectMembershipReader(&seededPMReader{pm: &model.ProjectMembership{UID: testMembershipUID}}),
		svc.WithKCPublisher(pub),
		svc.WithKCUserReader(replyReader(map[string]string{oldEmail: atSignReply, newEmail: "alice"})),
		svc.WithKCGrantIndex(grants),
		svc.WithKCSiblingReader(&mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
			{UID: "kc-2", MembershipUID: testMembershipUID, Email: newEmail, Status: "Active"}}}),
	)

	require.Error(t, w.Delete(context.Background(), svc.KeyContactDeleteInput{UID: "kc-1", MembershipUID: testMembershipUID}))

	assert.Equal(t, []string{atSignReply}, removedUsernames(t, &pub.accessPayloadPublisher))
	require.NotNil(t, grants.Entries["kc-1"].PendingRevoke)
	assert.Equal(t, atSignReply, grants.Entries["kc-1"].PendingRevoke.Username)
}

func TestKeyContactWriter_Delete_MalformedReply_SiblingKeepsRejectedUsername(t *testing.T) {
	current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
		"kc-1": {MembershipUID: testMembershipUID, Username: "alice", Revision: 1},
		"kc-2": {MembershipUID: testMembershipUID, Username: "bob", Revision: 1}}}
	w := newKCWriterWithSiblingReader(newSeededStorage(current), pub,
		replyReader(map[string]string{oldEmail: atSignReply, newEmail: atSignReply}), grants,
		&mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
			{UID: "kc-2", MembershipUID: testMembershipUID, Email: newEmail, Status: "Active"}}})

	require.NoError(t, w.Delete(context.Background(), svc.KeyContactDeleteInput{UID: "kc-1", MembershipUID: testMembershipUID}))

	assert.Equal(t, []string{"alice"}, removedUsernames(t, pub))
	assertNoMemberPut(t, pub)
	assert.Equal(t, "bob", grants.Entries["kc-2"].Username, "the sibling's own entry is untouched")
	assert.NotContains(t, grants.Entries, "kc-1")
}

func TestCDCConsumer_ProjectRole_Upsert_Active_InnerWhitespace_KeepsRecordedGrant(t *testing.T) {
	for _, reply := range []string{"john\tdoe", "john\ndoe", "john\rdoe", "john\fdoe"} {
		t.Run(strconv.Quote(reply), func(t *testing.T) {
			kc := &model.KeyContact{UID: sfid("kc-ws"), MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
			pub := &subjectCapturingPublisher{}
			grants := &mock.MockKeyContactGrantIndex{Entries: map[string]port.KeyContactGrant{
				kc.UID: {MembershipUID: testMembershipUID, Username: "alice", Revision: 1}}}
			consumer := newProjectRoleCDCConsumer(kc, pub,
				svc.WithCDCUserReader(replyReader(map[string]string{oldEmail: reply})),
				svc.WithCDCKeyContactGrantIndex(grants),
				svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
			)

			require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", &fakeReplayStore{}))

			assert.Empty(t, removedUsernames(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages}))
			assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject), "a malformed username must never be granted")
			assert.Equal(t, "alice", grants.Entries[kc.UID].Username)
		})
	}
}

func TestKeyContactWriter_Update_EmailChange_MalformedOldReply_RevokesUnrecordedGrant(t *testing.T) {
	tests := []struct {
		name     string
		newReply string
		want     []string
	}{
		{"new address resolves to another account", "bob", []string{atSignReply}},
		{"new address belongs to the same account", atSignReply, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
			pub := &accessPayloadPublisher{}
			w := newKCWriterWithSiblingReader(newSeededStorage(current), pub,
				replyReader(map[string]string{oldEmail: atSignReply, newEmail: tt.newReply}),
				&mock.MockKeyContactGrantIndex{}, &mock.MockKeyContactsByMembershipReader{})

			email := newEmail
			updated, err := w.Update(context.Background(), svc.KeyContactUpdateInput{UID: "kc-1", MembershipUID: testMembershipUID, Email: &email})

			require.NoError(t, err)
			assert.NotEqual(t, atSignReply, updated.Username)
			assert.Equal(t, tt.want, removedUsernames(t, pub))
			if tt.newReply == atSignReply {
				assertNoMemberPut(t, pub)
			}
		})
	}
}

func TestKeyContactWriter_Update_Deactivated_MalformedReply_RevokesUnrecordedGrant(t *testing.T) {
	current := &model.KeyContact{UID: "kc-1", MembershipUID: testMembershipUID, Email: oldEmail, Status: "Active"}
	pub := &accessPayloadPublisher{}
	grants := &mock.MockKeyContactGrantIndex{}
	w := newKCWriterWithSiblingReader(newSeededStorage(current), pub, replyReader(map[string]string{oldEmail: atSignReply}),
		grants, &mock.MockKeyContactsByMembershipReader{})

	status := constants.RoleStatusInactive
	updated, err := w.Update(context.Background(), svc.KeyContactUpdateInput{UID: "kc-1", MembershipUID: testMembershipUID, Status: &status})

	require.NoError(t, err)
	assert.Empty(t, updated.Username, "the malformed value must not reach the indexed document")
	assert.Equal(t, []string{atSignReply}, removedUsernames(t, pub))
	assertNoMemberPut(t, pub)
	assert.Empty(t, grants.Puts, "a revoke must not record a grant")
}

func TestCDCConsumer_ProjectRole_Upsert_Inactive_MalformedReply_RevokesUnrecordedGrant(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status string
		want   []string
	}{
		{"inactive", constants.RoleStatusInactive, []string{atSignReply}},
		{"active is left alone", "Active", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kc := &model.KeyContact{UID: sfid("kc-at"), MembershipUID: testMembershipUID, Email: oldEmail, Status: tt.status}
			pub := &subjectCapturingPublisher{}
			consumer := newProjectRoleCDCConsumer(kc, pub,
				svc.WithCDCUserReader(replyReader(map[string]string{oldEmail: atSignReply})),
				svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
				svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
			)
			replay := &fakeReplayStore{}

			require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

			assert.Equal(t, tt.want, removedUsernames(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages}))
			assert.False(t, pub.hasAccess(fgaconstants.GenericMemberPutSubject), "a malformed username must never be granted")
			assert.NotEmpty(t, replay.savedAll, "a settled revoke must not hold the replay cursor")
		})
	}
}

// replyOnce answers the first lookup with the malformed reply and fails every
// later one, the way auth-service dropping out between two lookups would.
func replyOnce(reply string) userReaderFunc {
	answered := false
	return func(_ context.Context, _ string) (string, error) {
		if answered {
			return "", pkgerrors.NewUnexpected("auth-service unreachable")
		}
		answered = true
		return "", natsinf.NewMalformedUsernameError("malformed reply", reply)
	}
}

func TestCDCConsumer_ProjectRole_Upsert_Inactive_MalformedReply_SurvivesLaterFailures(t *testing.T) {
	t.Run("a later lookup failure still revokes", func(t *testing.T) {
		kc := &model.KeyContact{UID: sfid("kc-at"), MembershipUID: testMembershipUID, Email: oldEmail, Status: constants.RoleStatusInactive}
		pub := &subjectCapturingPublisher{}
		consumer := newProjectRoleCDCConsumer(kc, pub,
			svc.WithCDCUserReader(replyOnce(atSignReply)),
			svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
			svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{}),
		)
		replay := &fakeReplayStore{}

		require.NoError(t, consumer.Run(context.Background(), "/data/ProjectRoleChangeEvent", replay))

		assert.Equal(t, []string{atSignReply}, removedUsernames(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages}))
		assert.NotEmpty(t, replay.savedAll, "a settled revoke must not hold the replay cursor")
	})

	t.Run("a failed sibling prefetch holds the cursor", func(t *testing.T) {
		kc := &model.KeyContact{UID: sfid("kc-at"), MembershipUID: testMembershipUID, Email: oldEmail, Status: constants.RoleStatusInactive}
		pub := &subjectCapturingPublisher{}
		consumer := newProjectRoleCDCConsumer(kc, pub,
			svc.WithCDCUserReader(replyReader(map[string]string{oldEmail: atSignReply})),
			svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
			svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{
				Err: pkgerrors.NewUnexpected("salesforce unavailable"),
			}),
		)
		replay := &fakeReplayStore{}

		requireAuthorizationRetry(t, consumer, "/data/ProjectRoleChangeEvent", replay)

		assert.Empty(t, removedUsernames(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages}),
			"nothing is revoked while siblings are unknown")
	})
}

func TestCDCConsumer_Asset_Undelete_Inactive_MalformedReply_RevokesFromFirstLookup(t *testing.T) {
	membershipUID := sfid("pm-inactive-malformed")
	pub := &subjectCapturingPublisher{}
	replay := &fakeReplayStore{}
	consumer := newTestCDCConsumer(
		&fakeCDCSubscriber{events: []model.CDCEvent{{
			Entity: "Asset", ChangeType: model.CDCChangeUndelete,
			RecordIDs: []string{membershipUID}, ReplayID: []byte("inactive-malformed"),
		}}},
		&fakeB2BOrgReader{}, &mock.MockCacheInvalidator{}, pub, "",
		svc.WithCDCMembershipBatchReader(&mock.MockMembershipBatchReader{
			Memberships: []*model.ProjectMembership{restoredMembership(membershipUID)},
		}),
		svc.WithCDCUserReader(replyOnce(atSignReply)),
		svc.WithCDCKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
		svc.WithCDCKeyContactsByMembershipReader(&mock.MockKeyContactsByMembershipReader{Contacts: []*model.KeyContact{
			{UID: sfid("kc-at"), MembershipUID: membershipUID, Email: oldEmail, Status: constants.RoleStatusInactive},
		}}),
	)

	require.NoError(t, consumer.Run(context.Background(), "/data/AssetChangeEvent", replay))

	removes := removeMessages(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages})
	require.Len(t, removes, 1)
	assert.Equal(t, membershipUID, removes[0].UID)
	assert.Equal(t, atSignReply, removes[0].Username)
	assert.NotEmpty(t, replay.savedAll)
}

func TestBackfillRunner_KeyContact_Inactive_MalformedReply_RevokesFromFirstLookup(t *testing.T) {
	for _, mode := range []string{"full", "repair"} {
		t.Run(mode, func(t *testing.T) {
			kc := &model.KeyContact{UID: "001000000000006AAA", ProjectSlug: "my-project", MembershipUID: testMembershipUID,
				Email: oldEmail, Status: constants.RoleStatusInactive}
			resolver := mock.NewMockProjectResolver()
			resolver.SeedProject(model.ProjectInfo{UID: "resolved-uid", Slug: "my-project"})
			pub := &subjectCapturingPublisher{}
			runner := svc.NewRunner(&mock.MockBackfillIterator{KeyContacts: [][]*model.KeyContact{{kc}}},
				mock.NewMockB2BOrgReader(), mock.NewMockProjectMembershipReader(), &seededKCReaderForResolver{kc: kc}, nil, pub, nil, "", resolver,
				svc.WithUserReader(replyOnce(atSignReply)),
				svc.WithKeyContactGrantIndex(&mock.MockKeyContactGrantIndex{}),
				svc.WithRepairStore(&mock.MockCDCRepairStore{}),
				svc.WithQuotaGauge(&mock.MockSalesforceQuotaGauge{Current: 10, Limit: 100}),
				svc.WithB2BOrgEligibilityReader(mock.MockB2BOrgEligibilityReader{}))

			req := svc.BackfillRequest{RunID: "r", Type: "key_contact"}
			if mode == "full" {
				require.NoError(t, runner.Run(context.Background(), req))
			} else {
				runner.RunRepair(context.Background(), req, []port.RepairMarker{{Type: "key_contact", SFID: kc.UID, Revision: 2}})
			}

			assert.Equal(t, []string{atSignReply}, removedUsernames(t, &accessPayloadPublisher{accessMsgs: pub.accessMessages}))
			assert.Empty(t, kc.Username, "the malformed value must not reach the indexed document")
		})
	}
}

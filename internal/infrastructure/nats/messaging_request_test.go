// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"strings"
	"testing"

	pkgerrors "github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserReader_UsernameByEmail_TransportFailureIsUnexpected(t *testing.T) {
	const email = "private@example.com"
	reader := &userReader{client: &NATSClient{}}

	username, err := reader.UsernameByEmail(context.Background(), email)

	require.Error(t, err)
	assert.Empty(t, username)
	assert.False(t, pkgerrors.IsNotFound(err), "transport failure must not look like a definitive identity miss")
	var unexpected pkgerrors.Unexpected
	assert.ErrorAs(t, err, &unexpected)
	assert.NotContains(t, err.Error(), email, "lookup errors must not expose the raw email")
}

// TestParseUsernameByEmailResponse pins the fix for the bug this feature closes: a transport-level
// failure (no reply received at all) is handled in UsernameByEmail's own guard clause — mapped to
// Unexpected, not NotFound — before this parser ever runs. This parser only sees a reply that was
// actually received, so every case below is a genuine reply body; an empty/whitespace-only body is
// also treated as Unexpected rather than NotFound, since auth-service's documented miss shape is a
// JSON envelope and an absent body is inconclusive, not a confirmed miss.
func TestParseUsernameByEmailResponse(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		wantUsername string
		wantErr      func(t *testing.T, err error)
	}{
		{
			name:         "plain-text username is a resolved success",
			body:         "jdoe",
			wantUsername: "jdoe",
			wantErr:      func(t *testing.T, err error) { require.NoError(t, err) },
		},
		{
			name: "empty body is unexpected, not a confirmed miss",
			body: "",
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err),
					"email_to_username's documented miss shape is a JSON envelope; an absent body is inconclusive, not NotFound")
				assert.ErrorIs(t, err, ErrMalformedUsername)
			},
		},
		{
			name: "whitespace-only body is unexpected, not a confirmed miss",
			body: "   \n\t",
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err),
					"email_to_username's documented miss shape is a JSON envelope; a whitespace-only body is inconclusive, not NotFound")
				assert.ErrorIs(t, err, ErrMalformedUsername)
			},
		},
		{
			name: "search miss envelope is a definitive miss",
			body: `{"success":false,"error":"user not found"}`,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "not-found envelope must be NotFound, got %v", err)
			},
		},
		{
			name: "get-by-id miss envelope is a definitive miss",
			body: `{"success":false,"error":"The user does not exist."}`,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "auth0| get-by-id 404 must be NotFound, got %v", err)
			},
		},
		{
			name: "rate-limit envelope is unexpected (transient, not a miss)",
			body: `{"success":false,"error":"too_many_requests: Global limit has been reached"}`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "a rate-limit error must NOT be reported as a miss")
			},
		},
		{
			name: "non-miss error envelope is unexpected (not swallowed as a miss)",
			body: `{"success":false,"error":"internal server error"}`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "an auth-service failure must NOT be reported as a miss")
			},
		},
		{
			name: "malformed JSON success envelope is unexpected",
			body: `{"success":true}`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "an unparseable success envelope must NOT be reported as a miss")
				assert.NotContains(t, err.Error(), `{"success":true}`, "the error must not carry the raw reply")
			},
		},
		{
			name:    "username with a space is unexpected and malformed",
			body:    "john doe",
			wantErr: requireMalformedUsername("john doe"),
		},
		{
			name:    "username with an @ is unexpected and malformed",
			body:    "a@b.org",
			wantErr: requireMalformedUsername("a@b.org"),
		},
		{
			name:    "username with a leading space is unexpected and malformed",
			body:    " jdoe",
			wantErr: requireMalformedUsername("jdoe"),
		},
		{
			name:    "username with a trailing space is unexpected and malformed",
			body:    "jdoe ",
			wantErr: requireMalformedUsername("jdoe"),
		},
		{
			name:    "username with a trailing newline is unexpected and malformed",
			body:    "jdoe\n",
			wantErr: requireMalformedUsername("jdoe"),
		},
		{
			name: "padded miss envelope is still a definitive miss",
			body: " {\"success\":false,\"error\":\"user not found\"}\n",
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "padding around an envelope must not hide the miss, got %v", err)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			username, err := parseUsernameByEmailResponse("alice@example.com", []byte(tt.body))
			tt.wantErr(t, err)
			assert.Equal(t, tt.wantUsername, username)
		})
	}
}

// requireMalformedUsername asserts the reply was rejected as Unexpected (not a
// miss) matching ErrMalformedUsername, with neither the reply nor the raw
// email in the error text.
func requireMalformedUsername(reply string) func(t *testing.T, err error) {
	return func(t *testing.T, err error) {
		require.Error(t, err)
		assert.False(t, pkgerrors.IsNotFound(err), "a malformed reply is not a confirmed miss")
		var unexpected pkgerrors.Unexpected
		assert.ErrorAs(t, err, &unexpected)
		assert.ErrorIs(t, err, ErrMalformedUsername)
		assert.NotContains(t, err.Error(), reply, "the error must not carry the raw reply")
		assert.NotContains(t, err.Error(), "alice@example.com", "the error must not carry the raw email")
	}
}

// TestRevocableUsername covers which rejected replies still name a permission an
// earlier version could have written: OpenFGA accepts an '@' but never a space.
func TestRevocableUsername(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  string
	}{
		{"at sign", "a@b.org", "a@b.org"},
		{"padded", " jdoe\n", "jdoe"},
		{"inner space", "john doe", ""},
		{"inner tab", "john\tdoe", ""},
		{"empty", "", ""},
		{"blank", " \n", ""},
		{"well-formed", "jdoe", ""},
		{"miss envelope", `{"success":false,"error":"user not found"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseUsernameByEmailResponse("alice@example.com", []byte(tt.reply))
			assert.Equal(t, tt.want, RevocableUsername(err))
		})
	}
	assert.Empty(t, RevocableUsername(pkgerrors.NewUnexpected("auth-service unreachable")))
}

func TestIsWellFormedLFUsername(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"plain username", "jdoe", true},
		{"username with dot, dash and underscore", "j.doe-x_1", true},
		{"legacy name longer than 60 characters", strings.Repeat("a", 61), true},
		{"empty", "", false},
		{"inner space", "john doe", false},
		{"leading space", " jdoe", false},
		{"trailing newline", "jdoe\n", false},
		{"at sign", "a@b.org", false},
		{"inner tab", "john\tdoe", false},
		{"inner newline", "john\ndoe", false},
		{"inner carriage return", "john\rdoe", false},
		{"inner form feed", "john\fdoe", false},
		{"inner vertical tab is accepted by OpenFGA", "john\vdoe", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsWellFormedLFUsername(tt.in))
		})
	}
}

func TestParseUserMetadataResponse(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantPicture string
		wantErr     func(t *testing.T, err error)
	}{
		{
			name:        "success with picture",
			body:        `{"success":true,"data":{"picture":"https://example.com/a.png","name":"Alice"}}`,
			wantPicture: "https://example.com/a.png",
			wantErr:     func(t *testing.T, err error) { require.NoError(t, err) },
		},
		{
			name:        "success with no picture field",
			body:        `{"success":true,"data":{"name":"Alice"}}`,
			wantPicture: "",
			wantErr:     func(t *testing.T, err error) { require.NoError(t, err) },
		},
		{
			name: "success true but data absent is a miss",
			body: `{"success":true}`,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "absent data must be NotFound, got %v", err)
			},
		},
		{
			name: "search miss envelope is a miss",
			body: `{"success":false,"error":"user not found"}`,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "not-found envelope must be NotFound, got %v", err)
			},
		},
		{
			name: "get-by-id miss envelope is a miss",
			body: `{"success":false,"error":"The user does not exist."}`,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "auth0| get-by-id 404 must be NotFound, got %v", err)
			},
		},
		{
			name: "rate-limit envelope is unexpected (transient, not a miss)",
			body: `{"success":false,"error":"too_many_requests: Global limit has been reached"}`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "a rate-limit error must NOT be reported as a miss")
			},
		},
		{
			name: "non-miss error envelope is unexpected (not swallowed as a miss)",
			body: `{"success":false,"error":"internal server error"}`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "an auth-service failure must NOT be reported as a miss")
			},
		},
		{
			name: "empty body is a miss",
			body: ``,
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "an absent body must be NotFound, got %v", err)
			},
		},
		{
			name: "whitespace-only body is a miss",
			body: "   \n\t",
			wantErr: func(t *testing.T, err error) {
				assert.True(t, pkgerrors.IsNotFound(err), "a whitespace-only body must be NotFound, got %v", err)
			},
		},
		{
			name: "malformed JSON is unexpected",
			body: `not json`,
			wantErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.False(t, pkgerrors.IsNotFound(err), "malformed JSON must NOT be reported as a miss")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta, err := parseUserMetadataResponse("alice", []byte(tt.body))
			tt.wantErr(t, err)
			assert.Equal(t, tt.wantPicture, meta.Picture)
		})
	}
}

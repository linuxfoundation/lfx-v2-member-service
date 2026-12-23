// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/auth"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-member-service/pkg/redaction"
)

// userReader provides NATS RPC-based implementation of port.UserReader.
type userReader struct {
	client *NATSClient
}

// NewUserReader creates a new UserReader that resolves user information via
// NATS RPC calls to auth-service.
func NewUserReader(client *NATSClient) port.UserReader {
	return &userReader{client: client}
}

// UsernameByEmail resolves the registered LFID username for the given primary email address.
// The auth service replies with a plain-text username on success, or a JSON error envelope on miss.
// Returns NotFound only for a definitive "no registered account" reply; a transport-level failure
// (no reply received at all) returns Unexpected — callers must be able to tell an auth-service
// outage apart from a genuine miss.
func (u *userReader) UsernameByEmail(ctx context.Context, email string) (string, error) {
	msg, err := requestWithSpan(ctx, u.client.Conn(), constants.AuthEmailToUsernameLookupSubject, []byte(email))
	if err != nil {
		return "", usernameLookupRequestError(email, err)
	}
	return parseUsernameByEmailResponse(email, msg.Data)
}

// ErrMalformedUsername marks an email_to_username reply that is not a well-formed LF username
// (#1033). It is carried by an Unexpected, never a NotFound: the reply is not a confirmed miss, so
// callers must neither grant access from it nor revoke a recorded grant because of it.
var ErrMalformedUsername = stderrors.New("email_to_username reply is not a well-formed LF username")

// openFGAWhitespace is the set OpenFGA rejects inside a user id (`\s` in Go RE2). It is narrower
// than unicode.IsSpace: OpenFGA accepts a vertical tab and Unicode spaces.
const openFGAWhitespace = " \t\r\n\f"

// IsWellFormedLFUsername reports whether s can be used as an LF username: non-empty, already
// trimmed, and free of OpenFGA whitespace and '@'. lfx-v1-sync-helper rejects a space and an '@'
// when it syncs usernames (mergedUserRowToV1User in cmd/lfx-v1-sync-helper/lfx_v1_client.go).
// OpenFGA rejects a user id with whitespace, so that grant can never be written. It accepts an '@',
// but such a value is usually an email address stored where a username belongs.
func IsWellFormedLFUsername(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && !strings.ContainsAny(s, openFGAWhitespace+"@")
}

// malformedUsernameError is an Unexpected that also matches ErrMalformedUsername under errors.Is.
// The pkg/errors types do not unwrap their cause, so the sentinel is exposed here instead.
// revocable is the value RevocableUsername returns; the error text never carries it.
type malformedUsernameError struct {
	errors.Unexpected
	revocable string
}

// NewMalformedUsernameError builds the error for an email_to_username reply that is not a
// well-formed LF username. message must not contain the reply.
func NewMalformedUsernameError(message, reply string) error {
	return malformedUsernameError{Unexpected: errors.NewUnexpected(message), revocable: RevocableValue(reply)}
}

// RevocableValue returns the user id a grant could have been written with for value before
// IsWellFormedLFUsername was enforced: the trimmed value, or "" when it still holds whitespace,
// because OpenFGA never accepted those. The result is only for removing or keeping an existing
// permission, never for granting a new one.
func RevocableValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if strings.ContainsAny(trimmed, openFGAWhitespace) {
		return ""
	}
	return trimmed
}

// RevocableUsername returns the RevocableValue of the reply behind err, or "" when err is not a
// malformed-username error.
func RevocableUsername(err error) string {
	var malformed malformedUsernameError
	if !stderrors.As(err, &malformed) {
		return ""
	}
	return malformed.revocable
}

func (e malformedUsernameError) Unwrap() []error {
	return []error{e.Unexpected, ErrMalformedUsername}
}

// parseUsernameByEmailResponse parses the auth-service email_to_username reply body. Mirrors
// parseUserMetadataResponse below: a genuine "no such user" miss envelope (see isUserMissError) →
// NotFound; a non-miss error envelope or malformed/unparseable JSON → Unexpected. A plain-text body
// is the username only when IsWellFormedLFUsername accepts it exactly as sent; any other body,
// including an empty or padded one, is Unexpected matching ErrMalformedUsername (auth-service's
// documented miss shape is always a JSON envelope, so an empty body is not a confirmed miss).
// No error built here carries the reply itself, only the redacted email.
func parseUsernameByEmailResponse(email string, data []byte) (string, error) {
	body := strings.TrimSpace(string(data))
	if body == "" {
		return "", NewMalformedUsernameError(
			fmt.Sprintf("empty email_to_username reply for email: %s", redaction.RedactEmail(email)), "")
	}

	// Auth-service error responses are JSON objects; success replies are plain-text usernames.
	if body[0] == '{' {
		var errorMessage ErrorMessageNATSResponse
		if err := errorMessage.CheckError(body); err != nil {
			return "", err
		}
		return "", errors.NewUnexpected(fmt.Sprintf("unexpected email_to_username success envelope for email: %s", redaction.RedactEmail(email)))
	}

	username := string(data)
	if !IsWellFormedLFUsername(username) {
		return "", NewMalformedUsernameError(
			fmt.Sprintf("email_to_username reply for email %s is not a well-formed LF username", redaction.RedactEmail(email)), username)
	}
	return username, nil
}

func usernameLookupRequestError(email string, err error) error {
	return errors.NewUnexpected(
		fmt.Sprintf("username lookup failed for email: %s", redaction.RedactEmail(email)),
		err,
	)
}

// UserMetadataByPrincipal resolves profile metadata via auth-service; an unsuccessful/absent body is a miss.
//
// A bare LFID username is mapped to its deterministic "auth0|" sub before the request so auth-service
// resolves it with a get-by-id rather than a rate-limited Auth0 user search (the search path saturates
// the shared tenant during bulk avatar enrichment); already-qualified principals pass through unchanged.
func (u *userReader) UserMetadataByPrincipal(ctx context.Context, principal string) (port.UserMetadata, error) {
	lookupKey := auth.AuthSubLookupKey(principal)
	msg, err := u.client.Conn().RequestWithContext(ctx, constants.AuthUserMetadataReadSubject, []byte(lookupKey))
	if err != nil {
		// Transport failure (no-responders/timeout) is unexpected, not a genuine miss — callers must be
		// able to tell an auth-service outage apart from "this user has no metadata".
		return port.UserMetadata{}, errors.NewUnexpected(fmt.Sprintf("user metadata lookup failed for principal: %s", redaction.Redact(principal)), err)
	}
	return parseUserMetadataResponse(principal, msg.Data)
}

// parseUserMetadataResponse parses the auth-service user_metadata reply body. Mirrors
// ErrorMessageNATSResponse.CheckError: malformed JSON or a non-miss error envelope → Unexpected
// (a real auth-service failure callers must tell apart from a miss); an absent body or a genuine
// "no such user" miss (see isUserMissError) → NotFound; success+data → the denormalized subset.
func parseUserMetadataResponse(principal string, data []byte) (port.UserMetadata, error) {
	if strings.TrimSpace(string(data)) == "" {
		return port.UserMetadata{}, errors.NewNotFound(fmt.Sprintf("user metadata not found for principal: %s", redaction.Redact(principal)))
	}

	var response UserMetadataNATSResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return port.UserMetadata{}, errors.NewUnexpected("failed to parse user_metadata response", err)
	}
	if !response.Success || response.Data == nil {
		if response.Error != "" && !isUserMissError(response.Error) {
			return port.UserMetadata{}, errors.NewUnexpected(fmt.Sprintf("user metadata lookup failed for principal %s: %s", redaction.Redact(principal), response.Error))
		}
		return port.UserMetadata{}, errors.NewNotFound(fmt.Sprintf("user metadata not found for principal: %s", redaction.Redact(principal)))
	}

	meta := port.UserMetadata{}
	if response.Data.Picture != nil {
		meta.Picture = *response.Data.Picture
	}
	return meta, nil
}

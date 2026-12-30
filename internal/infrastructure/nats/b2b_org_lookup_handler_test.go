// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/linuxfoundation/lfx-v2-member-service/internal/domain/model"
	errs "github.com/linuxfoundation/lfx-v2-member-service/pkg/errors"
)

type stubB2BOrgReader struct {
	org *model.B2BOrg
	err error

	websiteOrg   *model.B2BOrg
	websiteFound bool
	websiteErr   error
}

func (s stubB2BOrgReader) GetB2BOrg(_ context.Context, _ string) (*model.B2BOrg, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.org, nil
}

func (s stubB2BOrgReader) FetchChildUIDsByParentUID(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s stubB2BOrgReader) FetchChildUIDsByParentUIDs(_ context.Context, _ []string) (map[string][]string, error) {
	return nil, nil
}

func (s stubB2BOrgReader) FindByNameOrWebsite(_ context.Context, _, _ string) (*model.B2BOrg, bool, error) {
	if s.websiteErr != nil {
		return nil, false, s.websiteErr
	}
	return s.websiteOrg, s.websiteFound, nil
}

func TestProcessB2BOrgLookupRequest_found(t *testing.T) {
	reader := stubB2BOrgReader{org: &model.B2BOrg{UID: "0014100000Te2ovAAB"}}
	got := processB2BOrgLookupRequest(context.Background(), []byte(`{"id":"0014100000Te2ovAAB"}`), reader)

	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var resp struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error != "" {
		t.Fatalf("unexpected error: %s", resp.Error)
	}
	if resp.ID != "0014100000Te2ovAAB" {
		t.Fatalf("id = %q", resp.ID)
	}
}

func TestProcessB2BOrgLookupRequest_notFound(t *testing.T) {
	reader := stubB2BOrgReader{err: errs.NewNotFound("b2b org not found")}
	got := processB2BOrgLookupRequest(context.Background(), []byte(`{"id":"001000000000000AAA"}`), reader)

	data, _ := json.Marshal(got)
	var resp struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &resp)
	if resp.Error != "b2b org not found" {
		t.Fatalf("error = %q, want %q", resp.Error, "b2b org not found")
	}
}

func TestProcessB2BOrgLookupRequest_nonSFIDReturnsNotFound(t *testing.T) {
	// Non-SFIDs (e.g. CDP UUIDs) must short-circuit to not-found without calling the reader.
	reader := stubB2BOrgReader{err: errs.NewValidation("invalid b2b_org UID")}
	for _, id := range []string{
		"51fde723-67df-4e0e-91c6-936d01d59559",
		"not-a-sfid",
	} {
		t.Run(id, func(t *testing.T) {
			body, err := json.Marshal(b2bOrgLookupRequest{ID: id})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := processB2BOrgLookupRequest(context.Background(), body, reader)
			data, _ := json.Marshal(got)
			var resp struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(data, &resp)
			if resp.Error != "b2b org not found" {
				t.Fatalf("error = %q, want %q", resp.Error, "b2b org not found")
			}
		})
	}
}

func TestProcessB2BOrgLookupRequest_missingID(t *testing.T) {
	reader := stubB2BOrgReader{}
	got := processB2BOrgLookupRequest(context.Background(), []byte(`{"id":""}`), reader)

	data, _ := json.Marshal(got)
	var resp struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &resp)
	if resp.Error != "id is required" {
		t.Fatalf("error = %q", resp.Error)
	}
}

func TestProcessB2BOrgLookupRequest_logoURL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader stubB2BOrgReader
		want   string
	}{
		{"with logo", stubB2BOrgReader{org: &model.B2BOrg{UID: "0014100000Te2ovAAB", LogoURL: " https://cdn.example/b2b_org_logos/0014100000Te2ovAAB?v=1 "}}, "https://cdn.example/b2b_org_logos/0014100000Te2ovAAB?v=1"},
		{"without logo", stubB2BOrgReader{org: &model.B2BOrg{UID: "0014100000Te2ovAAB"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(processB2BOrgLookupRequest(context.Background(), []byte(`{"id":"0014100000Te2ovAAB"}`), tc.reader))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var resp map[string]any
			if err := json.Unmarshal(data, &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got, present := resp["logo_url"]
			if tc.want == "" {
				if present {
					t.Fatalf("logo_url = %v, want it omitted", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("logo_url = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestProcessB2BOrgLookupRequest_domains(t *testing.T) {
	for _, tc := range []struct {
		name string
		org  model.B2BOrg
		want string
	}{
		{"with domains", model.B2BOrg{UID: "0014100000Te2ovAAB", PrimaryDomain: "WWW.Example.com", DomainAliases: []string{"Example.org", "www.example.org"}},
			`{"id":"0014100000Te2ovAAB","primary_domain":"example.com","domain_aliases":["example.org"]}`},
		{"without domains", model.B2BOrg{UID: "0014100000Te2ovAAB"}, `{"id":"0014100000Te2ovAAB"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := processB2BOrgLookupRequest(context.Background(), []byte(`{"id":"0014100000Te2ovAAB"}`), stubB2BOrgReader{org: &tc.org})
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(data) != tc.want {
				t.Fatalf("reply = %s, want %s", data, tc.want)
			}
		})
	}
}

func TestProcessB2BOrgLookupRequest_name(t *testing.T) {
	for _, tc := range []struct {
		name string
		org  model.B2BOrg
		want string
	}{
		{"with name", model.B2BOrg{UID: "0014100000Te2ovAAB", Name: " Example Corp "},
			`{"id":"0014100000Te2ovAAB","name":"Example Corp"}`},
		{"without name", model.B2BOrg{UID: "0014100000Te2ovAAB"}, `{"id":"0014100000Te2ovAAB"}`},
		{"blank name", model.B2BOrg{UID: "0014100000Te2ovAAB", Name: "  "}, `{"id":"0014100000Te2ovAAB"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := processB2BOrgLookupRequest(context.Background(), []byte(`{"id":"0014100000Te2ovAAB"}`), stubB2BOrgReader{org: &tc.org})
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(data) != tc.want {
				t.Fatalf("reply = %s, want %s", data, tc.want)
			}
		})
	}
}

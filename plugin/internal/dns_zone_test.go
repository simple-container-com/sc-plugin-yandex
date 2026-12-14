// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api/logger"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// fakeDNSZoneClient answers listZones from a script and records every call, so
// idempotency and retry behaviour are tested without a network.
type fakeDNSZoneClient struct {
	listResults []listResult
	createErr   error
	calls       []string
	created     []dnsZoneSpec
}

type listResult struct {
	zones []dnsZone
	err   error
}

func (f *fakeDNSZoneClient) listZones(_ context.Context, folderID string) ([]dnsZone, error) {
	f.calls = append(f.calls, "list:"+folderID)
	if len(f.listResults) == 0 {
		return nil, errors.New("no scripted list result")
	}
	result := f.listResults[0]
	f.listResults = f.listResults[1:]
	return result.zones, result.err
}

func (f *fakeDNSZoneClient) createZone(_ context.Context, spec dnsZoneSpec) error {
	f.calls = append(f.calls, "create:"+spec.Name)
	f.created = append(f.created, spec)
	return f.createErr
}

func testZoneConfig() *yandex.RegistrarConfig {
	cfg := &yandex.RegistrarConfig{ZoneName: "bunkerhatch.ru", Provision: true}
	cfg.FolderID = "b1gfolder"
	return cfg
}

func publicZone(id, name, zone string) dnsZone {
	return dnsZone{ID: id, FolderID: "b1gfolder", Name: name, Zone: zone, PublicVisibility: &struct{}{}}
}

func TestEnsurePublicZone_ReusesExistingZone(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeDNSZoneClient{listResults: []listResult{
		{zones: []dnsZone{publicZone("dns1", "bunkerhatch-ru", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{"list:b1gfolder"}), "an existing zone must not be written to")
}

func TestEnsurePublicZone_CreatesThenWaitsUntilListed(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeDNSZoneClient{listResults: []listResult{
		{zones: []dnsZone{publicZone("dns0", "other-ru", "other.ru.")}},
		{zones: []dnsZone{publicZone("dns0", "other-ru", "other.ru."), publicZone("dns1", "bunkerhatch-ru", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{"list:b1gfolder", "create:bunkerhatch-ru", "list:b1gfolder"}))
	Expect(client.created).To(HaveLen(1))
	spec := client.created[0]
	Expect(spec.FolderID).To(Equal("b1gfolder"))
	Expect(spec.Zone).To(Equal("bunkerhatch.ru."), "YC takes the zone absolute, with a trailing dot")
	Expect(spec.DeletionProtection).To(BeTrue())
}

func TestEnsurePublicZone_CreatesOnlyOnceWhileWaiting(t *testing.T) {
	RegisterTestingT(t)

	// The operation is accepted but the zone takes two lists to appear; a second
	// create would fail with "already exists" once the first one lands.
	client := &fakeDNSZoneClient{listResults: []listResult{
		{},
		{},
		{zones: []dnsZone{publicZone("dns1", "bunkerhatch-ru", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{"list:b1gfolder", "create:bunkerhatch-ru", "list:b1gfolder", "list:b1gfolder"}))
}

func TestEnsurePublicZone_HonoursZoneResourceName(t *testing.T) {
	RegisterTestingT(t)

	cfg := testZoneConfig()
	cfg.ZoneResourceName = "bunkerhatch"
	client := &fakeDNSZoneClient{listResults: []listResult{
		{},
		{zones: []dnsZone{publicZone("dns1", "bunkerhatch", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), cfg, logger.New(), client)).To(Succeed())
	Expect(client.created[0].Name).To(Equal("bunkerhatch"))
}

func TestEnsurePublicZone_RefusesSecondZoneForSameDomain(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeDNSZoneClient{listResults: []listResult{
		{zones: []dnsZone{publicZone("dns9", "bunker", "BunkerHatch.ru.")}},
	}}
	err := ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)
	Expect(err).To(MatchError(And(
		ContainSubstring(`already has public zone "bunker" (dns9)`),
		ContainSubstring("zoneResourceName: bunker"),
	)))
	Expect(client.calls).To(Equal([]string{"list:b1gfolder"}))
}

func TestEnsurePublicZone_PrivateZoneIsNotAMatch(t *testing.T) {
	RegisterTestingT(t)

	private := dnsZone{ID: "dnsp", Name: "internal", Zone: "bunkerhatch.ru."}
	client := &fakeDNSZoneClient{listResults: []listResult{
		{zones: []dnsZone{private}},
		{zones: []dnsZone{private, publicZone("dns1", "bunkerhatch-ru", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(ContainElement("create:bunkerhatch-ru"))
}

func TestEnsurePublicZone_RefusesNameTakenByAnotherZone(t *testing.T) {
	RegisterTestingT(t)

	for name, existing := range map[string]dnsZone{
		"another domain": publicZone("dns2", "bunkerhatch-ru", "bunkerhatch.com."),
		"private":        {ID: "dns3", Name: "bunkerhatch-ru", Zone: "bunkerhatch.ru."},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			client := &fakeDNSZoneClient{listResults: []listResult{{zones: []dnsZone{existing}}}}
			err := ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)
			Expect(err).To(MatchError(ContainSubstring(`zone resource "bunkerhatch-ru"`)))
			Expect(client.calls).To(HaveLen(1))
		})
	}
}

func TestEnsurePublicZone_RetriesThenGivesUp(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeDNSZoneClient{}
	for i := 0; i < dnsZoneAttempts; i++ {
		client.listResults = append(client.listResults, listResult{err: errors.New("HTTP 403")})
	}
	start := time.Now()
	err := ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)
	Expect(err).To(MatchError(And(
		ContainSubstring("after 6 attempts"),
		ContainSubstring("dns.editor"),
	)))
	Expect(client.calls).To(HaveLen(dnsZoneAttempts))
	Expect(time.Since(start)).To(BeNumerically(">=", time.Duration(dnsZoneAttempts-1)*dnsZoneRetryDelay))
}

func TestEnsurePublicZone_RecoversAfterIAMPropagation(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeDNSZoneClient{listResults: []listResult{
		{err: errors.New("HTTP 403")},
		{},
		{zones: []dnsZone{publicZone("dns1", "bunkerhatch-ru", "bunkerhatch.ru.")}},
	}}
	Expect(ensurePublicZone(context.Background(), testZoneConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{"list:b1gfolder", "list:b1gfolder", "create:bunkerhatch-ru", "list:b1gfolder"}))
}

func TestEnsurePublicZone_ContextCancelledWhileWaiting(t *testing.T) {
	RegisterTestingT(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &fakeDNSZoneClient{listResults: []listResult{{err: errors.New("HTTP 403")}}}
	err := ensurePublicZone(ctx, testZoneConfig(), logger.New(), client)
	Expect(err).To(MatchError(ContainSubstring("giving up on yandex DNS zone")))
	Expect(client.calls).To(HaveLen(1), "a cancelled context must not burn the remaining retries")
}

// TestRestDNSZoneClient_ListsAndCreates drives the real HTTP client against a stub
// of the DNS API: paging, the bearer header, and the create body on the wire.
func TestRestDNSZoneClient_ListsAndCreates(t *testing.T) {
	RegisterTestingT(t)

	var created map[string]any
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Expect(r.Header.Get("Authorization")).To(Equal("Bearer iam-token"))
		switch r.Method + " " + r.URL.Path {
		case "GET /dns/v1/zones":
			Expect(r.URL.Query().Get("folderId")).To(Equal("b1gfolder"))
			pages = append(pages, r.URL.Query().Get("pageToken"))
			if r.URL.Query().Get("pageToken") == "" {
				respondJSON(http.StatusOK, map[string]any{
					"dnsZones":      []any{map[string]any{"id": "dns0", "name": "other-ru", "zone": "other.ru.", "publicVisibility": map[string]any{}}},
					"nextPageToken": "p2",
				})(w, r)
				return
			}
			respondJSON(http.StatusOK, map[string]any{
				"dnsZones": []any{map[string]any{"id": "dnsp", "name": "internal", "zone": "bunkerhatch.ru.", "privateVisibility": map[string]any{}}},
			})(w, r)
		case "POST /dns/v1/zones":
			body, _ := io.ReadAll(r.Body)
			Expect(json.Unmarshal(body, &created)).To(Succeed())
			respondJSON(http.StatusOK, map[string]any{"id": "op1", "done": false})(w, r)
		default:
			http.Error(w, "not routed", http.StatusTeapot)
		}
	}))
	defer srv.Close()
	prev := dnsBaseURL
	dnsBaseURL = srv.URL
	defer func() { dnsBaseURL = prev }()

	client := &restDNSZoneClient{httpClient: srv.Client(), iamToken: "iam-token"}
	zones, err := client.listZones(context.Background(), "b1gfolder")
	Expect(err).ToNot(HaveOccurred())
	Expect(pages).To(Equal([]string{"", "p2"}))
	Expect(zones).To(HaveLen(2))
	Expect(zones[0].public()).To(BeTrue())
	Expect(zones[1].public()).To(BeFalse(), "privateVisibility must not read as public")

	Expect(client.createZone(context.Background(), dnsZoneSpec{
		FolderID: "b1gfolder", Name: "bunkerhatch-ru", Zone: "bunkerhatch.ru.", DeletionProtection: true,
	})).To(Succeed())
	Expect(created).To(HaveKeyWithValue("zone", "bunkerhatch.ru."))
	Expect(created).To(HaveKeyWithValue("deletionProtection", true))
	Expect(created).To(HaveKeyWithValue("publicVisibility", map[string]any{}))
	Expect(created).ToNot(HaveKey("privateVisibility"))
}

func TestRestDNSZoneClient_SurfacesErrors(t *testing.T) {
	RegisterTestingT(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.Error(w, `{"code":7,"message":"Permission denied"}`, http.StatusForbidden)
			return
		}
		respondJSON(http.StatusOK, map[string]any{
			"id": "op1", "done": true, "error": map[string]any{"code": 6, "message": "zone already exists"},
		})(w, r)
	}))
	defer srv.Close()
	prev := dnsBaseURL
	dnsBaseURL = srv.URL
	defer func() { dnsBaseURL = prev }()

	client := &restDNSZoneClient{httpClient: srv.Client(), iamToken: "iam-token"}
	_, err := client.listZones(context.Background(), "b1gfolder")
	Expect(err).To(MatchError(And(ContainSubstring("HTTP 403"), ContainSubstring("Permission denied"))))
	Expect(client.createZone(context.Background(), dnsZoneSpec{Name: "bunkerhatch-ru"})).
		To(MatchError(ContainSubstring("zone already exists")))
}

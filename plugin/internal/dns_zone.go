// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api/logger"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// This file creates the public DNS zone a `yc-dns` registrar with `provision: true`
// writes into.
//
// It is a direct REST client, not a Pulumi resource, for the same reason the state
// bucket is one (state_bucket.go): the registrar has to LOOK the zone up while the
// stack is still being planned — a preview resolves the zone id every recordset is
// written against — so the zone has to exist before the program that would declare
// it runs. Declaring it as a resource would make every first preview fail on the
// lookup, and would put an authoritative zone for a real domain in a stack's state,
// one `sc destroy` away from deletion.
//
// So the zone is a pre-flight, like the state bucket: created once if missing,
// never updated, never deleted, and created with deletion protection on. It needs
// `dns.editor` on the folder, granted out of band; IAM propagation is absorbed by
// the retry loop.

const defaultDNSBaseURL = "https://dns.api.cloud.yandex.net"

// dnsBaseURL is overridable in tests so the REST client can run against an
// httptest server. Production paths leave it empty and get defaultDNSBaseURL.
var dnsBaseURL = ""

func effectiveDNSBaseURL() string {
	if dnsBaseURL != "" {
		return dnsBaseURL
	}
	return defaultDNSBaseURL
}

// dnsZoneTimeout bounds one HTTP round trip; the whole attempt is bounded by the
// retry budget.
const dnsZoneTimeout = 30 * time.Second

// dnsZoneAttempts and dnsZoneRetryDelay mirror the state bucket's budget: enough to
// ride out a role granted seconds before `sc provision`, and to wait for the create
// operation to make the zone listable.
const (
	dnsZoneAttempts    = 6
	dnsZoneRetryDelay  = 5 * time.Second
	dnsZoneIAMRoleHint = "the service account needs `dns.editor` on the folder; " +
		"if you granted it just now this is likely IAM propagation, which is why the attempt is retried"
)

// dnsZone is the sliver of a YC DnsZone this file reads.
type dnsZone struct {
	ID       string `json:"id"`
	FolderID string `json:"folderId"`
	Name     string `json:"name"`
	Zone     string `json:"zone"`
	// PublicVisibility is present (as an empty object) on a public zone and absent on
	// a private one. A private zone serving the same name answers only inside a VPC,
	// so it is never a substitute for the public one.
	PublicVisibility *struct{} `json:"publicVisibility,omitempty"`
}

func (z dnsZone) public() bool {
	return z.PublicVisibility != nil
}

// dnsZoneSpec is the body of the create call.
type dnsZoneSpec struct {
	FolderID           string            `json:"folderId"`
	Name               string            `json:"name"`
	Description        string            `json:"description,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
	Zone               string            `json:"zone"`
	PublicVisibility   struct{}          `json:"publicVisibility"`
	DeletionProtection bool              `json:"deletionProtection"`
}

// dnsZoneClient is the narrow seam tests replace.
type dnsZoneClient interface {
	listZones(ctx context.Context, folderID string) ([]dnsZone, error)
	createZone(ctx context.Context, spec dnsZoneSpec) error
}

// ensurePublicZone makes the public zone named in cfg exist in cfg.FolderID,
// idempotently.
//
// Outcomes, in the order they are decided:
//   - a zone with the effective resource name exists and publicly serves ZoneName:
//     reused, no writes.
//   - a zone with that resource name exists but serves another domain, or is
//     private: error. Creating would need the same resource name.
//   - a public zone serving ZoneName exists under ANOTHER resource name: error that
//     names it. A second public zone for one domain is the failure the lookup-only
//     default exists to prevent; the operator points zoneResourceName at it instead.
//   - none of the above: create, then re-list until the zone shows up.
//   - list or create failing (403 before IAM propagates, 5xx, network): retry, then
//     surface the last error.
func ensurePublicZone(ctx context.Context, cfg *yandex.RegistrarConfig, log logger.Logger, client dnsZoneClient) error {
	name := cfg.EffectiveZoneResourceName()
	want := fqdn(strings.ToLower(strings.TrimSuffix(cfg.ZoneName, ".")))
	created := false
	for attempt := 1; ; attempt++ {
		zones, err := client.listZones(ctx, cfg.FolderID)
		if err == nil {
			if zone, ok := zoneByName(zones, name); ok {
				if !strings.EqualFold(fqdn(zone.Zone), want) || !zone.public() {
					return errors.Errorf("yandex DNS zone resource %q (%s) in folder %q already exists but %s, not the public zone %q; "+
						"set zoneResourceName to provision under another resource name",
						name, zone.ID, cfg.FolderID, describeZone(zone), want)
				}
				if created {
					log.Info(ctx, "created public yandex DNS zone %q (%s) for %q with deletion protection", name, zone.ID, want)
				} else {
					log.Info(ctx, "public yandex DNS zone %q (%s) for %q already exists, reusing it", name, zone.ID, want)
				}
				return nil
			}
			if other, ok := publicZoneServing(zones, want); ok {
				return errors.Errorf("folder %q already has public zone %q (%s) serving %q; "+
					"set zoneResourceName: %s (or zoneId: %s) and drop provision instead of creating a second one",
					cfg.FolderID, other.Name, other.ID, want, other.Name, other.ID)
			}
			if !created {
				log.Info(ctx, "creating public yandex DNS zone %q for %q in folder %q", name, want, cfg.FolderID)
				err = client.createZone(ctx, dnsZoneSpec{
					FolderID:           cfg.FolderID,
					Name:               name,
					Description:        "Created by Simple Container (yc-dns registrar, provision: true)",
					Labels:             map[string]string{"managed-by": "simple-container"},
					Zone:               want,
					DeletionProtection: true,
				})
				if err == nil {
					// The create is a long-running operation: the zone becomes listable
					// shortly after. The next pass through the loop finds it.
					created = true
				}
			}
			if err == nil {
				err = errors.Errorf("zone %q is not listed yet", name)
			}
		}

		if attempt >= dnsZoneAttempts {
			return errors.Wrapf(err, "could not ensure public yandex DNS zone %q for %q after %d attempts; %s",
				name, want, attempt, dnsZoneIAMRoleHint)
		}
		log.Info(ctx, "yandex DNS zone %q not ready yet (attempt %d/%d): %v; retrying in %s", name, attempt, dnsZoneAttempts, err, dnsZoneRetryDelay)
		select {
		case <-ctx.Done():
			return errors.Wrapf(ctx.Err(), "giving up on yandex DNS zone %q", name)
		case <-time.After(dnsZoneRetryDelay):
		}
	}
}

func zoneByName(zones []dnsZone, name string) (dnsZone, bool) {
	for _, z := range zones {
		if z.Name == name {
			return z, true
		}
	}
	return dnsZone{}, false
}

func publicZoneServing(zones []dnsZone, zone string) (dnsZone, bool) {
	for _, z := range zones {
		if z.public() && strings.EqualFold(fqdn(z.Zone), zone) {
			return z, true
		}
	}
	return dnsZone{}, false
}

func describeZone(z dnsZone) string {
	if !z.public() {
		return "is private"
	}
	return "serves " + fqdn(z.Zone)
}

// dnsZoneLock serialises zone provisioning within one plugin process: a parent stack
// can initialise the same registrar for several environments at once, and two
// concurrent creates would leave the loser with an "already exists" error.
var dnsZoneLock sync.Mutex

// EnsurePublicZone is what the registrar calls when its config carries
// `provision: true`. The client authenticates as cfg's service account key; tests
// substitute it through ensurePublicZoneWith.
func EnsurePublicZone(ctx context.Context, cfg *yandex.RegistrarConfig, log logger.Logger) error {
	return ensurePublicZoneWith(ctx, cfg, log, &restDNSZoneClient{
		keyJSON:    cfg.ServiceAccountKey,
		httpClient: &http.Client{Timeout: dnsZoneTimeout},
	})
}

func ensurePublicZoneWith(ctx context.Context, cfg *yandex.RegistrarConfig, log logger.Logger, client dnsZoneClient) error {
	dnsZoneLock.Lock()
	defer dnsZoneLock.Unlock()
	return ensurePublicZone(ctx, cfg, log, client)
}

// --- YC DNS REST API ---

// restDNSZoneClient calls dns.api.cloud.yandex.net with a bearer IAM token minted
// from the service account key. The token is minted lazily and reused for the
// client's lifetime, which is one provisioning attempt — far inside its 12h TTL.
type restDNSZoneClient struct {
	keyJSON    string
	httpClient *http.Client
	iamToken   string
}

func (c *restDNSZoneClient) token(ctx context.Context) (string, error) {
	if c.iamToken != "" {
		return c.iamToken, nil
	}
	token, err := mintIAMToken(ctx, c.keyJSON)
	if err != nil {
		return "", errors.Wrap(err, "mint IAM token for DNS zone provisioning")
	}
	c.iamToken = token
	return token, nil
}

func (c *restDNSZoneClient) listZones(ctx context.Context, folderID string) ([]dnsZone, error) {
	var zones []dnsZone
	pageToken := ""
	for {
		query := url.Values{"folderId": {folderID}, "pageSize": {"1000"}}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		body, err := c.do(ctx, http.MethodGet, "/dns/v1/zones?"+query.Encode(), nil)
		if err != nil {
			return nil, errors.Wrap(err, "list DNS zones")
		}
		var page struct {
			DNSZones      []dnsZone `json:"dnsZones"`
			NextPageToken string    `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, errors.Wrap(err, "decode DNS zone list")
		}
		zones = append(zones, page.DNSZones...)
		if page.NextPageToken == "" {
			return zones, nil
		}
		pageToken = page.NextPageToken
	}
}

func (c *restDNSZoneClient) createZone(ctx context.Context, spec dnsZoneSpec) error {
	payload, err := json.Marshal(spec)
	if err != nil {
		return errors.Wrap(err, "encode DNS zone")
	}
	body, err := c.do(ctx, http.MethodPost, "/dns/v1/zones", payload)
	if err != nil {
		return errors.Wrap(err, "create DNS zone")
	}
	var op storageOperation
	if err := json.Unmarshal(body, &op); err != nil {
		return errors.Wrap(err, "decode DNS zone create operation")
	}
	if op.Error != nil {
		return errors.Errorf("create DNS zone operation %s failed: code %d: %s", op.ID, op.Error.Code, op.Error.Message)
	}
	return nil
}

func (c *restDNSZoneClient) do(ctx context.Context, method, path string, payload []byte) ([]byte, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	var reqBody io.Reader
	if payload != nil {
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, effectiveDNSBaseURL()+path, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("%s %s HTTP %d: %s", method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

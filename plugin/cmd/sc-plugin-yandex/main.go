// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// sc-plugin-yandex is the Yandex Cloud driver plugin for Simple Container,
// extracted from pkg/clouds/{yandex,pulumi/yandex} per the Phase 3 extraction
// in forge/docs/design/2026-10-24/sc-plugin-architecture/.
//
// V2 scope — the full in-tree yandex surface:
//   - pulumi:providers:yandex                 (Provider RPC)
//   - yc-dns registrar                        (ProvisionRegistrar + NewDnsRecord +
//     NewOverrideHeaderRule +
//     ProvisionDomainForEndpoint)
//   - yc-bucket                               (Provision + ComputeProcess)
//   - yc-serverless-container                 (Provision)
//   - yc-object-storage state store           (InitStateStore)
//
// Each RPC opens a short-lived pulumi.Context against the host's monitor
// address and reuses the lifted internal/*.go driver code unchanged — the
// extraction is pure code movement, no API changes.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	ycApi "github.com/simple-container-com/sc-plugin-yandex/api"
	ycInternal "github.com/simple-container-com/sc-plugin-yandex/plugin/internal"
)

// version is stamped by the release workflow via
// `go build -ldflags "-X main.version=${VERSION}"`. The default `"dev"`
// is what a local `make build` or a test run sees.
//
// Historically this field did not exist and PluginVersion below was
// the literal `"yandex-0.0.3"` — a hand-bumped constant, which is
// worse than the other four plugins' `0.0.1` because it LOOKS real.
// An operator reading a provision log saw `vyandex-0.0.3` and reasonably
// assumed someone had been incrementing it, when in fact every release
// since the hand-bump reported the same stale value. See
// sc-component-backup#38 for the fleet-wide context; roadmap item
// `items/sc-plugin-version-stamp-missing-fleetwide.md`.
var version = "dev"

type ycPlugin struct {
	scpluginv1.UnimplementedSCCloudPluginServer

	mu sync.Mutex
	// registrars holds every yc-dns registrar SC core initialised in this
	// process, in the order it did so. A parent stack may declare several (the
	// fleet's forge/infra declares one for atriumdev.ru and one for
	// simple-forge.ru), and a single slot let the last one initialised answer
	// for a domain in the other's zone.
	registrars []pApi.Registrar
	// certsByZone remembers the cert id a yc-wildcard-cert Provision RPC emitted,
	// keyed by DNS zone name (e.g. "astrofit.ru"). A later ProvisionDomainForEndpoint
	// RPC on a registrar whose own config carries no `certificateId:` falls back to
	// this map — so operators never have to copy a Certificate Manager id into
	// server.yaml. Populated by provisionWildcardCert; read by registrar in-engine.
	certsByZone map[string]string
	progress    *scPlugin.Publisher
	// newPulumiContext, when set, replaces dialling the monitor named in the
	// request header. Tests set it to open a context over Pulumi mocks, so a
	// handler runs with the same context lifecycle it has live.
	newPulumiContext func(context.Context, *scpluginv1.RequestHeader) (*sdk.Context, error)
}

// registrarForDomain returns the registrar whose zone serves domain — the
// longest such zone — or nil when none of the initialised ones does.
func (p *ycPlugin) registrarForDomain(domain string) pApi.Registrar {
	p.mu.Lock()
	defer p.mu.Unlock()
	var best pApi.Registrar
	bestLen := -1
	for _, r := range p.registrars {
		zone := r.MainDomain()
		if api.DomainInZone(domain, zone) && len(zone) > bestLen {
			best, bestLen = r, len(zone)
		}
	}
	return best
}

// registrarFor picks the registrar for a DNS RPC from SC core: the one whose
// zone serves name, else — for a name that is not a domain under any of them —
// the most recently initialised, which is what the single-slot plugin did.
func (p *ycPlugin) registrarFor(name string) pApi.Registrar {
	if r := p.registrarForDomain(name); r != nil {
		return r
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.registrars) == 0 {
		return nil
	}
	return p.registrars[len(p.registrars)-1]
}

func (p *ycPlugin) Schema(_ context.Context, _ *scpluginv1.SchemaRequest) (*scpluginv1.SchemaResponse, error) {
	return &scpluginv1.SchemaResponse{
		PluginVersion:   "yandex-" + version,
		StateStoreTypes: []string{ycApi.StateStorageTypeYandexObjectStorage},
		// Intentionally NOT advertising ProviderTypes. The lifted yandex
		// Provider.go names its pulumi:providers:yandex resource after
		// pcfg.FolderID — same formula in-tree and here. Having SC core
		// call Provider() first would create the Provider in SC core's
		// pctx, but each plugin Provision RPC opens its own pctx and
		// the ProviderResource handle doesn't cross contexts. The plugin
		// re-runs Provider inside each Provision instead: the URN stays
		// byte-identical (same name, same provider version), and the
		// bucket resource gets a live ProviderResource in the SAME pctx.
		RegistrarTypes: []string{ycApi.RegistrarTypeYandexDns},
		ResourceTypes: []string{
			ycApi.ResourceTypeObjectStorageBucket,
			ycApi.ResourceTypeWildcardCert,
			ycApi.ResourceTypeYandexContainerRegistry,
			ycApi.ResourceTypeYdbServerless,
			ycApi.ResourceTypeSmartCaptcha,
			ycApi.TemplateTypeYandexServerlessContainer,
			ycApi.TemplateTypeStaticWebsite,
		},
		ComputeProcessorTypes: []string{
			ycApi.ResourceTypeObjectStorageBucket,
			ycApi.ResourceTypeWildcardCert,
			ycApi.ResourceTypeYdbServerless,
		},
		// Pulumi resource types whose content comes from the YAML config on
		// every apply (no out-of-band writes) — SC's no-destroy invariant
		// allows a REPLACE on these without the SC_ALLOW_DESTRUCTIVE_REPLACE
		// override. A LockboxSecretVersion is immutable (its `entries` is
		// create-once), and SC re-materialises it every apply from
		// `client.yaml:secrets:` + any ComputeProcessor-injected secrets —
		// so adding/removing a key always triggers REPLACE, and the data
		// loss is nil (the previous version is retained by YC's secret
		// version history; the new one carries the operator-intended set).
		// Without this entry, any client stack that adds a new secret env
		// (e.g. a fresh YDB_ENDPOINT via `uses:`) fails with
		// 'input-driven destructive replace' — live-caught 2026-11-16 on
		// boris290796-tech/astrofit deploy run 43818629507.
		SafeToReplaceTypes: []string{
			"yandex:index/lockboxSecretVersion:LockboxSecretVersion",
			// A DNS recordset is a plain CNAME/ANAME/A row keyed by
			// (zone, fqdn, type) that the yc-dns registrar re-materialises
			// from the client stack's `domain:` on every apply. A rename
			// (domain swap — e.g. app.astrofit.ru -> astrofit.ru) renames
			// the Pulumi URN, triggering a destructive-delete-by-rename
			// trip in SC's no-destroy invariant. Nothing to lose: the row
			// comes right back under the new name on the same apply.
			// Live-caught 2026-11-16 on astrofit deploy run 43935362282.
			"yandex:index/dnsRecordset:DnsRecordset",
		},
		PulumiPlugins: []*scpluginv1.PulumiPluginRequirement{
			// simple-container-com/pulumi-yandex v1.1.0 — the static bridge over
			// terraform-provider-yandex (pulumi/pulumi-yandex is archived at v0.13.0).
			{Package: "yandex", Version: "1.1.0"},
		},
	}, nil
}

// pulumiContextFromHeader opens the handler's Pulumi context via the shared
// api/pkg/plugin/runtime library (yandex's own pre-split helpers moved there
// unchanged: wait.go via go:linkname, engine.go for the local Engine
// fallback). Handlers call runtime.Settle on the returned Context before
// responding to drain pending registrations.
//
// The newPulumiContext field remains the test seam — provision_test.go sets
// it to open a context over Pulumi mocks. Passed through as WithContextFactory.
func (p *ycPlugin) pulumiContextFromHeader(ctx context.Context, h *scpluginv1.RequestHeader) (*runtime.Context, error) {
	opts := []runtime.ContextOption{runtime.WithLocalEngineFallback(p.progress)}
	if p.newPulumiContext != nil {
		opts = append(opts, runtime.WithContextFactory(p.newPulumiContext))
	}
	return runtime.NewContext(ctx, h, opts...)
}

func (p *ycPlugin) ProvisionRegistrar(ctx context.Context, req *scpluginv1.ProvisionRegistrarRequest) (resp *scpluginv1.ProvisionRegistrarResponse, err error) {
	p.progress.Info("provision-registrar", fmt.Sprintf("initialising yandex registrar for zone %q", strVal(req.GetConfig()["zoneName"])))
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	return p.provisionRegistrar(rctx.Pulumi, req)
}

func (p *ycPlugin) provisionRegistrar(pctx *sdk.Context, req *scpluginv1.ProvisionRegistrarRequest) (*scpluginv1.ProvisionRegistrarResponse, error) {
	cfg := inputsToRegistrarConfig(req.GetConfig())
	desc := api.RegistrarDescriptor{
		Type:   ycApi.RegistrarTypeYandexDns,
		Config: api.Config{Config: cfg},
	}
	r, err := ycInternal.Registrar(pctx, desc, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		p.progress.Error("provision-registrar", "init failed: "+err.Error())
		return nil, errors.Wrap(err, "init yandex registrar")
	}
	// Wire the lazy cert-id resolver: at ProvisionDomainForEndpoint time, if the
	// registrar config has no `certificateId:`, fall back to whatever
	// provisionWildcardCert cached for this zone. Lets operators omit the id
	// from server.yaml entirely — declaring a yc-wildcard-cert resource for the
	// same zone is sufficient.
	if setter, ok := r.(interface{ SetCertLookup(func(string) string) }); ok {
		setter.SetCertLookup(p.certIDForZone)
	}
	p.mu.Lock()
	// Re-initialising a zone replaces its entry rather than adding a second one.
	p.registrars = append(lo.Filter(p.registrars, func(existing pApi.Registrar, _ int) bool {
		return existing.MainDomain() != r.MainDomain()
	}), r)
	p.mu.Unlock()
	p.progress.Info("provision-registrar", fmt.Sprintf("ready; main domain is %q", r.MainDomain()))
	// YC DNS keeps every value of a name+type in ONE recordset, and NewDnsRecord names
	// the Pulumi resource after name+type. Core must therefore send a fleet's addresses
	// as one newline-joined record (recordValues splits it), not one record per node,
	// which would register the same URN twice.
	return &scpluginv1.ProvisionRegistrarResponse{MainDomain: r.MainDomain(), MultiValueRecordsets: true}, nil
}

func (p *ycPlugin) NewDnsRecord(ctx context.Context, req *scpluginv1.NewDnsRecordRequest) (resp *scpluginv1.NewDnsRecordResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	r := p.registrarFor(req.GetRecordName())
	if r == nil {
		return nil, errors.New("NewDnsRecord called before ProvisionRegistrar")
	}
	p.progress.Info("dns-record", fmt.Sprintf("creating %s record %q → %q", req.GetRecordType(), req.GetRecordName(), req.GetValueResolved()))
	record := api.DnsRecord{
		Name:    req.GetRecordName(),
		Type:    req.GetRecordType(),
		Value:   req.GetValueResolved(),
		Proxied: req.GetProxied(),
	}
	if req.Priority != nil {
		record.Priority = lo.ToPtr(int(req.GetPriority()))
	}
	out, err := r.NewRecord(rctx.Pulumi, record)
	if err != nil {
		p.progress.Error("dns-record", fmt.Sprintf("record %q failed: %v", req.GetRecordName(), err))
		return nil, err
	}
	urn, err := awaitComposite(ctx, out.Ref)
	if err != nil {
		p.progress.Error("dns-record", fmt.Sprintf("record %q failed: %v", req.GetRecordName(), err))
		return nil, err
	}
	p.progress.Info("dns-record", fmt.Sprintf("record %q registered (urn=%s)", req.GetRecordName(), urn))
	return &scpluginv1.NewDnsRecordResponse{Urn: urn}, nil
}

func (p *ycPlugin) NewOverrideHeaderRule(ctx context.Context, req *scpluginv1.NewOverrideHeaderRuleRequest) (resp *scpluginv1.NewOverrideHeaderRuleResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	r := p.registrarFor(req.GetFromHost())
	if r == nil {
		return nil, errors.New("NewOverrideHeaderRule called before ProvisionRegistrar")
	}
	rule := pApi.OverrideHeaderRule{
		Name:       req.GetRuleName(),
		FromHost:   req.GetFromHost(),
		ToHost:     sdk.String(req.GetToHostResolved()),
		PathPrefix: req.GetPathPrefix(),
	}
	if ba := req.GetBasicAuth(); ba != nil {
		rule.BasicAuth = &pApi.BasicAuth{Username: ba.GetUsername(), Password: ba.GetPassword(), Realm: ba.GetRealm()}
	}
	if op := req.GetOverridePages(); op != nil {
		rule.OverridePages = &pApi.OverridePagesRule{IndexPage: op.GetIndexPage(), NotFoundPage: op.GetNotFoundPage()}
	}
	p.progress.Info("worker-route", fmt.Sprintf("overriding host %q → %q (rule %q)", rule.FromHost, req.GetToHostResolved(), rule.Name))
	out, err := r.NewOverrideHeaderRule(rctx.Pulumi, api.Stack{Name: req.GetStackName()}, rule)
	if err != nil {
		p.progress.Error("worker-route", fmt.Sprintf("rule %q failed: %v", rule.Name, err))
		return nil, err
	}
	urn, err := awaitComposite(ctx, out.Ref)
	if err != nil {
		p.progress.Error("worker-route", fmt.Sprintf("rule %q failed: %v", rule.Name, err))
		return nil, err
	}
	p.progress.Info("worker-route", fmt.Sprintf("rule %q registered (urn=%s)", rule.Name, urn))
	return &scpluginv1.NewOverrideHeaderRuleResponse{Urn: urn}, nil
}

func (p *ycPlugin) ProvisionDomainForEndpoint(ctx context.Context, req *scpluginv1.ProvisionDomainForEndpointRequest) (resp *scpluginv1.ProvisionDomainForEndpointResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	r := p.registrarFor(req.GetDomain())
	if r == nil {
		return nil, errors.New("ProvisionDomainForEndpoint called before ProvisionRegistrar")
	}
	endpoint := pApi.DomainEndpoint{
		Name:       req.GetEndpointName(),
		Domain:     req.GetDomain(),
		TargetHost: sdk.String(req.GetTargetHostResolved()),
		WebSocket:  req.GetWebsocket(),
	}
	p.progress.Info("endpoint", fmt.Sprintf("provisioning domain %q for endpoint %q (target %q)", endpoint.Domain, endpoint.Name, req.GetTargetHostResolved()))
	out, err := r.ProvisionDomainForEndpoint(rctx.Pulumi, api.Stack{Name: req.GetStackName()}, endpoint)
	if err != nil {
		p.progress.Error("endpoint", fmt.Sprintf("endpoint %q failed: %v", endpoint.Name, err))
		return nil, err
	}
	urn, err := awaitComposite(ctx, out.Ref)
	if err != nil {
		p.progress.Error("endpoint", fmt.Sprintf("endpoint %q failed: %v", endpoint.Name, err))
		return nil, err
	}
	p.progress.Info("endpoint", fmt.Sprintf("endpoint %q bound (urn=%s)", endpoint.Name, urn))
	return &scpluginv1.ProvisionDomainForEndpointResponse{Urn: urn}, nil
}

// Provider — register the explicit pulumi:providers:yandex resource
// against the shared Pulumi monitor. SC core records the returned URN
// and threads it into every downstream Provision call via
// RequestHeader.provider_urns.
func (p *ycPlugin) Provider(ctx context.Context, req *scpluginv1.ProviderRequest) (resp *scpluginv1.ProviderResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	var acct ycApi.AccountConfig
	if err := decodeInputsAs(req.GetInputs(), &acct); err != nil {
		return nil, errors.Wrap(err, "decode provider auth config")
	}
	input := api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type:   ycApi.ProviderType,
			Name:   req.GetProviderResourceName(),
			Config: api.Config{Config: &acct},
		},
		StackParams: &api.StackParams{StackName: req.GetHeader().GetStackName(), Environment: req.GetHeader().GetEnvironment()},
	}
	p.progress.Info("provider", fmt.Sprintf("initialising yandex provider %q (folder=%q)", req.GetProviderResourceName(), acct.FolderID))
	out, err := ycInternal.Provider(rctx.Pulumi, api.Stack{Name: req.GetHeader().GetStackName()}, input, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		p.progress.Error("provider", fmt.Sprintf("provider init failed: %v", err))
		return nil, errors.Wrap(err, "init yandex provider")
	}
	urn, err := awaitComposite(ctx, out.Ref)
	if err != nil {
		p.progress.Error("provider", fmt.Sprintf("provider %q failed: %v", req.GetProviderResourceName(), err))
		return nil, err
	}
	p.progress.Info("provider", fmt.Sprintf("provider %q ready (urn=%s)", req.GetProviderResourceName(), urn))
	return &scpluginv1.ProviderResponse{ProviderUrn: urn}, nil
}

// Provision — dispatch to the lifted bucket / serverless-container
// driver based on resource_type. The sidecar on SC core routes types
// advertised in Schema.resource_types here.
//
// Because Schema omits ProviderTypes, the plugin owns Provider
// construction internally. The provider resource is built in the SAME
// pctx the resource is created in, so params.Provider is a live handle
// (not a cross-pctx URN wrapper). The provider's Pulumi resource name
// is the folder id — identical to pre-split, so the URN is byte-
// identical and no state replace+create fires on first plugin-era deploy.
func (p *ycPlugin) Provision(ctx context.Context, req *scpluginv1.ProvisionRequest) (resp *scpluginv1.ProvisionResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	stack := api.Stack{Name: req.GetHeader().GetStackName()}
	stackParams := &api.StackParams{StackName: req.GetHeader().GetStackName(), Environment: req.GetHeader().GetEnvironment()}
	switch req.GetResourceType() {
	case ycApi.ResourceTypeObjectStorageBucket:
		var bucket ycApi.ObjectStorageBucket
		if err := decodeInputsAs(req.GetInputs(), &bucket); err != nil {
			return nil, errors.Wrap(err, "decode bucket config")
		}
		provider, err := p.buildProvider(rctx.Pulumi, &bucket.AccountConfig, "bucket", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
		if err != nil {
			return nil, err
		}
		input := api.ResourceInput{
			Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &bucket}},
			StackParams: stackParams,
		}
		p.progress.Info("bucket", fmt.Sprintf("provisioning object-storage bucket %q", req.GetResourceName()))
		out, err := ycInternal.ObjectStorageBucket(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
		if err != nil {
			p.progress.Error("bucket", fmt.Sprintf("bucket %q failed: %v", req.GetResourceName(), err))
			return nil, err
		}
		urn, awaitErr := awaitComposite(ctx, out.Ref)
		if awaitErr != nil {
			p.progress.Error("bucket", fmt.Sprintf("bucket %q failed: %v", req.GetResourceName(), awaitErr))
			return nil, awaitErr
		}
		// Publish the bucket's exports (name, endpoint, access key pair) on the
		// response. Without them core harvests nothing, so a sibling resource's
		// `${resource:<bucket>.<output>}` reference — e.g. a postgres backup block
		// pointing at its bucket — finds "published nothing". The dispatches of the
		// other resources here (ydb-serverless, wildcard cert) already do this.
		outputs, err := runtime.HarvestExports(ctx, rctx.Pulumi)
		if err != nil {
			return nil, errors.Wrap(err, "harvest bucket exports")
		}
		p.progress.Info("bucket", fmt.Sprintf("bucket %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
		return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
	case ycApi.TemplateTypeYandexServerlessContainer:
		return p.provisionServerlessContainer(ctx, rctx.Pulumi, req)
	case ycApi.ResourceTypeYandexContainerRegistry:
		var reg ycApi.ContainerRegistry
		if err := decodeInputsAs(req.GetInputs(), &reg); err != nil {
			return nil, errors.Wrap(err, "decode container-registry config")
		}
		provider, err := p.buildProvider(rctx.Pulumi, &reg.AccountConfig, "container-registry", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
		if err != nil {
			return nil, err
		}
		input := api.ResourceInput{
			Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &reg}},
			StackParams: stackParams,
		}
		p.progress.Info("container-registry", fmt.Sprintf("provisioning container-registry %q", req.GetResourceName()))
		out, err := ycInternal.ContainerRegistry(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
		if err != nil {
			p.progress.Error("container-registry", fmt.Sprintf("container-registry %q failed: %v", req.GetResourceName(), err))
			return nil, err
		}
		urn, awaitErr := awaitComposite(ctx, out.Ref)
		if awaitErr != nil {
			p.progress.Error("container-registry", fmt.Sprintf("container-registry %q failed: %v", req.GetResourceName(), awaitErr))
			return nil, awaitErr
		}
		// Publish the registry's exports on the response. The login contract a
		// k3s-cloudrun `registryResource` reads (<name>-registry-url / -username /
		// -password and the pull pair) is exported with ctx.Export, which core only
		// sees when it comes back here: without it the parent stack root carries no
		// registry output and a client stack fails with "output ... is empty in the
		// parent stack". Passwords are flagged secret by HarvestExports.
		outputs, err := runtime.HarvestExports(ctx, rctx.Pulumi)
		if err != nil {
			return nil, errors.Wrap(err, "harvest container-registry exports")
		}
		p.progress.Info("container-registry", fmt.Sprintf("container-registry %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
		return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
	case ycApi.ResourceTypeWildcardCert:
		return p.provisionWildcardCert(ctx, rctx.Pulumi, req, stack, stackParams)
	case ycApi.ResourceTypeYdbServerless:
		var ydb ycApi.YdbServerless
		if err := decodeInputsAs(req.GetInputs(), &ydb); err != nil {
			return nil, errors.Wrap(err, "decode ydb-serverless config")
		}
		provider, err := p.buildProvider(rctx.Pulumi, &ydb.AccountConfig, "ydb-serverless", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
		if err != nil {
			return nil, err
		}
		input := api.ResourceInput{
			Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &ydb}},
			StackParams: stackParams,
		}
		p.progress.Info("ydb-serverless", fmt.Sprintf("provisioning ydb-serverless %q", req.GetResourceName()))
		out, err := ycInternal.YdbServerless(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
		if err != nil {
			p.progress.Error("ydb-serverless", fmt.Sprintf("ydb-serverless %q failed: %v", req.GetResourceName(), err))
			return nil, err
		}
		urn, awaitErr := awaitComposite(ctx, out.Ref)
		if awaitErr != nil {
			p.progress.Error("ydb-serverless", fmt.Sprintf("ydb-serverless %q failed: %v", req.GetResourceName(), awaitErr))
			return nil, awaitErr
		}
		// Harvest exports from the plugin's own pctx and return them on the
		// RPC response so SC core re-exports them onto the parent stack
		// root for `uses:` consumers. Without this, ctx.Export calls in
		// the YDB provisioner land in the plugin pctx but are never
		// collected by SC core's RunFunc — the parent stack's outputs
		// never see astrofit-sc--prod-ydb-full-endpoint and the
		// ComputeProcessor fails with "no plain value for output".
		// Same mechanism the yc-wildcard-cert dispatch uses
		// (provisionWildcardCert above, line 450).
		outputs, err := runtime.HarvestExports(ctx, rctx.Pulumi)
		if err != nil {
			return nil, errors.Wrap(err, "harvest ydb-serverless exports")
		}
		p.progress.Info("ydb-serverless", fmt.Sprintf("ydb-serverless %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
		return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
	case ycApi.ResourceTypeSmartCaptcha:
		return p.provisionSmartCaptcha(ctx, rctx.Pulumi, req, stack, stackParams)
	case ycApi.TemplateTypeStaticWebsite:
		return p.provisionStaticWebsite(ctx, rctx.Pulumi, req, stack, stackParams)
	default:
		return nil, errors.Errorf("yandex plugin does not advertise resource type %q", req.GetResourceType())
	}
}

// provisionWildcardCert dispatches the yc-wildcard-cert resource to its
// driver. Opens the plugin's own provider against the cert's AccountConfig
// so the cert + ACME recordset are provisioned in the operator's folder,
// not whatever provider SC core happened to seed on this handler.
//
// The response carries runtime.HarvestExports output as ProvisionResponse.Outputs
// so SC core re-exports the cert id onto the parent stack root for `uses:`
// consumers (trap 3 — api PR #527 plumbing).
func (p *ycPlugin) provisionWildcardCert(stdctx context.Context, pctx *sdk.Context, req *scpluginv1.ProvisionRequest, stack api.Stack, stackParams *api.StackParams) (*scpluginv1.ProvisionResponse, error) {
	var cfg ycApi.WildcardCertConfig
	if err := decodeInputsAs(req.GetInputs(), &cfg); err != nil {
		return nil, errors.Wrap(err, "decode yc-wildcard-cert config")
	}
	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &cfg}},
		StackParams: stackParams,
	}
	p.progress.Info("wildcard-cert", fmt.Sprintf("provisioning yc-wildcard-cert %q for zone %q", req.GetResourceName(), cfg.ZoneName))
	out, err := ycInternal.WildcardCert(pctx, stack, input, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		p.progress.Error("wildcard-cert", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	urn, err := awaitComposite(stdctx, out.Ref)
	if err != nil {
		p.progress.Error("wildcard-cert", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	outputs, err := runtime.HarvestExports(stdctx, pctx)
	if err != nil {
		return nil, errors.Wrap(err, "harvest yc-wildcard-cert exports")
	}
	// Remember the cert id for this zone so a sibling yc-dns registrar whose
	// config carries no `certificateId:` can look it up at API Gateway attach
	// time. Zero-ID server.yaml for the fleet-pure path: declare a
	// yc-wildcard-cert for the zone and the registrar just uses it.
	if cfg.ZoneName != "" {
		zone := strings.TrimSuffix(cfg.ZoneName, ".")
		for key, iv := range outputs {
			if !strings.HasSuffix(key, "-wildcard-cert-id") {
				continue
			}
			if id := iv.GetStringValue(); id != "" {
				p.mu.Lock()
				if p.certsByZone == nil {
					p.certsByZone = map[string]string{}
				}
				p.certsByZone[zone] = id
				p.mu.Unlock()
				break
			}
		}
	}
	p.progress.Info("wildcard-cert", fmt.Sprintf("yc-wildcard-cert %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
	return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
}

// certIDForZone returns the cert id provisionWildcardCert cached for the zone
// (or empty when no yc-wildcard-cert ran in this plugin process for it).
func (p *ycPlugin) certIDForZone(zone string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.certsByZone == nil {
		return ""
	}
	return p.certsByZone[strings.TrimSuffix(zone, ".")]
}

// provisionSmartCaptcha dispatches yc-smartcaptcha to its driver and returns
// the harvested exports (captcha id, client key, server key as a secret) so SC
// core re-exports them onto the parent stack root.
func (p *ycPlugin) provisionSmartCaptcha(stdctx context.Context, pctx *sdk.Context, req *scpluginv1.ProvisionRequest, stack api.Stack, stackParams *api.StackParams) (*scpluginv1.ProvisionResponse, error) {
	var cfg ycApi.SmartCaptcha
	if err := decodeInputsAs(req.GetInputs(), &cfg); err != nil {
		return nil, errors.Wrap(err, "decode yc-smartcaptcha config")
	}
	provider, err := p.buildProvider(pctx, &cfg.AccountConfig, "smartcaptcha", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
	if err != nil {
		return nil, err
	}
	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &cfg}},
		StackParams: stackParams,
	}
	p.progress.Info("smartcaptcha", fmt.Sprintf("provisioning yc-smartcaptcha %q (adopt=%t)", req.GetResourceName(), cfg.Adopt))
	out, err := ycInternal.SmartCaptcha(pctx, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
	if err != nil {
		p.progress.Error("smartcaptcha", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	urn, err := awaitComposite(stdctx, out.Ref)
	if err != nil {
		p.progress.Error("smartcaptcha", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	outputs, err := runtime.HarvestExports(stdctx, pctx)
	if err != nil {
		return nil, errors.Wrap(err, "harvest yc-smartcaptcha exports")
	}
	p.progress.Info("smartcaptcha", fmt.Sprintf("yc-smartcaptcha %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
	return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
}

// provisionStaticWebsite dispatches the yc-static-website template to its
// driver. The template reads the shared wildcard cert id via a parent
// StackReference (see static_website.go's SharedCertResource handling).
func (p *ycPlugin) provisionStaticWebsite(stdctx context.Context, pctx *sdk.Context, req *scpluginv1.ProvisionRequest, stack api.Stack, stackParams *api.StackParams) (*scpluginv1.ProvisionResponse, error) {
	var cfg ycApi.StaticWebsiteInput
	if err := decodeInputsAs(req.GetInputs(), &cfg); err != nil {
		return nil, errors.Wrap(err, "decode yc-static-website config")
	}
	provider, err := p.buildProvider(pctx, &cfg.AccountConfig, "static-website", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
	if err != nil {
		return nil, err
	}
	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &cfg}},
		StackParams: stackParams,
	}
	// Pick the registrar whose zone serves this stack's domain. Required —
	// the static-site driver creates one DNS record (CNAME or ANAME) via
	// the registrar's NewRecord.
	registrar := p.registrarForDomain(cfg.EffectiveDomain())
	if registrar == nil {
		return nil, errors.Errorf("no yc-dns registrar initialised that serves %q — add a yc-dns registrar for that zone to the parent server.yaml", cfg.EffectiveDomain())
	}
	p.progress.Info("static-website", fmt.Sprintf("provisioning yc-static-website %q for domain %q", req.GetResourceName(), cfg.EffectiveDomain()))
	out, err := ycInternal.StaticWebsite(pctx, stack, input, pApi.ProvisionParams{
		Log:            logger.New(),
		Provider:       provider,
		ComputeContext: runtime.NewProvisionCollector(req),
		Registrar:      registrar,
	})
	if err != nil {
		p.progress.Error("static-website", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	urn, err := awaitComposite(stdctx, out.Ref)
	if err != nil {
		p.progress.Error("static-website", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	outputs, err := runtime.HarvestExports(stdctx, pctx)
	if err != nil {
		return nil, errors.Wrap(err, "harvest yc-static-website exports")
	}
	p.progress.Info("static-website", fmt.Sprintf("yc-static-website %q ready (urn=%s, %d output(s))", req.GetResourceName(), urn, len(outputs)))
	return &scpluginv1.ProvisionResponse{Urn: urn, Outputs: outputs}, nil
}

// provisionServerlessContainer is the yc-serverless-container branch of
// Provision, split out so a test can drive it against Pulumi mocks with the
// exact request SC core puts on the bus.
//
// stdctx is the handler's own RPC context, threaded in so the output awaits
// below can surface a refused registration instead of parking on it. This
// handler was the one surface the port to api/pkg/plugin/runtime left behind
// (the ported ones — wildcard-cert, static-website — already took it), and
// that omission is what made the hang customer-visible here first.
func (p *ycPlugin) provisionServerlessContainer(stdctx context.Context, pctx *sdk.Context, req *scpluginv1.ProvisionRequest) (*scpluginv1.ProvisionResponse, error) {
	stack := api.Stack{Name: req.GetHeader().GetStackName()}
	stackParams := &api.StackParams{StackName: req.GetHeader().GetStackName(), Environment: req.GetHeader().GetEnvironment()}
	// The deploy input is SC core's converted ServerlessContainerInput (the
	// template's account config + the client's whole stackConfig), not the
	// bare TemplateConfig: decoding into TemplateConfig lost the image, env
	// and secrets, and ServerlessContainer refused the type.
	var tpl ycApi.ServerlessContainerInput
	if err := decodeInputsAs(req.GetInputs(), &tpl); err != nil {
		return nil, errors.Wrap(err, "decode serverless-container input")
	}
	provider, err := p.buildProvider(pctx, &tpl.AccountConfig, "serverless-container", req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), req.GetResourceType(), req.GetResourceName())
	if err != nil {
		return nil, err
	}
	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: req.GetResourceType(), Name: req.GetResourceName(), Config: api.Config{Config: &tpl}},
		StackParams: stackParams,
	}
	p.progress.Info("serverless-container", fmt.Sprintf("provisioning serverless container %q", req.GetResourceName()))
	// The in-tree template got SC core's registrar in params.Registrar and handed
	// it the custom domain. Nothing crosses the bus for it, so the plugin uses the
	// yc-dns registrar it holds for that domain's zone. Left nil when it holds
	// none, which ServerlessContainer reports as an error instead of
	// dereferencing it — the nil deref was what took this process down.
	var registrar pApi.Registrar
	if domain := tpl.StackConfig.Domain; domain != "" {
		registrar = p.registrarForDomain(domain)
	}
	out, err := ycInternal.ServerlessContainer(pctx, stack, input, pApi.ProvisionParams{
		Log:            logger.New(),
		Provider:       provider,
		ComputeContext: runtime.NewProvisionCollector(req),
		Registrar:      registrar,
	})
	if err != nil {
		p.progress.Error("serverless-container", fmt.Sprintf("container %q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	urn, err := awaitComposite(stdctx, out.Ref)
	if err != nil {
		// This is the line the whole fix exists for. Before it, a refused
		// container registration left the handler parked inside the await
		// and the operator saw nothing at all; now the provider's refusal
		// reaches the deploy log and fails the RPC.
		p.progress.Error("serverless-container", fmt.Sprintf("container %q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	p.progress.Info("serverless-container", fmt.Sprintf("container %q ready (urn=%s)", req.GetResourceName(), urn))
	// The ctx.Export of the container URL lands on this plugin's own Context, which
	// never registers stack outputs — so without this line the deploy log names no
	// URL at all, and a stack without `domain:` (served on its
	// *.containers.yandexcloud.net endpoint) has no way to find where it lives.
	//
	// Cosmetic, so a failure here is a warning rather than a failed deploy: the
	// container is already provisioned by this point, and the id above is the
	// handle SC core actually records.
	if sc, ok := out.Ref.(*ycInternal.ServerlessContainerOutput); ok && sc.Container != nil {
		u, urlErr := awaitRef(stdctx, sc.Container.Url)
		switch {
		case urlErr != nil:
			p.progress.Warn("serverless-container", fmt.Sprintf("container %q provisioned, but resolving its URL failed: %v", req.GetResourceName(), urlErr))
		case u != "":
			p.progress.Info("serverless-container", fmt.Sprintf("container %q is served at %s", req.GetResourceName(), u))
		}
	}
	return &scpluginv1.ProvisionResponse{Urn: urn}, nil
}

// buildProvider instantiates pulumi:providers:yandex in the given pctx
// via the lifted Provider function. The Pulumi resource name is
// pcfg.FolderID (the lifted driver's convention), so the URN stays
// byte-identical to pre-split. `phase` is used only for progress logs.
// buildProvider instantiates pulumi:providers:yandex in the given pctx
// via the lifted Provider function. Uses SC core's naming formula —
// `<stack>--<resType>--<resName>--<env>--provider` — so the resulting
// Pulumi URN is byte-identical to what SC core's initProvider would have
// produced on the pre-split binary. The lifted driver appends `--<env>`
// via input.ToResName, matching initProvider's suffix behavior.
func (p *ycPlugin) buildProvider(pctx *sdk.Context, acct *ycApi.AccountConfig, phase, stackName, env, resType, resName string) (sdk.ProviderResource, error) {
	providerName := fmt.Sprintf("%s--%s--%s--%s--provider", stackName, resType, resName, env)
	p.progress.Info(phase, fmt.Sprintf("initialising yandex provider %q (folder=%q)", providerName, acct.FolderID))
	input := api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type:   ycApi.ProviderType,
			Name:   providerName,
			Config: api.Config{Config: acct},
		},
		// Required: the lifted Provider calls input.ToResName which deref's
		// StackParams.Environment. nil StackParams panics the plugin.
		StackParams: &api.StackParams{StackName: stackName, Environment: env},
	}
	out, err := ycInternal.Provider(pctx, api.Stack{Name: stackName}, input, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		p.progress.Error(phase, fmt.Sprintf("provider init failed: %v", err))
		return nil, errors.Wrap(err, "init yandex provider")
	}
	prov, ok := out.Ref.(sdk.ProviderResource)
	if !ok {
		return nil, errors.Errorf("yandex Provider returned %T, not sdk.ProviderResource", out.Ref)
	}
	return prov, nil
}

// ComputeProcess — the compute-side injection for a dependency bucket.
// SC core calls this during dependency resolution so the downstream
// serverless-container can see the bucket env vars.
func (p *ycPlugin) ComputeProcess(ctx context.Context, req *scpluginv1.ComputeProcessRequest) (resp *scpluginv1.ComputeProcessResponse, err error) {
	rctx, err := p.pulumiContextFromHeader(ctx, req.GetHeader())
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	// Decode parent env for the StackParams swap: on an isolated-stack
	// consumer (e.g. forge-storage preview on a wf-id env), the bucket
	// exists in the PARENT's env and the compute-processor must look it
	// up under that name, not the child env. Same shape as the aws and
	// mongodb plugin ComputeProcess handlers (sc-plugin-aws v2026.11.01-92f5d1b).
	parent, err := runtime.ParentInfoFromRequest(req)
	if err != nil {
		return nil, err
	}
	stack := api.Stack{Name: req.GetHeader().GetStackName()}
	provisionParams := pApi.ProvisionParams{Log: logger.New(), ParentStack: parent}
	// runtime.RunComputeProcess owns the fn → drain → marshal sequence.
	// ObjectStorageBucketComputeProcessor builds every S3_* env var from
	// INSIDE an ApplyT on the parent bucket ref; the shared Collector
	// captures that output and awaitOutputs drains it before marshalling.
	// Previously the per-plugin collector had AddOutput as a no-op, so
	// those mutations would have silently been dropped — same shape as
	// the sc-plugin-aws trap-16 incident (agent-native-pdf-rendering run
	// f4355798, 2026-11-02). This path was latent only because no stack
	// currently declares uses: [<yc-bucket>].
	var handler runtime.ComputeProcessHandler
	var input api.ResourceInput
	switch req.GetResourceType() {
	case ycApi.ResourceTypeObjectStorageBucket:
		var bucket ycApi.ObjectStorageBucket
		if err := decodeInputsAs(req.GetInputs(), &bucket); err != nil {
			return nil, errors.Wrap(err, "decode bucket config for compute-process")
		}
		input = runtime.ResourceInputForComputeProcess(req, parent, &bucket)
		p.progress.Info("compute-process", fmt.Sprintf("compute-processing bucket %q", req.GetResourceName()))
		handler = ycInternal.ObjectStorageBucketComputeProcessor
	case ycApi.ResourceTypeWildcardCert:
		var cfg ycApi.WildcardCertConfig
		if err := decodeInputsAs(req.GetInputs(), &cfg); err != nil {
			return nil, errors.Wrap(err, "decode yc-wildcard-cert config for compute-process")
		}
		input = runtime.ResourceInputForComputeProcess(req, parent, &cfg)
		p.progress.Info("compute-process", fmt.Sprintf("compute-processing yc-wildcard-cert %q", req.GetResourceName()))
		handler = ycInternal.WildcardCertComputeProcessor
	case ycApi.ResourceTypeYdbServerless:
		var ydb ycApi.YdbServerless
		if err := decodeInputsAs(req.GetInputs(), &ydb); err != nil {
			return nil, errors.Wrap(err, "decode ydb-serverless config for compute-process")
		}
		input = runtime.ResourceInputForComputeProcess(req, parent, &ydb)
		p.progress.Info("compute-process", fmt.Sprintf("compute-processing ydb-serverless %q", req.GetResourceName()))
		handler = ycInternal.YdbServerlessComputeProcessor
	default:
		return nil, errors.Errorf("yandex plugin does not advertise compute-processor for %q", req.GetResourceType())
	}
	resp, out, err := runtime.RunComputeProcess(ctx, rctx, stack, input, provisionParams, handler)
	if err != nil {
		return nil, err
	}
	urn, err := awaitComposite(ctx, out.Ref)
	if err != nil {
		p.progress.Error("compute-process", fmt.Sprintf("%q failed: %v", req.GetResourceName(), err))
		return nil, err
	}
	resp.Urn = urn
	p.progress.Info("compute-process", fmt.Sprintf("emitted %d env var(s) + %d tpl extension(s)", len(resp.GetEnvVars()), len(resp.GetTplExtensions())))
	return resp, nil
}

// ConvertStackConfig is the plugin-side half of SC core's A2 path
// for plugin-owned template types. Dispatches on template_type to
// the right ToXxxConfig closure, marshals the typed Input back as
// an InputValue tree, and lifts the three structured fields SC core
// wraps in pluginPreparedInput (base_dns_zone, uses,
// depends_on_resources). yandex's StackConfigCompose converter does
// not exist today — only single-image (yc-container) and static
// (yc-static-site). A branch for compose is reserved for whenever
// the compose variant lands.
func (p *ycPlugin) ConvertStackConfig(_ context.Context, req *scpluginv1.ConvertStackConfigRequest) (*scpluginv1.ConvertStackConfigResponse, error) {
	templateType := req.GetTemplateType()
	stackName := req.GetStackName()
	stackDir := req.GetStackDir()
	p.progress.Info("convert-stack-config", fmt.Sprintf("template=%q stack=%q", templateType, stackName))

	// Decode template_config into the type each `ToXxxConfig` converter
	// ACTUALLY type-asserts on. Historically this was hoisted above the
	// switch as a single `&ycApi.TemplateConfig{}` decode and the arms
	// relied on `yc-serverless-container`'s converter happening to accept
	// the generic type — `yc-static-website` doesn't, and silently fell
	// into "template config is not of type *yandex.StaticWebsiteTemplateConfig:
	// *yandex.TemplateConfig" on every landing-ru-apex deploy (2026-11-09).
	// Decode inside each arm matches init.go's ConfigRegisterMap wiring:
	// one registered reader per template type, concrete Go type matches.
	templatePlain := scPlugin.InputsToPlain(req.GetTemplateConfig())
	stackPlain := scPlugin.InputsToPlain(req.GetStackConfig())
	var typedInput any
	var cerr error
	switch templateType {
	case ycApi.TemplateTypeYandexServerlessContainer:
		tplCfg := &ycApi.TemplateConfig{}
		if err := yamlRoundTrip(templatePlain, tplCfg); err != nil {
			return nil, errors.Wrapf(err, "decode template_config for %q", templateType)
		}
		stackCfg := &api.StackConfigSingleImage{}
		if err := yamlRoundTrip(stackPlain, stackCfg); err != nil {
			return nil, errors.Wrap(err, "decode StackConfigSingleImage")
		}
		typedInput, cerr = ycApi.ToServerlessContainerConfig(tplCfg, stackCfg)
	case ycApi.TemplateTypeStaticWebsite:
		tplCfg := &ycApi.StaticWebsiteTemplateConfig{}
		if err := yamlRoundTrip(templatePlain, tplCfg); err != nil {
			return nil, errors.Wrapf(err, "decode template_config for %q", templateType)
		}
		// StackConfigStatic.Site is a NAMED field tagged
		// `json:",inline" yaml:",inline"`. SC-core's sender
		// json.Marshal doesn't honour the inline option and emits
		// `"Site":{...}` nested; yaml.v3's inline decoder on this
		// side would then leave Site zero. Use the JSON roundtrip
		// helper that matches the sender's encoding — it decodes
		// Site into the Go field correctly, so ToStaticWebsiteConfig
		// below reads a populated Domain/BaseDnsZone/IndexDocument
		// from stackCfg.Site.* and fills the top-level mirrors the
		// Provision path reads.
		stackCfg := &api.StackConfigStatic{}
		if err := jsonRoundTrip(stackPlain, stackCfg); err != nil {
			return nil, errors.Wrap(err, "decode StackConfigStatic")
		}
		typedInput, cerr = ycApi.ToStaticWebsiteConfig(tplCfg, stackDir, stackName, stackCfg)
	default:
		return nil, errors.Errorf("sc-plugin-yandex does not own template type %q", templateType)
	}
	if cerr != nil {
		return nil, errors.Wrapf(cerr, "convert %q for stack %q", templateType, stackName)
	}

	resp := &scpluginv1.ConvertStackConfigResponse{
		Input: scPlugin.PlainToInputs(typedInput),
	}
	if dca, ok := typedInput.(api.DnsConfigAware); ok {
		resp.BaseDnsZone = dca.OverriddenBaseZone()
	}
	if ra, ok := typedInput.(api.ResourceAware); ok {
		resp.Uses = ra.Uses()
	}
	if wdr, ok := typedInput.(api.WithDependsOnResources); ok {
		for _, dep := range wdr.DependsOnResources() {
			raw, jerr := json.Marshal(dep)
			if jerr != nil {
				return nil, errors.Wrap(jerr, "marshal depends-on entry")
			}
			resp.DependsOnResourcesJson = append(resp.DependsOnResourcesJson, raw)
		}
	}
	return resp, nil
}

// yamlRoundTrip decodes a plain map[string]any (what InputsToPlain
// returns from the bus's InputValue tree) into a typed struct via a
// YAML round-trip. Same shape pApi.ConvertConfig uses, lifted locally
// so this handler does not reach into pkg/api private helpers.
func yamlRoundTrip(src any, out any) error {
	b, err := yaml.Marshal(src)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(b, out)
}

// jsonRoundTrip decodes a plain map[string]any into a typed struct via
// a JSON round-trip — symmetric with the SC-core sender
// (`PlainToInputs` calls `json.Marshal`). Use this for structs whose
// nested embeds use `json:",inline"` on NAMED fields. yaml.v3 flattens
// on `,inline`; `encoding/json` ignores it and emits the Go field name
// as a nested object key. A yaml-roundtrip on the receiver side can
// then NOT flatten the nested block (its decoder expects flat), so the
// named field stays zero. json-roundtrip honours the Go field name on
// both ends and decodes the nested object correctly.
//
// Live-caught 2026-11-09 on landing's forge-landing-ru-apex--staging
// deploy (run 42603017630): yc-static-website received an empty
// stackCfg.Site.Domain because `StackConfigStatic.Site` is tagged
// `json:",inline" yaml:",inline"`. Fourth exposure of the plugin-bus
// inline-tag asymmetry — see roadmap item
// plugin-bus-json-yaml-inline-tag-asymmetry.
func jsonRoundTrip(src any, out any) error {
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// InitStateStore — pre-engine. The sidecar on SC core calls this and
// consumes BOTH the returned env map (AWS_* for SigV4 signing of
// Object Storage requests) AND the backend URL. The env map must
// travel back over the proto: go-plugin runs the plugin in a
// separate process, so any os.Setenv the driver did in-process
// would never reach SC core's Pulumi invocation. Live-caught on
// astrofit provision run 43735999751 (2026-11-15), where the first
// S3 GetObject on `.pulumi/meta.yaml` fell through to EC2 IMDS.
func (p *ycPlugin) InitStateStore(ctx context.Context, req *scpluginv1.InitStateStoreRequest) (*scpluginv1.InitStateStoreResponse, error) {
	var cfg ycApi.StateStorageConfig
	if err := decodeInputsAs(req.GetConfig(), &cfg); err != nil {
		return nil, errors.Wrap(err, "decode state-storage config")
	}
	p.progress.Info("state-store", fmt.Sprintf("configuring yc-object-storage backend (bucket=%q region=%q)", cfg.BucketName, cfg.EffectiveRegion()))
	envMap, err := ycInternal.InitStateStore(ctx, &cfg, logger.New())
	if err != nil {
		p.progress.Error("state-store", fmt.Sprintf("init failed: %v", err))
		return nil, err
	}
	env := make(map[string]*scpluginv1.InputValue, len(envMap))
	for k, v := range envMap {
		env[k] = &scpluginv1.InputValue{
			Value:  &scpluginv1.InputValue_StringValue{StringValue: v},
			Secret: k == "AWS_ACCESS_KEY_ID" || k == "AWS_SECRET_ACCESS_KEY",
		}
	}
	return &scpluginv1.InitStateStoreResponse{
		BackendUrl: cfg.StorageUrl(),
		Env:        env,
	}, nil
}

// decodeInputsAs lifts the plugin-bus input map into a typed Go value
// via YAML round-trip. YAML preserves `yaml:",inline"` tags that the
// yandex configs lean on heavily (AccountConfig embedded in bucket,
// StateStorageConfig, etc). The sidecar on SC core serializes via
// JSON into the primitives map; here we go map → YAML → typed struct.
func decodeInputsAs[T any](inputs map[string]*scpluginv1.InputValue, out *T) error {
	// InputsToPlain keeps nested maps and lists — a container's whole
	// `stackConfig` — which the old scalar-only decode silently dropped.
	bytes, err := yaml.Marshal(scPlugin.InputsToPlain(inputs))
	if err != nil {
		return err
	}
	return yaml.Unmarshal(bytes, out)
}

func (p *ycPlugin) LogStream(_ *scpluginv1.LogStreamRequest, stream scpluginv1.SCCloudPlugin_LogStreamServer) error {
	ctx := stream.Context()
	for {
		batch, ok := p.progress.Drain()
		if !ok {
			return nil
		}
		for _, ev := range batch {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// inputsToRegistrarConfig lifts the SC-plugin-bus input map into the typed
// yandex RegistrarConfig: credentials, folderId, the zone selectors (zoneName,
// zoneId, zoneResourceName), recordTtl, provision and certificateId.
// Anything richer (per-record overrides, additional zones) rides server.yaml
// dnsRecords: and is captured on the SC-core side via api.RegistrarConfig's
// DnsRecords() interface — see pkg/clouds/pulumi/plugin_sidecars.go.
func inputsToRegistrarConfig(m map[string]*scpluginv1.InputValue) *ycApi.RegistrarConfig {
	return &ycApi.RegistrarConfig{
		AccountConfig: ycApi.AccountConfig{
			Credentials: api.Credentials{Credentials: strVal(m["credentials"])},
			FolderID:    strVal(m["folderId"]),
		},
		ZoneName:         strVal(m["zoneName"]),
		ZoneID:           strVal(m["zoneId"]),
		ZoneResourceName: strVal(m["zoneResourceName"]),
		RecordTtl:        intVal(m["recordTtl"]),
		Provision:        m["provision"].GetBoolValue(),
		CertificateID:    strVal(m["certificateId"]),
	}
}

func strVal(v *scpluginv1.InputValue) string {
	if v == nil {
		return ""
	}
	return v.GetStringValue()
}

// intVal reads a whole number whichever way it was sent: core serialises config
// through JSON, so a YAML integer usually arrives as a double.
func intVal(v *scpluginv1.InputValue) int {
	if v == nil {
		return 0
	}
	if d := v.GetDoubleValue(); d != 0 {
		return int(d)
	}
	return int(v.GetIntValue())
}

// awaitComposite resolves the IDs of every known composite output field.
// Needed for ObjectStorageBucket (4 sub-resources), ServerlessContainer
// (container + SA + registry + lockbox + triggers), and any other lifted
// surface that returns a struct of pulumi resources rather than a single
// IDOutput. Returns the first resource's URN for logging; the plugin's
// return value is coarse-grained since the SC-core-side consumer treats
// Ref as a bag.
//
// It takes a context and returns an error, and BOTH are load-bearing. The
// predecessor (waitForIDs) did neither: it resolved each id with an ApplyT
// closure and blocked on an unbuffered `<-done` until every closure had
// fired. But Pulumi does NOT run an Apply callback on a *rejected* Output —
// the error propagates to the derived output instead — so when Yandex
// refused a registration the callback never fired, `done` never closed, and
// the handler parked forever holding the provider's error where nobody read
// it. Symptom, as reported by a customer on a yc-serverless-container deploy
// 2026-11-09: `sc deploy` builds a plan, hangs at Provision, creates no
// resource, and the only error ever printed is the `context canceled` of the
// operator's own Ctrl-C. A 90-minute agent turn died inside it with no
// diagnostic.
//
// internals.UnsafeAwaitOutput is the primitive runtime.HarvestExports
// already uses fleet-wide: it returns the output's rejection error, which is
// the half that fixes the hang. Its ctx handling is partial — awaitOnce
// checks ctx.Err() before parking, but then parks in a sync.Cond that
// cancellation alone cannot wake — so do not read the ctx parameter as a
// hard cancellation guarantee. A rejection does wake it, because fulfill()
// broadcasts.
func awaitComposite(ctx context.Context, ref any) (string, error) {
	if ref == nil {
		return "", nil
	}
	switch r := ref.(type) {
	case *ycInternal.ObjectStorageBucketOutput:
		return awaitIDs(ctx, r.Bucket.ID(), r.ServiceAccount.ID(), r.AccessKey.ID(), r.RoleBindingID)
	case *ycInternal.ContainerRegistryOutput:
		return awaitIDs(ctx, r.Registry.ID(), r.ServiceAccount.ID(), r.AccessKey.ID(), r.RoleBinding.ID())
	case *ycInternal.YdbServerlessOutput:
		return awaitIDs(ctx, r.Database.ID())
	case *ycInternal.SmartCaptchaOutput:
		return awaitIDs(ctx, r.Captcha.ID())
	case *ycInternal.ServerlessContainerOutput:
		// Container is always present. Secret + SecretVersion only exist when
		// the config carried secrets. Triggers are a slice — iterate and append IDs.
		// ServiceAccount is nil when the template names a pre-existing
		// serviceAccountId, Registry when it names a registryId: SC created
		// neither, so there is nothing to wait for.
		ids := []sdk.IDOutput{r.Container.ID()}
		if r.ServiceAccount != nil {
			ids = append(ids, r.ServiceAccount.ID())
		}
		if r.Registry != nil {
			ids = append(ids, r.Registry.ID())
		}
		if r.Secret != nil {
			ids = append(ids, r.Secret.ID())
		}
		if r.SecretVersion != nil {
			ids = append(ids, r.SecretVersion.ID())
		}
		for _, t := range r.Triggers {
			if t != nil {
				ids = append(ids, t.ID())
			}
		}
		return awaitIDs(ctx, ids...)
	default:
		return awaitRef(ctx, ref)
	}
}

// awaitIDs resolves every passed IDOutput, returning the first as the
// headline URN. A rejected id fails the whole await, naming its position so
// the deploy log says which of a composite's sub-resources the provider
// refused.
//
// Resolving sequentially is deliberate: each Output resolves on its own
// Pulumi goroutine regardless of the order we read them, so awaiting in
// series costs the same wall-clock as the slowest one and buys per-id error
// attribution.
func awaitIDs(ctx context.Context, ids ...sdk.IDOutput) (string, error) {
	if len(ids) == 0 {
		return "", nil
	}
	var first string
	for i, id := range ids {
		idv, err := awaitOutputString(ctx, id)
		if err != nil {
			return "", errors.Wrapf(err, "await resource id %d of %d", i+1, len(ids))
		}
		if i == 0 {
			first = idv
		}
	}
	return first, nil
}

// awaitRef resolves a single Pulumi Output in a resource ref. See the sister
// function in sc-plugin-cloudflare for why a handler must not return before
// its outputs resolve: Pulumi's SDK fires RegisterResource inside an async
// goroutine, so returning early and letting pctx.Close() run tears down the
// engine connection mid-registration and the request vanishes silently.
func awaitRef(ctx context.Context, ref any) (string, error) {
	if ref == nil {
		return "", nil
	}
	switch r := ref.(type) {
	case string:
		return r, nil
	case sdk.IDOutput:
		return awaitOutputString(ctx, r)
	case sdk.URNOutput:
		return awaitOutputString(ctx, r)
	case sdk.StringOutput:
		return awaitOutputString(ctx, r)
	default:
		return fmt.Sprintf("%v", r), nil
	}
}

// awaitOutputString resolves any Output to its string form. An *unknown*
// value is not an error and resolves to "": that is how a preview reports a
// resource that does not exist yet, and failing there would make
// `sc preview` unusable against a stack that has never deployed — the same
// trap the S1 revision postcondition has to dodge via ctx.DryRun().
func awaitOutputString(ctx context.Context, out sdk.Output) (string, error) {
	res, err := internals.UnsafeAwaitOutput(ctx, out)
	if err != nil {
		return "", err
	}
	if !res.Known || res.Value == nil {
		return "", nil
	}
	switch v := res.Value.(type) {
	case sdk.ID:
		return string(v), nil
	case sdk.URN:
		return string(v), nil
	case string:
		return v, nil
	default:
		return fmt.Sprintf("%v", v), nil
	}
}

func main() {
	impl := &ycPlugin{
		progress: scPlugin.NewPublisher(0),
	}
	scPlugin.Serve(scPlugin.ServerConfig{
		Impl: impl,
		Logger: hclog.New(&hclog.LoggerOptions{
			Name:   "sc-plugin-yandex",
			Level:  hclog.Warn,
			Output: os.Stderr,
		}),
	})
}

// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"context"

	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	// The Yandex provider SDK is our own bridge fork, so gci files it under the
	// simple-container-com prefix rather than the pulumi one where every other
	// provider SDK sits. That is correct output from .golangci.yml — longest
	// prefix wins. Don't "fix" it by re-sectioning the lint config.
	sdkYandex "github.com/simple-container-com/pulumi-yandex/sdk/go/yandex"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// InitStateStore points the SigV4 credential chain at Yandex Object Storage and,
// with `provision: true`, creates the state bucket first.
//
// The backend itself needs no Yandex Pulumi provider. Pulumi's DIY backend hands any
// non-file:// URL straight to gocloud (backend/diy.massageBlobPath), gocloud's
// s3blob opener reads `endpoint`, `region` and `s3ForcePathStyle` off the query
// string, and yandex.StateStorageConfig.StorageUrl emits exactly that. All that is
// left is the static key pair, which the AWS SDK only reads from the environment.
//
// Provisioning happens HERE, in the pre-engine hook, because SC core calls
// InitStateStore before `diy.Login` (login.go): there is no workspace to run a
// Pulumi program against yet, and a state bucket cannot be a resource in the state
// it holds. SC core only consults `IsProvisionEnabled()` for a secrets provider, so
// the flag would otherwise be silently ignored — the documented `provision: false`
// was not a chicken-and-egg restriction, just a missing implementation.
//
// Unlike the AWS InitStateStore, this one REQUIRES explicit static credentials.
// There is no ambient-credential case to preserve — a YC bucket is never reachable
// with a runner's AWS OIDC identity — and leaving the environment untouched would
// hand the Yandex endpoint whatever AWS credentials happen to be exported, which
// fails much later and much less legibly.
//
// Returns the env map the caller must export BEFORE invoking Pulumi: in the
// plugin binary this map rides back to SC core in
// InitStateStoreResponse.env, and the sidecar on core does the actual
// os.Setenv (plugin_sidecars.go makeStateStoreSidecar:50-56). A previous
// implementation set the vars inside the plugin process, which is a no-op
// because go-plugin runs the plugin as a separate process from SC core —
// live-caught on astrofit provision 2026-11-15 (run 43735999751), where the
// S3 GetObject on `.pulumi/meta.yaml` fell through to EC2 IMDS.
func InitStateStore(ctx context.Context, stateStoreCfg api.StateStorageConfig, log logger.Logger) (map[string]string, error) {
	log.Info(ctx, "Initializing yandex statestore...")

	cfg, ok := stateStoreCfg.(*yandex.StateStorageConfig)
	if !ok {
		return nil, errors.Errorf("yandex state storage config must be *yandex.StateStorageConfig, got %T", stateStoreCfg)
	}
	// `${auth:yc}` resolves to an opaque blob on AccountConfig. Convert into the
	// embedded struct itself, not a throwaway copy: the sibling bucketName/provision/
	// endpoint fields stay intact, while the static key pair needed by both validation
	// and bucket provisioning becomes available on cfg.
	if err := api.ConvertAuth(cfg, &cfg.AccountConfig); err != nil {
		return nil, errors.Wrapf(err, "failed to convert auth config to yandex.AccountConfig")
	}
	if err := cfg.Validate(); err != nil {
		return nil, errors.Wrap(err, "invalid yandex state-storage config")
	}

	if cfg.Provision {
		if err := ProvisionStateBucket(ctx, cfg, log); err != nil {
			return nil, errors.Wrapf(err, "failed to provision state bucket %q", cfg.BucketName)
		}
	}

	// NOTE: these are the AWS_* names on purpose — Object Storage speaks SigV4 and
	// the SDK reads no other variables. A process deploying both an AWS and a YC
	// stack would clobber one with the other, which is why dual-cloud stacks are
	// separate `sc deploy` invocations.
	return map[string]string{
		"AWS_ACCESS_KEY_ID":     cfg.AccessKey,
		"AWS_SECRET_ACCESS_KEY": cfg.SecretAccessKey,
		"AWS_REGION":            cfg.EffectiveRegion(),
		"AWS_DEFAULT_REGION":    cfg.EffectiveRegion(),
	}, nil
}

// Provider instantiates the Yandex Cloud Pulumi provider for one `${auth:...}`
// descriptor, mirroring aws.Provider.
//
// The plugin behind sdkYandex is simple-container-com/pulumi-yandex — our static
// bridge over yandex-cloud/terraform-provider-yandex. Nothing here wires up the
// plugin download: the generated SDK bakes PluginDownloadURL and Version into every
// resource through PkgResourceDefaultOpts, so the engine resolves
// pulumi-resource-yandex from that repo's GitHub releases on its own. If a deploy
// fails to find the plugin, the bug is in the fork's ProviderInfo, not here — do not
// add plugin plumbing to SC to paper over it.
func Provider(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	authCfg, ok := input.Descriptor.Config.Config.(api.AuthConfig)
	if !ok {
		return nil, errors.Errorf("failed to cast config to api.AuthConfig")
	}

	var pcfg yandex.AccountConfig
	if err := api.ConvertAuth(authCfg, &pcfg); err != nil {
		return nil, errors.Wrapf(err, "failed to convert auth config to yandex.AccountConfig")
	}
	if pcfg.FolderID == "" {
		return nil, errors.Errorf("yandex provider requires folderId: every YC resource is created in a folder")
	}

	args := &sdkYandex.ProviderArgs{
		CloudId:  sdk.StringPtr(pcfg.CloudID),
		FolderId: sdk.StringPtr(pcfg.FolderID),
		RegionId: sdk.StringPtr(pcfg.EffectiveRegion()),
		Zone:     sdk.StringPtr(pcfg.EffectiveZone()),
	}

	// ServiceAccountKeyFile takes either a path or the key document itself, and we
	// always have the document (SC resolves `${auth:...}` to the value, never to a
	// path). Left empty when unset so the provider's own chain can fall back to
	// YC_TOKEN / an instance service account — the local-dev and inside-VM cases.
	//
	// secretStringPtr, never sdk.StringPtr: the document holds the private key, and
	// an unmarked provider property is printed verbatim in Pulumi's summary. See
	// credentials.go.
	if pcfg.ServiceAccountKey != "" {
		args.ServiceAccountKeyFile = secretStringPtr(pcfg.ServiceAccountKey)
	}

	// The static pair is a *separate* credential from the service-account key (see
	// yandex.AccountConfig). It is what the SigV4-compatible services need, and
	// setting it on the provider means Object Storage and Message Queue resources
	// don't each have to carry their own keys.
	if pcfg.AccessKey != "" {
		args.StorageAccessKey = sdk.StringPtr(pcfg.AccessKey)
		args.StorageSecretKey = secretStringPtr(pcfg.SecretAccessKey)
		args.YmqAccessKey = sdk.StringPtr(pcfg.AccessKey)
		args.YmqSecretKey = secretStringPtr(pcfg.SecretAccessKey)
	}

	provider, err := sdkYandex.NewProvider(ctx, input.ToResName(input.Descriptor.Name), args)
	return &api.ResourceOutput{
		Ref: provider,
	}, err
}

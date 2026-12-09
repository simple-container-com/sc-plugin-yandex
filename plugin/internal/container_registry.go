// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"encoding/json"
	"fmt"

	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	sdkYandex "github.com/simple-container-com/pulumi-yandex/sdk/go/yandex"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// ContainerRegistryOutput is what the parent stack exports for a registry.
type ContainerRegistryOutput struct {
	Registry       *sdkYandex.ContainerRegistry
	ServiceAccount *sdkYandex.IamServiceAccount
	AccessKey      *sdkYandex.IamServiceAccountStaticAccessKey
	RoleBinding    *sdkYandex.ResourcemanagerFolderIamMember

	// AuthorizedKey is the push identity's `docker login` credential, and
	// PullServiceAccount/PullAuthorizedKey the narrower one a cluster pulls with.
	// The pull pair is nil when the registry's own role is already the puller.
	AuthorizedKey      *sdkYandex.IamServiceAccountKey
	PullServiceAccount *sdkYandex.IamServiceAccount
	PullAuthorizedKey  *sdkYandex.IamServiceAccountKey
}

// The login contract this resource publishes for a consumer that references it by
// name (core's k3s-cloudrun `registryResource`). Core reads these under the
// descriptor name spelled with ToResName, so they are keyed on the DESCRIPTOR name,
// not on `name:` — an operator override of the YC-side registry name must not move
// the exports the consumer looks for. The spelling is pinned by a test and mirrors
// ToRegistry*Export in simple-container-com/api pkg/clouds/pulumi/kubernetes/names.go.
const (
	exportRegistryURL          = "%s-registry-url"
	exportRegistryUsername     = "%s-registry-username"
	exportRegistryPassword     = "%s-registry-password"
	exportRegistryPullUsername = "%s-registry-pull-username"
	exportRegistryPullPassword = "%s-registry-pull-password"
)

// pullRole is the folder role the cluster-side identity gets: it can read images but
// cannot overwrite them, so a compromised cluster cannot replace what it runs.
const pullRole = "container-registry.images.puller"

// authorizedKeyDocument assembles the JSON document `docker login -u json_key`
// expects as the password. The Pulumi provider returns the pieces separately (key
// id from the resource id, PEM private key and public key as attributes), and YC's
// `iam key create --output` file has this exact shape.
func authorizedKeyDocument(keyID, serviceAccountID, createdAt, algorithm, publicKey, privateKey string) (string, error) {
	if algorithm == "" {
		// The provider's default when keyAlgorithm is not set.
		algorithm = "RSA_2048"
	}
	doc, err := json.Marshal(struct {
		ID               string `json:"id"`
		ServiceAccountID string `json:"service_account_id"`
		CreatedAt        string `json:"created_at"`
		KeyAlgorithm     string `json:"key_algorithm"`
		PublicKey        string `json:"public_key"`
		PrivateKey       string `json:"private_key"`
	}{keyID, serviceAccountID, createdAt, algorithm, publicKey, privateKey})
	if err != nil {
		return "", errors.Wrap(err, "failed to marshal authorized key document")
	}
	return string(doc), nil
}

// authorizedKeyFor creates an authorized key for sa and returns it with the
// assembled `docker login` password as a secret output.
func authorizedKeyFor(ctx *sdk.Context, name string, sa *sdkYandex.IamServiceAccount, dependsOn sdk.Resource, description string, opts []sdk.ResourceOption) (*sdkYandex.IamServiceAccountKey, sdk.StringOutput, error) {
	key, err := sdkYandex.NewIamServiceAccountKey(ctx, name, &sdkYandex.IamServiceAccountKeyArgs{
		ServiceAccountId: sa.ID().ToStringOutput(),
		Description:      sdk.String(description),
	}, append(opts, sdk.DependsOn([]sdk.Resource{dependsOn}))...)
	if err != nil {
		return nil, sdk.StringOutput{}, errors.Wrapf(err, "failed to create authorized key %q", name)
	}
	doc := sdk.All(key.ID(), key.ServiceAccountId, key.CreatedAt, key.KeyAlgorithm, key.PublicKey, key.PrivateKey).ApplyT(
		func(v []interface{}) (string, error) {
			str := func(i int) string {
				switch x := v[i].(type) {
				case string:
					return x
				case *string:
					if x != nil {
						return *x
					}
				case sdk.ID:
					return string(x)
				}
				return ""
			}
			return authorizedKeyDocument(str(0), str(1), str(2), str(3), str(4), str(5))
		}).(sdk.StringOutput)
	return key, sdk.ToSecret(doc).(sdk.StringOutput), nil
}

// ContainerRegistry provisions a standalone Yandex Container Registry
// together with a dedicated service account and the static key pair a
// consumer signs docker-push/pull with.
//
// Shape mirrors ObjectStorageBucket's: there is no per-registry IAM on
// YC, so authorization is a folder-level role binding (additive, via
// ResourcemanagerFolderIamMember — never ...FolderIamPolicy, which is
// authoritative and would wipe every other binding in the folder).
//
// `cr.yandex/<id>/<repo>` is the pull address: ID() rather than
// RegistryId, for the same reason as `buildAndPushDockerImage` — the
// latter is bridged from a TF field used as both input and output, and
// is not guaranteed populated on a plain create. The resource id of
// yandex_container_registry IS the registry id.
func ContainerRegistry(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	cfg, ok := input.Descriptor.Config.Config.(*yandex.ContainerRegistry)
	if !ok {
		return nil, errors.Errorf("failed to cast config to yandex.ContainerRegistry for %q", input.Descriptor.Type)
	}
	if params.Provider == nil {
		return nil, errors.Errorf("provider must not be nil for container-registry %q in stack %q", input.Descriptor.Name, stack.Name)
	}
	// Rehydrate the account config out of `credentials: "${auth:yc}"`,
	// exactly as Provider / ObjectStorageBucket do. See bucket.go for
	// the 2026-09-26 live-catch: SC resolves `${auth:...}` into the
	// Credentials blob but not into the sibling fields.
	if err := api.ConvertAuth(cfg, &cfg.AccountConfig); err != nil {
		return nil, errors.Wrapf(err, "failed to convert auth config to yandex.AccountConfig for container-registry %q", input.Descriptor.Name)
	}
	if cfg.FolderID == "" {
		return nil, errors.Errorf("folderId must be set for container-registry %q in stack %q", input.Descriptor.Name, stack.Name)
	}

	registryName := input.ToResName(lo.If(cfg.Name == "", input.Descriptor.Name).Else(cfg.Name))
	if err := validateYcResourceName(registryName); err != nil {
		return nil, errors.Wrapf(err, "invalid container-registry name for stack %q", stack.Name)
	}

	opts := []sdk.ResourceOption{sdk.Provider(params.Provider)}

	params.Log.Info(ctx.Context(), "configure yandex container registry %q for stack %q...", registryName, stack.Name)
	registry, err := sdkYandex.NewContainerRegistry(ctx, registryName, &sdkYandex.ContainerRegistryArgs{
		Name:     sdk.String(registryName),
		FolderId: sdk.String(cfg.FolderID),
	}, opts...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create container registry %q for stack %q", registryName, stack.Name)
	}

	// Service account + folder role + static key, same shape as bucket.
	// The role binding goes before the static key: the static key gives
	// access to the registry through that role, and YC's IAM is
	// eventually consistent enough that ordering matters.
	sa, err := sdkYandex.NewIamServiceAccount(ctx, fmt.Sprintf("%s-sa", registryName), &sdkYandex.IamServiceAccountArgs{
		Name:        sdk.String(fmt.Sprintf("%s-sa", registryName)),
		FolderId:    sdk.String(cfg.FolderID),
		Description: sdk.String(fmt.Sprintf("service account for container-registry %s (stack %s)", registryName, stack.Name)),
	}, append(opts, sdk.DependsOn([]sdk.Resource{registry}))...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create service account for container-registry %q", registryName)
	}

	roleBinding, err := sdkYandex.NewResourcemanagerFolderIamMember(ctx, fmt.Sprintf("%s-role", registryName), &sdkYandex.ResourcemanagerFolderIamMemberArgs{
		FolderId: sdk.String(cfg.FolderID),
		Role:     sdk.String(cfg.EffectiveRole()),
		Member:   sa.ID().ToStringOutput().ApplyT(func(id string) string { return fmt.Sprintf("serviceAccount:%s", id) }).(sdk.StringOutput),
	}, append(opts, sdk.DependsOn([]sdk.Resource{sa}))...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to bind role %q for container-registry %q", cfg.EffectiveRole(), registryName)
	}

	accessKey, err := sdkYandex.NewIamServiceAccountStaticAccessKey(ctx, fmt.Sprintf("%s-key", registryName), &sdkYandex.IamServiceAccountStaticAccessKeyArgs{
		ServiceAccountId: sa.ID().ToStringOutput(),
		Description:      sdk.String(fmt.Sprintf("static key for container-registry %s", registryName)),
	}, append(opts, sdk.DependsOn([]sdk.Resource{roleBinding}))...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create static key for container-registry %q", registryName)
	}

	// Push identity: an authorized key, which is what `docker login cr.yandex`
	// accepts. The static access key above signs S3-compatible requests only.
	authKey, authDoc, err := authorizedKeyFor(ctx, fmt.Sprintf("%s-authkey", registryName), sa, roleBinding,
		fmt.Sprintf("authorized key (docker login) for container-registry %s", registryName), opts)
	if err != nil {
		return nil, err
	}

	// Pull identity for a cluster's imagePullSecret: its own service account bound to
	// the puller role, so the credential that lives in the cluster cannot push. Skipped
	// when the registry's own role is already the puller — then there is nothing
	// narrower to hand out.
	var pullSA *sdkYandex.IamServiceAccount
	var pullKey *sdkYandex.IamServiceAccountKey
	var pullDoc sdk.StringOutput
	if cfg.EffectiveRole() != pullRole {
		pullSA, err = sdkYandex.NewIamServiceAccount(ctx, fmt.Sprintf("%s-pull-sa", registryName), &sdkYandex.IamServiceAccountArgs{
			Name:        sdk.String(fmt.Sprintf("%s-pull-sa", registryName)),
			FolderId:    sdk.String(cfg.FolderID),
			Description: sdk.String(fmt.Sprintf("pull-only service account for container-registry %s (stack %s)", registryName, stack.Name)),
		}, append(opts, sdk.DependsOn([]sdk.Resource{registry}))...)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create pull service account for container-registry %q", registryName)
		}
		pullBinding, err := sdkYandex.NewResourcemanagerFolderIamMember(ctx, fmt.Sprintf("%s-pull-role", registryName), &sdkYandex.ResourcemanagerFolderIamMemberArgs{
			FolderId: sdk.String(cfg.FolderID),
			Role:     sdk.String(pullRole),
			Member:   pullSA.ID().ToStringOutput().ApplyT(func(id string) string { return fmt.Sprintf("serviceAccount:%s", id) }).(sdk.StringOutput),
		}, append(opts, sdk.DependsOn([]sdk.Resource{pullSA}))...)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to bind role %q for container-registry %q", pullRole, registryName)
		}
		pullKey, pullDoc, err = authorizedKeyFor(ctx, fmt.Sprintf("%s-pull-authkey", registryName), pullSA, pullBinding,
			fmt.Sprintf("authorized key (docker login, pull only) for container-registry %s", registryName), opts)
		if err != nil {
			return nil, err
		}
	}

	// The login contract for a consumer referencing this resource by name. Keyed on the
	// descriptor name (see the const block above).
	contractName := input.ToResName(input.Descriptor.Name)
	ctx.Export(fmt.Sprintf(exportRegistryURL, contractName),
		registry.ID().ToStringOutput().ApplyT(func(id string) string {
			return fmt.Sprintf("%s/%s", ContainerRegistryHost, id)
		}).(sdk.StringOutput))
	ctx.Export(fmt.Sprintf(exportRegistryUsername, contractName), sdk.String(ContainerRegistryUsername))
	ctx.Export(fmt.Sprintf(exportRegistryPassword, contractName), authDoc)
	if pullSA != nil {
		ctx.Export(fmt.Sprintf(exportRegistryPullUsername, contractName), sdk.String(ContainerRegistryUsername))
		ctx.Export(fmt.Sprintf(exportRegistryPullPassword, contractName), pullDoc)
	}

	// Export the registry id (= the `cr.yandex/<id>/...` path segment)
	// so a `uses:` consumer can reference it without a second lookup.
	// Name scheme mirrors ObjectStorageBucket's outputs.
	ctx.Export(fmt.Sprintf("%s-container-registry-id", registryName), registry.ID().ToStringOutput())
	ctx.Export(fmt.Sprintf("%s-container-registry-host", registryName),
		registry.ID().ToStringOutput().ApplyT(func(id string) string {
			return fmt.Sprintf("%s/%s", ContainerRegistryHost, id)
		}).(sdk.StringOutput))

	return &api.ResourceOutput{
		Ref: &ContainerRegistryOutput{
			Registry:       registry,
			ServiceAccount: sa,
			AccessKey:      accessKey,
			RoleBinding:    roleBinding,

			AuthorizedKey:      authKey,
			PullServiceAccount: pullSA,
			PullAuthorizedKey:  pullKey,
		},
	}, nil
}

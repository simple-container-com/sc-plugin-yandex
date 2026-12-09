// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

const tokenContainerRegistry = "yandex:index/containerRegistry:ContainerRegistry"

func baseContainerRegistryConfig() *yandex.ContainerRegistry {
	return &yandex.ContainerRegistry{
		AccountConfig: yandex.AccountConfig{
			CloudID:  "test-cloud",
			FolderID: "test-folder",
		},
	}
}

func containerRegistryResourceInput(cfg *yandex.ContainerRegistry) api.ResourceInput {
	return api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type:   yandex.ResourceTypeYandexContainerRegistry,
			Name:   "images",
			Config: api.Config{Config: cfg},
		},
		StackParams: &api.StackParams{Environment: "test"},
	}
}

func provisionContainerRegistry(cfg *yandex.ContainerRegistry, mocks *bucketMocks) error {
	return pulumi.RunErr(func(ctx *pulumi.Context) error {
		params, err := bucketProvisionParams(ctx)
		if err != nil {
			return err
		}
		_, err = ContainerRegistry(ctx, api.Stack{Name: "test-stack"}, containerRegistryResourceInput(cfg), params)
		return err
	}, pulumi.WithMocks("project", "stack", mocks))
}

// A registry is useless without an identity that can push/pull. Pin the
// full resource set so a refactor that quietly drops one gets caught —
// same shape as TestObjectStorageBucket_ProvisionsIdentityAlongsideBucket.
func TestContainerRegistry_ProvisionsIdentityAlongsideRegistry(t *testing.T) {
	RegisterTestingT(t)

	mocks := newBucketMocks()
	Expect(provisionContainerRegistry(baseContainerRegistryConfig(), mocks)).To(BeNil())

	Expect(mocks.countOf(tokenContainerRegistry)).To(Equal(1))
	// Push identity plus the pull-only identity a cluster's imagePullSecret uses.
	Expect(mocks.countOf("yandex:index/iamServiceAccount:IamServiceAccount")).To(Equal(2))
	Expect(mocks.countOf("yandex:index/iamServiceAccountKey:IamServiceAccountKey")).To(Equal(2))
	Expect(mocks.countOf("yandex:index/iamServiceAccountStaticAccessKey:IamServiceAccountStaticAccessKey")).To(Equal(1))

	// Additive binding, never authoritative: FolderIamPolicy would wipe
	// every other binding in the folder.
	Expect(mocks.countOf("yandex:index/resourcemanagerFolderIamMember:ResourcemanagerFolderIamMember")).To(Equal(2))
	Expect(mocks.countOf("yandex:index/resourcemanagerFolderIamPolicy:ResourcemanagerFolderIamPolicy")).To(Equal(0))

	registry := mocks.inputsOf(tokenContainerRegistry)
	Expect(registry["name"].StringValue()).To(Equal("images--test"))
	Expect(registry["folderId"].StringValue()).To(Equal("test-folder"))

	Expect(roleInputs(mocks)).To(ConsistOf(yandex.DefaultContainerRegistryRole, pullRole))
}

func roleInputs(mocks *bucketMocks) []string {
	mocks.mu.Lock()
	defer mocks.mu.Unlock()
	var roles []string
	for _, a := range mocks.created {
		if a.TypeToken == "yandex:index/resourcemanagerFolderIamMember:ResourcemanagerFolderIamMember" {
			roles = append(roles, a.Inputs["role"].StringValue())
		}
	}
	return roles
}

func runContainerRegistry(cfg *yandex.ContainerRegistry) (*bucketMocks, map[string]pulumi.Input, error) {
	mocks := newBucketMocks()
	var exports map[string]pulumi.Input
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		params, err := bucketProvisionParams(ctx)
		if err != nil {
			return err
		}
		if _, err = ContainerRegistry(ctx, api.Stack{Name: "test-stack"}, containerRegistryResourceInput(cfg), params); err != nil {
			return err
		}
		exports = ctx.GetCurrentExportMap()
		return nil
	}, pulumi.WithMocks("project", "stack", mocks))
	return mocks, exports, err
}

// The names are a contract with core's k3s-cloudrun `registryResource`
// (ToRegistry*Export in simple-container-com/api), which lives in another repo and
// is not compiled against this one. Pin the spelling here.
func TestContainerRegistry_ExportsTheLoginContract(t *testing.T) {
	RegisterTestingT(t)

	_, exports, err := runContainerRegistry(baseContainerRegistryConfig())
	Expect(err).To(BeNil())

	// Keyed on the descriptor name ("images") with ToResName's env suffix.
	for _, k := range []string{
		"images--test-registry-url",
		"images--test-registry-username",
		"images--test-registry-password",
		"images--test-registry-pull-username",
		"images--test-registry-pull-password",
	} {
		Expect(exports).To(HaveKey(k))
	}
}

// A `name:` override renames the registry inside YC; the consumer still asks for the
// descriptor name, so the exports must not move with it.
func TestContainerRegistry_ContractIsKeyedOnTheDescriptorNameNotTheOverride(t *testing.T) {
	RegisterTestingT(t)

	cfg := baseContainerRegistryConfig()
	cfg.Name = "shared-images"
	_, exports, err := runContainerRegistry(cfg)
	Expect(err).To(BeNil())
	Expect(exports).To(HaveKey("images--test-registry-url"))
	Expect(exports).ToNot(HaveKey("shared-images--test-registry-url"))
}

// A registry whose own role is the puller has nothing narrower to hand out, so it
// exports no pull pair and core falls back to the push pair (PullCredentials).
func TestContainerRegistry_NoSeparatePullIdentityWhenTheRoleIsAlreadyPull(t *testing.T) {
	RegisterTestingT(t)

	cfg := baseContainerRegistryConfig()
	cfg.Role = pullRole
	mocks, exports, err := runContainerRegistry(cfg)
	Expect(err).To(BeNil())

	Expect(mocks.countOf("yandex:index/iamServiceAccount:IamServiceAccount")).To(Equal(1))
	Expect(exports).To(HaveKey("images--test-registry-password"))
	Expect(exports).ToNot(HaveKey("images--test-registry-pull-username"))
	Expect(exports).ToNot(HaveKey("images--test-registry-pull-password"))
}

// `docker login -u json_key` takes the authorized-key document as the password. The
// provider hands the parts back separately, so the assembly is ours to get right.
func TestAuthorizedKeyDocument_HasTheShapeDockerLoginExpects(t *testing.T) {
	RegisterTestingT(t)

	doc, err := authorizedKeyDocument("key-id", "sa-id", "2026-12-10T00:00:00Z", "", "PUB", "-----BEGIN PRIVATE KEY-----\nx\n-----END PRIVATE KEY-----\n")
	Expect(err).To(BeNil())

	var got map[string]string
	Expect(json.Unmarshal([]byte(doc), &got)).To(Succeed())
	Expect(got).To(HaveKeyWithValue("id", "key-id"))
	Expect(got).To(HaveKeyWithValue("service_account_id", "sa-id"))
	Expect(got).To(HaveKeyWithValue("key_algorithm", "RSA_2048"))
	Expect(got).To(HaveKeyWithValue("public_key", "PUB"))
	Expect(got["private_key"]).To(ContainSubstring("BEGIN PRIVATE KEY"))
}

// Operator overrides for name + role must survive the descriptor flattening.
// `storage.viewer`-like narrowing (push → pull) is why Role is configurable
// at all; this test pins the override wires through.
func TestContainerRegistry_HonoursExplicitNameAndRole(t *testing.T) {
	RegisterTestingT(t)

	cfg := baseContainerRegistryConfig()
	cfg.Name = "shared-images"
	cfg.Role = "container-registry.images.puller"

	mocks := newBucketMocks()
	Expect(provisionContainerRegistry(cfg, mocks)).To(BeNil())

	registry := mocks.inputsOf(tokenContainerRegistry)
	Expect(registry["name"].StringValue()).To(Equal("shared-images--test"))

	// Registry role is already the puller, so no second identity is created.
	Expect(roleInputs(mocks)).To(ConsistOf("container-registry.images.puller"))
}

// A missing folder must surface as an error BEFORE any resource is
// registered — not as a Pulumi apply failure mid-deploy.
func TestContainerRegistry_RejectsMissingFolderBeforeCreatingAnything(t *testing.T) {
	RegisterTestingT(t)

	cfg := baseContainerRegistryConfig()
	cfg.FolderID = ""

	mocks := newBucketMocks()
	err := provisionContainerRegistry(cfg, mocks)
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("folderId must be set"))
	Expect(mocks.countOf(tokenContainerRegistry)).To(Equal(0))
	Expect(mocks.countOf("yandex:index/iamServiceAccount:IamServiceAccount")).To(Equal(0))
}

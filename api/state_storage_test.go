// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
)

func TestStateStorageValidate(t *testing.T) {
	RegisterTestingT(t)

	valid := &StateStorageConfig{
		BucketName: "bunker-sc-state",
		AccountConfig: AccountConfig{
			AccessKey:       "YCAJE...",
			SecretAccessKey: "secret",
		},
	}
	Expect(valid.Validate()).To(Succeed())
	Expect(valid.EffectiveEndpoint()).To(Equal(DefaultStorageEndpoint))
	Expect(valid.EffectiveRegion()).To(Equal(DefaultRegion))
	Expect(valid.IsProvisionEnabled()).To(BeFalse(), "provision must stay opt-in: existing stacks set provision: false")

	Expect((&StateStorageConfig{
		AccountConfig: valid.AccountConfig,
	}).Validate()).To(MatchError(ContainSubstring("bucketName is required")))

	for _, name := range []string{"ab", "Bunker-state", "under_score", "-leading", "trailing-", "double..dot", "a b c", ""} {
		cfg := *valid
		cfg.BucketName = name
		Expect(cfg.Validate()).To(HaveOccurred(), "bucketName %q should be rejected", name)
	}

	noStatic := *valid
	noStatic.AccessKey = ""
	noStatic.SecretAccessKey = ""
	Expect(noStatic.Validate()).To(MatchError(ContainSubstring("static access key pair")))

	badEndpoint := *valid
	badEndpoint.Endpoint = "not a url"
	Expect(badEndpoint.Validate()).To(HaveOccurred())

	customEndpoint := *valid
	customEndpoint.Endpoint = "https://storage.example.test"
	Expect(customEndpoint.Validate()).To(Succeed())
	Expect(customEndpoint.EffectiveEndpoint()).To(Equal("https://storage.example.test"))
}

// TestStateStorageCredentialsSurviveAuthBlob pins the two halves of the config the
// plugin receives. `${auth:yc}` resolves to an opaque blob on AccountConfig, and
// api.ConvertAuth restores ONLY that embedded struct — bucketName/provision/endpoint
// are siblings and come straight off the YAML. InitStateStore therefore converts
// auth into a throwaway AccountConfig and keeps the typed cfg for the rest; a change
// that converted into cfg itself would zero the bucket name and fail later with a
// confusing "bucketName is required".
func TestStateStorageCredentialsSurviveAuthBlob(t *testing.T) {
	RegisterTestingT(t)

	cfg := &StateStorageConfig{
		BucketName: "bunker-sc-state",
		Provision:  true,
		AccountConfig: AccountConfig{
			CloudID:           "cloud",
			FolderID:          "folder",
			AccessKey:         "key",
			SecretAccessKey:   "secret",
			ServiceAccountKey: `{"service_account_id":"aje..."}`,
		},
	}
	blob := cfg.CredentialsValue()
	Expect(blob).To(ContainSubstring(`"accessKey":"key"`))
	Expect(blob).To(ContainSubstring(`"secretAccessKey":"secret"`))
	Expect(blob).ToNot(ContainSubstring("bucketName"), "bucketName is a sibling field, not part of the auth blob")

	restored := &AccountConfig{}
	Expect(json.Unmarshal([]byte(blob), restored)).To(Succeed())
	Expect(restored.AccessKey).To(Equal("key"))
	Expect(restored.SecretAccessKey).To(Equal("secret"))
	Expect(restored.FolderID).To(Equal("folder"))

	// This is the merge InitStateStore relies on.
	Expect(cfg.BucketName).To(Equal("bunker-sc-state"))
	Expect(cfg.Provision).To(BeTrue())
}

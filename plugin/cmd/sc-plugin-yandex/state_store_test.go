// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/simple-container-com/api/pkg/api"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"

	ycApi "github.com/simple-container-com/sc-plugin-yandex/api"
)

// stateStoreRequest builds the RPC the way SC core's sidecar does: the whole
// state-storage block serialised into InputValues, credentials already resolved
// from `${auth:yc}` into the inline fields.
func stateStoreRequest(t *testing.T, cfg ycApi.StateStorageConfig) *scpluginv1.InitStateStoreRequest {
	return &scpluginv1.InitStateStoreRequest{
		Header:         &scpluginv1.RequestHeader{},
		StateStoreType: ycApi.StateStorageTypeYandexObjectStorage,
		Config:         toInputs(t, &cfg),
	}
}

func TestInitStateStore_ProvisionFalseOnlyExportsEnv(t *testing.T) {
	RegisterTestingT(t)

	resp, err := newTestPlugin().InitStateStore(context.Background(), stateStoreRequest(t, ycApi.StateStorageConfig{
		BucketName: "bunker-sc-state",
		AccountConfig: ycApi.AccountConfig{
			AccessKey:       "YCAJEtest",
			SecretAccessKey: "secret",
		},
	}))
	Expect(err).To(BeNil())
	Expect(resp.GetBackendUrl()).To(ContainSubstring("s3://bunker-sc-state?"))
	Expect(resp.GetBackendUrl()).To(ContainSubstring("s3ForcePathStyle=true"))
	Expect(resp.GetEnv()).To(HaveKey("AWS_ACCESS_KEY_ID"))
	Expect(resp.GetEnv()["AWS_ACCESS_KEY_ID"].GetStringValue()).To(Equal("YCAJEtest"))
	Expect(resp.GetEnv()["AWS_ACCESS_KEY_ID"].GetSecret()).To(BeTrue(), "the static key must be marked secret on the wire")
	Expect(resp.GetEnv()["AWS_SECRET_ACCESS_KEY"].GetSecret()).To(BeTrue())
	Expect(resp.GetEnv()["AWS_REGION"].GetStringValue()).To(Equal(ycApi.DefaultRegion))
}

func TestInitStateStore_ProvisionTrueCreatesBucket(t *testing.T) {
	RegisterTestingT(t)

	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		puts = append(puts, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := newTestPlugin().InitStateStore(context.Background(), stateStoreRequest(t, ycApi.StateStorageConfig{
		BucketName: "bunker-sc-state",
		Provision:  true,
		Endpoint:   srv.URL,
		AccountConfig: ycApi.AccountConfig{
			AccessKey:       "YCAJEtest",
			SecretAccessKey: "secret",
		},
	}))
	Expect(err).To(BeNil())
	Expect(puts).To(Equal([]string{"PUT /bunker-sc-state", "PUT /bunker-sc-state?versioning="}))
	// The endpoint override must reach the backend URL too, otherwise Pulumi would
	// open the real Yandex bucket while provisioning happened elsewhere.
	Expect(resp.GetBackendUrl()).To(ContainSubstring("endpoint="))
}

func TestInitStateStore_RejectsConfigBeforeAnyNetworkCall(t *testing.T) {
	RegisterTestingT(t)

	_, err := newTestPlugin().InitStateStore(context.Background(), stateStoreRequest(t, ycApi.StateStorageConfig{
		BucketName: "bunker-sc-state",
		Provision:  true,
		Endpoint:   "http://127.0.0.1:1", // nothing listens here; validation must fail first
	}))
	Expect(err).To(MatchError(ContainSubstring("static access key pair")))
}

// `credentials: "${auth:yc}"` reaches the plugin as an opaque JSON blob with the
// inline key fields empty; the static pair must be unpacked from it before both
// validation and provisioning.
func TestInitStateStore_CredentialsFromAuthBlob(t *testing.T) {
	RegisterTestingT(t)

	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		puts = append(puts, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := newTestPlugin().InitStateStore(context.Background(), stateStoreRequest(t, ycApi.StateStorageConfig{
		BucketName: "bunker-sc-state",
		Provision:  true,
		Endpoint:   srv.URL,
		AccountConfig: ycApi.AccountConfig{
			Credentials: api.Credentials{
				Credentials: `{"folderId":"b1gri0iist5rrf4lbn19","accessKey":"YCAJEblob","secretAccessKey":"blobsecret","region":"ru-central1"}`,
			},
		},
	}))
	Expect(err).To(BeNil())
	Expect(puts).To(Equal([]string{"PUT /bunker-sc-state", "PUT /bunker-sc-state?versioning="}))
	Expect(resp.GetEnv()["AWS_ACCESS_KEY_ID"].GetStringValue()).To(Equal("YCAJEblob"))
	Expect(resp.GetEnv()["AWS_SECRET_ACCESS_KEY"].GetStringValue()).To(Equal("blobsecret"))
	Expect(resp.GetBackendUrl()).To(ContainSubstring("s3://bunker-sc-state?"))
}

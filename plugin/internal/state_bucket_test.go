// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api/logger"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// fakeStateBucketClient records the calls ensureStateBucket makes and answers from
// a script, so the idempotency and retry behaviour is tested without a network.
type fakeStateBucketClient struct {
	headResults []headResult
	calls       []string
	createErr   error
	versionErr  error
}

type headResult struct {
	exists bool
	err    error
}

func (f *fakeStateBucketClient) bucketExists(_ context.Context, bucket string) (bool, error) {
	f.calls = append(f.calls, "head:"+bucket)
	if len(f.headResults) == 0 {
		return false, errors.New("no scripted head result")
	}
	result := f.headResults[0]
	f.headResults = f.headResults[1:]
	return result.exists, result.err
}

func (f *fakeStateBucketClient) createBucket(_ context.Context, bucket string) error {
	f.calls = append(f.calls, "create:"+bucket)
	return f.createErr
}

func (f *fakeStateBucketClient) enableVersioning(_ context.Context, bucket string) error {
	f.calls = append(f.calls, "version:"+bucket)
	return f.versionErr
}

func testStateBucketConfig() *yandex.StateStorageConfig {
	return &yandex.StateStorageConfig{
		BucketName: "bunker-sc-state",
		Provision:  true,
		AccountConfig: yandex.AccountConfig{
			AccessKey:       "YCAJEtest",
			SecretAccessKey: "secret",
		},
	}
}

func TestEnsureStateBucket_ReusesExistingBucket(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeStateBucketClient{headResults: []headResult{{exists: true}}}
	Expect(ensureStateBucket(context.Background(), testStateBucketConfig(), logger.New(), client)).To(Succeed())
	// Re-running provision must not write anything: an existing bucket keeps the
	// operator's settings, and no PUT means no chance of clobbering them.
	Expect(client.calls).To(Equal([]string{"head:bunker-sc-state"}))
}

func TestEnsureStateBucket_CreatesAndVersions(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeStateBucketClient{headResults: []headResult{{exists: false}}}
	Expect(ensureStateBucket(context.Background(), testStateBucketConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{
		"head:bunker-sc-state",
		"create:bunker-sc-state",
		"version:bunker-sc-state",
	}))
}

func TestEnsureStateBucket_VersioningFailureSaysBucketExists(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeStateBucketClient{
		headResults: []headResult{{exists: false}},
		versionErr:  errors.New("boom"),
	}
	err := ensureStateBucket(context.Background(), testStateBucketConfig(), logger.New(), client)
	// The create already happened. Reporting a bare error would invite a retry that
	// then takes the `exists` branch and silently skips versioning.
	Expect(err).To(MatchError(ContainSubstring("was created but versioning could not be enabled")))
}

func TestEnsureStateBucket_RetriesThenGivesUp(t *testing.T) {
	RegisterTestingT(t)

	client := &fakeStateBucketClient{}
	for i := 0; i < stateBucketAttempts; i++ {
		client.headResults = append(client.headResults, headResult{err: errors.New("403 Forbidden")})
	}
	start := time.Now()
	err := ensureStateBucket(context.Background(), testStateBucketConfig(), logger.New(), client)
	Expect(err).To(MatchError(And(
		ContainSubstring("after 6 attempts"),
		ContainSubstring("storage.editor"),
	)))
	Expect(client.calls).To(HaveLen(stateBucketAttempts))
	Expect(time.Since(start)).To(BeNumerically(">=", time.Duration(stateBucketAttempts-1)*stateBucketRetryDelay))
}

func TestEnsureStateBucket_RecoversAfterIAMPropagation(t *testing.T) {
	RegisterTestingT(t)

	// The motivating live case: the operator granted storage.editor seconds ago, the
	// first HEAD is refused, the next one succeeds and the bucket is created.
	client := &fakeStateBucketClient{headResults: []headResult{
		{err: errors.New("403 Forbidden")},
		{exists: false},
	}}
	Expect(ensureStateBucket(context.Background(), testStateBucketConfig(), logger.New(), client)).To(Succeed())
	Expect(client.calls).To(Equal([]string{
		"head:bunker-sc-state",
		"head:bunker-sc-state",
		"create:bunker-sc-state",
		"version:bunker-sc-state",
	}))
}

func TestEnsureStateBucket_ContextCancelledWhileWaiting(t *testing.T) {
	RegisterTestingT(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &fakeStateBucketClient{headResults: []headResult{{err: errors.New("403 Forbidden")}}}
	err := ensureStateBucket(ctx, testStateBucketConfig(), logger.New(), client)
	Expect(err).To(MatchError(ContainSubstring("giving up on state bucket")))
	Expect(client.calls).To(HaveLen(1), "a cancelled context must not burn the remaining retries")
}

// TestS3StateBucketClient_SignsAndProvisions drives the real HTTP client against a
// test server that re-derives the SigV4 signature from the request itself. The
// server is NOT the same code as the client on both sides of the assertion: it
// rebuilds the canonical request from the wire bytes, so a signer that hashed the
// wrong path, query or payload fails even though both sides "agree" in a mock.
func TestS3StateBucketClient_SignsAndProvisions(t *testing.T) {
	RegisterTestingT(t)

	secret := "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	var sawCreate, sawVersioning bool
	var lastAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readAll(r)
		payloadHash := sha256Hex(body)
		Expect(r.Header.Get("X-Amz-Content-Sha256")).To(Equal(payloadHash), "signed payload hash must match the body sent")

		auth := r.Header.Get("Authorization")
		lastAuth = auth
		Expect(auth).To(HavePrefix("AWS4-HMAC-SHA256 Credential=YCAJEtest/"))
		Expect(auth).To(ContainSubstring("SignedHeaders=host;x-amz-content-sha256;x-amz-date"))

		// Recompute the signature independently of the client's signer.
		amzDate, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		Expect(err).To(BeNil())
		canonicalHeaders := "host:" + r.Host + "\n" +
			"x-amz-content-sha256:" + payloadHash + "\n" +
			"x-amz-date:" + r.Header.Get("X-Amz-Date") + "\n"
		canonicalRequest := strings.Join([]string{
			r.Method,
			r.URL.EscapedPath(),
			canonicalQueryFromRaw(r.URL.RawQuery),
			canonicalHeaders,
			"host;x-amz-content-sha256;x-amz-date",
			payloadHash,
		}, "\n")
		dateStamp := amzDate.Format("20060102")
		scope := strings.Join([]string{dateStamp, yandex.DefaultRegion, "s3", "aws4_request"}, "/")
		stringToSign := strings.Join([]string{
			"AWS4-HMAC-SHA256",
			r.Header.Get("X-Amz-Date"),
			scope,
			sha256Hex([]byte(canonicalRequest)),
		}, "\n")
		expected := hexEncode(hmacSHA256(signingKey(secret, dateStamp, yandex.DefaultRegion, "s3"), []byte(stringToSign)))
		Expect(auth).To(HaveSuffix("Signature="+expected), "signature mismatch for %s %s", r.Method, r.URL)

		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && r.URL.RawQuery == "versioning=":
			sawVersioning = true
			Expect(string(body)).To(ContainSubstring("<Status>Enabled</Status>"))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut:
			sawCreate = true
			Expect(r.URL.Path).To(Equal("/bunker-sc-state"), "path-style addressing, not virtual-hosted")
			Expect(body).To(BeEmpty(), "YC rejects an AWS-style LocationConstraint body")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cfg := testStateBucketConfig()
	cfg.SecretAccessKey = secret
	cfg.Endpoint = srv.URL
	client, err := newStateBucketS3Client(cfg)
	Expect(err).To(BeNil())
	Expect(ensureStateBucket(context.Background(), cfg, logger.New(), client)).To(Succeed())
	Expect(sawCreate).To(BeTrue())
	Expect(sawVersioning).To(BeTrue())
	Expect(lastAuth).To(ContainSubstring("/s3/aws4_request"))
}

func TestS3StateBucketClient_ForbiddenIsNotNotFound(t *testing.T) {
	RegisterTestingT(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
	}))
	defer srv.Close()

	cfg := testStateBucketConfig()
	cfg.Endpoint = srv.URL
	client, err := newStateBucketS3Client(cfg)
	Expect(err).To(BeNil())
	// A 403 must never be treated as "bucket absent": that would make SC create
	// (or try to write state into) a bucket belonging to another account.
	exists, err := client.bucketExists(context.Background(), cfg.BucketName)
	Expect(err).To(MatchError(And(ContainSubstring("HTTP 403"), ContainSubstring("bucket names are global"))))
	Expect(exists).To(BeFalse())
}

func TestS3StateBucketClient_ExistingBucketSkipsCreate(t *testing.T) {
	RegisterTestingT(t)

	var puts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := testStateBucketConfig()
	cfg.Endpoint = srv.URL
	Expect(ProvisionStateBucket(context.Background(), cfg, logger.New())).To(Succeed())
	Expect(puts).To(Equal(0), "an existing bucket must not be re-created or re-configured")
}

// canonicalQueryFromRaw re-encodes the raw query the server received, so the test
// does not inherit the client's own canonicalisation of url.Values.
func canonicalQueryFromRaw(raw string) string {
	values, err := url.ParseQuery(raw)
	Expect(err).To(BeNil())
	return canonicalQuery(values)
}

func readAll(r *http.Request) []byte {
	defer func() { _ = r.Body.Close() }()
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out
		}
	}
}

func hexEncode(data []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(data)*2)
	for _, b := range data {
		out = append(out, digits[b>>4], digits[b&0xf])
	}
	return string(out)
}

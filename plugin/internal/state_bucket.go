// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package yandex

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api/logger"

	yandex "github.com/simple-container-com/sc-plugin-yandex/api"
)

// This file provisions the bucket a `yc-object-storage` state backend points at.
//
// It is a direct S3 client, not a Pulumi program, because the bucket cannot be a
// resource in the state it exists to hold: SC core calls InitStateStore BEFORE
// `diy.Login` (login.go), so there is no workspace and no engine yet. That ordering
// is also why the AWS plugin does not auto-provision either — `s3-bucket`'s
// InitStateStore only exports credentials.
//
// The surface needed is three requests (HEAD/PUT bucket, PUT bucket-versioning) on
// one endpoint with one credential pair, so the SigV4 signing is implemented here
// instead of vendoring the AWS SDK: an SDK in the plugin binary costs megabytes and
// a second credential chain to argue about, and none of it is reused elsewhere.
//
// No SDK, no Pulumi, no IAM. Creating a bucket in Yandex Object Storage is an
// S3-level operation (`PutBucket`); the service account only needs `storage.editor`
// (or the narrower `storage.admin`) on the folder, granted out of band by whoever
// owns the folder. IAM propagation is handled by the retry loop below.

// stateBucketTimeout bounds one HTTP round trip. The overall provisioning attempt
// is bounded by the retry budget, not by this.
const stateBucketTimeout = 30 * time.Second

// stateBucketAttempts is how many times a failed create is retried. YC IAM role
// grants take tens of seconds to become effective on a freshly bound service
// account, and the operator who just granted `storage.editor` in the console runs
// `sc provision` immediately. Without retries that first run fails with 403 and
// reads like a bug in SC rather than a propagation delay.
const (
	stateBucketAttempts    = 6
	stateBucketRetryDelay  = 5 * time.Second
	stateBucketIAMRoleHint = "the service account needs `storage.editor` (or `storage.admin`) on the folder; " +
		"if you granted it just now this is likely IAM propagation, which is why the attempt is retried"
)

// stateBucketClient is the narrow seam tests replace: three calls, no AWS types.
type stateBucketClient interface {
	bucketExists(ctx context.Context, bucket string) (bool, error)
	createBucket(ctx context.Context, bucket string) error
	enableVersioning(ctx context.Context, bucket string) error
}

// ensureStateBucket makes the bucket named in cfg exist, idempotently.
//
// Outcomes, in the order they are decided:
//   - already there and owned by these credentials: HEAD 200 → no writes at all.
//   - not there: HEAD 404 → create, then enable versioning.
//   - owned by someone else: HEAD 403 → error, with an explicit message. Never
//     create, never write: a 403 on HEAD is the only signal S3 gives that the name
//     is taken by another account, and proceeding would put Pulumi state in a bucket
//     SC does not control.
//   - anything else (401, 5xx, network): retry, then surface the last error.
//
// Versioning is enabled on create and left alone afterwards. It is what makes a
// clobbered or deleted `.pulumi/stacks/...json` recoverable, and it is the one
// property worth turning on by default for a state bucket. It is intentionally NOT
// reconciled on subsequent runs: turning it off would have to be an operator
// decision, not a side effect of a deploy.
func ensureStateBucket(ctx context.Context, cfg *yandex.StateStorageConfig, log logger.Logger, client stateBucketClient) error {
	for attempt := 1; ; attempt++ {
		exists, err := client.bucketExists(ctx, cfg.BucketName)
		if err == nil {
			if exists {
				log.Info(ctx, "state bucket %q already exists, reusing it", cfg.BucketName)
				return nil
			}
			log.Info(ctx, "creating state bucket %q at %s", cfg.BucketName, cfg.EffectiveEndpoint())
			if err := client.createBucket(ctx, cfg.BucketName); err != nil {
				return err
			}
			if err := client.enableVersioning(ctx, cfg.BucketName); err != nil {
				// The bucket now exists. A retry would take the `exists` branch and
				// return nil with versioning unset, so say so rather than pretending
				// nothing was created.
				return errors.Wrapf(err, "bucket %q was created but versioning could not be enabled; re-run with provision: false after enabling it, or delete the bucket and retry", cfg.BucketName)
			}
			log.Info(ctx, "state bucket %q created with versioning enabled", cfg.BucketName)
			return nil
		}

		if attempt >= stateBucketAttempts {
			return errors.Wrapf(err, "could not check state bucket %q after %d attempts; %s", cfg.BucketName, attempt, stateBucketIAMRoleHint)
		}
		log.Info(ctx, "state bucket %q not reachable yet (attempt %d/%d): %v; retrying in %s", cfg.BucketName, attempt, stateBucketAttempts, err, stateBucketRetryDelay)
		select {
		case <-ctx.Done():
			return errors.Wrapf(ctx.Err(), "giving up on state bucket %q", cfg.BucketName)
		case <-time.After(stateBucketRetryDelay):
		}
	}
}

// stateBucketLock serialises provisioning within one plugin process. `sc provision`
// reads every stack in a parent, so several InitStateStore calls for the same bucket
// can be in flight at once; two concurrent PutBucket calls are harmless on the
// service side but produce a confusing "BucketAlreadyOwnedByYou" on the loser.
var stateBucketLock sync.Mutex

// ProvisionStateBucket is the entry point the plugin's InitStateStore RPC calls when
// the config carries `provision: true`. The client is built from the static key pair
// in cfg; tests substitute it through provisionStateBucketWith.
func ProvisionStateBucket(ctx context.Context, cfg *yandex.StateStorageConfig, log logger.Logger) error {
	client, err := newStateBucketS3Client(cfg)
	if err != nil {
		return err
	}
	return provisionStateBucketWith(ctx, cfg, log, client)
}

func provisionStateBucketWith(ctx context.Context, cfg *yandex.StateStorageConfig, log logger.Logger, client stateBucketClient) error {
	stateBucketLock.Lock()
	defer stateBucketLock.Unlock()
	return ensureStateBucket(ctx, cfg, log, client)
}

// --- S3 wire protocol, AWS Signature Version 4 ---

// s3StateBucketClient signs requests with the static key pair. Path-style
// addressing throughout: YC does not serve a virtual-hosted subdomain for every
// bucket name, which is the same reason StateStorageConfig.StorageUrl sets
// s3ForcePathStyle=true.
type s3StateBucketClient struct {
	httpClient *http.Client
	endpoint   *url.URL
	region     string
	accessKey  string
	secretKey  string
	// now is the signing clock. Fixed in tests so signatures are reproducible.
	now func() time.Time
}

func newStateBucketS3Client(cfg *yandex.StateStorageConfig) (*s3StateBucketClient, error) {
	endpoint, err := url.Parse(cfg.EffectiveEndpoint())
	if err != nil {
		return nil, errors.Wrapf(err, "parse storage endpoint %q", cfg.EffectiveEndpoint())
	}
	if endpoint.Scheme != "https" && endpoint.Scheme != "http" {
		return nil, errors.Errorf("storage endpoint %q must be http(s)", cfg.EffectiveEndpoint())
	}
	return &s3StateBucketClient{
		httpClient: &http.Client{Timeout: stateBucketTimeout},
		endpoint:   endpoint,
		region:     cfg.EffectiveRegion(),
		accessKey:  cfg.AccessKey,
		secretKey:  cfg.SecretAccessKey,
		now:        time.Now,
	}, nil
}

func (c *s3StateBucketClient) bucketExists(ctx context.Context, bucket string) (bool, error) {
	status, body, err := c.do(ctx, http.MethodHead, bucket, "s3", nil, "")
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound, http.StatusNoContent:
		return false, nil
	case http.StatusForbidden:
		return false, errors.Errorf("access to bucket %q is forbidden (HTTP 403): %s. "+
			"Either the bucket belongs to a different account (bucket names are global) or %s",
			bucket, strings.TrimSpace(string(body)), stateBucketIAMRoleHint)
	default:
		return false, errors.Errorf("HEAD bucket %q returned HTTP %d: %s", bucket, status, strings.TrimSpace(string(body)))
	}
}

func (c *s3StateBucketClient) createBucket(ctx context.Context, bucket string) error {
	// No CreateBucketConfiguration: Yandex Object Storage rejects the AWS
	// LocationConstraint body, and the region is implicit in the endpoint. An empty
	// body is the request the YC docs and every S3 tool send.
	status, body, err := c.do(ctx, http.MethodPut, bucket, "s3", nil, "")
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		return errors.Errorf("create bucket %q returned HTTP %d: %s", bucket, status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *s3StateBucketClient) enableVersioning(ctx context.Context, bucket string) error {
	const body = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`
	status, respBody, err := c.do(ctx, http.MethodPut, bucket, "s3", url.Values{"versioning": {""}}, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		return errors.Errorf("enable versioning on bucket %q returned HTTP %d: %s", bucket, status, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// do signs and sends one request, returning the status and (bounded) response body.
// query values are already unescaped; signing re-encodes them canonically.
func (c *s3StateBucketClient) do(ctx context.Context, method, bucket, service string, query url.Values, body string) (int, []byte, error) {
	payloadHash := sha256Hex([]byte(body))
	reqURL := *c.endpoint
	reqURL.Path = strings.TrimSuffix(c.endpoint.Path, "/") + "/" + bucket
	reqURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), strings.NewReader(body))
	if err != nil {
		return 0, nil, errors.Wrap(err, "build request")
	}
	amzDate := c.now().UTC()
	req.Header.Set("Host", reqURL.Host)
	req.Header.Set("X-Amz-Date", amzDate.Format("20060102T150405Z"))
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if body != "" {
		req.Header.Set("Content-Type", "application/xml")
	}
	c.sign(req, &reqURL, query, payloadHash, amzDate, service)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, errors.Wrapf(err, "%s %s", method, reqURL.Host+"/"+bucket)
	}
	defer func() { _ = resp.Body.Close() }()
	// 1 MiB is far more than any S3 error document; the cap is so a misconfigured
	// endpoint that answers with an endless stream cannot exhaust memory.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, errors.Wrapf(err, "read response of %s %s", method, bucket)
	}
	return resp.StatusCode, respBody, nil
}

// sign implements AWS SigV4 for the request headers this client sets. Only Host,
// X-Amz-Content-Sha256 and X-Amz-Date are signed — Content-Type is deliberately
// left unsigned, which is valid and avoids having to normalise it.
func (c *s3StateBucketClient) sign(req *http.Request, reqURL *url.URL, query url.Values, payloadHash string, amzDate time.Time, service string) {
	signedHeaders := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	sort.Strings(signedHeaders)

	var canonicalHeaders strings.Builder
	for _, h := range signedHeaders {
		value := req.Header.Get(h)
		if h == "host" {
			value = reqURL.Host
		}
		canonicalHeaders.WriteString(h + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}

	canonicalRequest := strings.Join([]string{
		req.Method,
		uriEncodePath(reqURL.Path),
		canonicalQuery(query),
		canonicalHeaders.String(),
		strings.Join(signedHeaders, ";"),
		payloadHash,
	}, "\n")

	dateStamp := amzDate.Format("20060102")
	scope := strings.Join([]string{dateStamp, c.region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate.Format("20060102T150405Z"),
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signature := hex.EncodeToString(hmacSHA256(signingKey(c.secretKey, dateStamp, c.region, service), []byte(stringToSign)))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, strings.Join(signedHeaders, ";"), signature))
}

// canonicalQuery sorts by encoded key then encoded value, as SigV4 requires. Go's
// url.Values.Encode sorts by raw key, which differs once a key needs escaping; the
// sub-resource names used here (`versioning`) never do, but signing the general form
// costs nothing.
func canonicalQuery(query url.Values) string {
	type pair struct{ key, value string }
	pairs := make([]pair, 0, len(query))
	for key, values := range query {
		for _, value := range values {
			pairs = append(pairs, pair{uriEncode(key), uriEncode(value)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].key != pairs[j].key {
			return pairs[i].key < pairs[j].key
		}
		return pairs[i].value < pairs[j].value
	})
	encoded := make([]string, 0, len(pairs))
	for _, p := range pairs {
		encoded = append(encoded, p.key+"="+p.value)
	}
	return strings.Join(encoded, "&")
}

// uriEncodePath encodes each segment but keeps the slashes, per SigV4's rule for S3
// (other services normalise the path; S3 signs it as sent).
func uriEncodePath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = uriEncode(segment)
	}
	return strings.Join(segments, "/")
}

// uriEncode is RFC 3986 unreserved-only percent encoding with uppercase hex, which
// is what AWS's signer produces (and NOT url.QueryEscape, which encodes space as '+').
func uriEncode(value string) string {
	var out strings.Builder
	for _, b := range []byte(value) {
		switch {
		case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9',
			b == '-', b == '_', b == '.', b == '~':
			out.WriteByte(b)
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func signingKey(secretKey, dateStamp, region, service string) []byte {
	date := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	regionKey := hmacSHA256(date, []byte(region))
	serviceKey := hmacSHA256(regionKey, []byte(service))
	return hmacSHA256(serviceKey, []byte("aws4_request"))
}

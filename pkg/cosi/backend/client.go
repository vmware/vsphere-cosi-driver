/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backend

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const requestTimeout = 30 * time.Second

type operation string

const (
	operationCreateBucket     operation = "CreateBucket"
	operationHeadBucket       operation = "HeadBucket"
	operationPutVersioning    operation = "PutBucketVersioning"
	operationDeleteBucket     operation = "DeleteBucket"
	operationCreateUser       operation = "CreateUser"
	operationDeleteUser       operation = "DeleteUser"
	operationGetUserPolicy    operation = "GetUserPolicy"
	operationPutUserPolicy    operation = "PutUserPolicy"
	operationDeleteUserPolicy operation = "DeleteUserPolicy"
	operationListAccessKeys   operation = "ListAccessKeys"
	operationCreateAccessKey  operation = "CreateAccessKey"
	operationDeleteAccessKey  operation = "DeleteAccessKey"
	operationListObjects      operation = "ListObjectsV2"
)

type awsBackend struct {
	cfg  *store.ServiceConfig
	http *http.Client
	iam  *iam.Client
	s3   *s3.Client
}

type provider struct {
	resolver store.ServiceResolver
	mu       sync.Mutex
	backends map[backendKey]cachedBackend
}

// backendKey identifies a cached backend. The project selects a different
// credential on the same ObjectStore, so it is part of the key.
type backendKey struct {
	objectStore string
	project     string
}

type cachedBackend struct {
	backend *awsBackend
}

// NewProvider returns a Provider that caches one SDK-backed ObjectStoreBackend per
// ObjectStore. The cache is replaced when the resolved svc-cosi credential or
// endpoint configuration changes, so rotation is picked up without rebuilding an
// SDK client for every RPC.
func NewProvider(resolver store.ServiceResolver) Provider {
	return &provider{resolver: resolver, backends: make(map[backendKey]cachedBackend)}
}

func (p *provider) ForObjectStore(ctx context.Context, parameters map[string]string) (ObjectStoreBackend, error) {
	cfg, err := p.resolver.Resolve(ctx, parameters)
	if err != nil {
		return nil, err
	}
	key := backendKey{
		objectStore: strings.TrimSpace(parameters[cositypes.ParameterObjectStore]),
		project:     strings.TrimSpace(parameters[cositypes.ParameterProject]),
	}

	p.mu.Lock()
	cached, ok := p.backends[key]
	if ok && sameServiceConfig(cached.backend.cfg, cfg) {
		p.mu.Unlock()
		return cached.backend, nil
	}
	p.mu.Unlock()

	backendInterface, err := NewObjectStoreBackend(cfg)
	if err != nil {
		return nil, err
	}
	backend, ok := backendInterface.(*awsBackend)
	if !ok {
		return backendInterface, nil
	}

	p.mu.Lock()
	// Another request may have populated the cache while this backend was being
	// constructed. Reuse that client and close the unused transport's idle conns.
	if cached, ok := p.backends[key]; ok && sameServiceConfig(cached.backend.cfg, cfg) {
		p.mu.Unlock()
		backend.closeIdleConnections()
		return cached.backend, nil
	}
	old := p.backends[key]
	p.backends[key] = cachedBackend{backend: backend}
	p.mu.Unlock()
	if old.backend != nil {
		old.backend.closeIdleConnections()
	}
	return backend, nil
}

// sameServiceConfig reports whether two resolved credentials are identical, so a
// rotated key, endpoint or CA replaces the cached client. The secret is compared
// in constant time and never hashed or logged.
func sameServiceConfig(a, b *store.ServiceConfig) bool {
	return subtle.ConstantTimeCompare([]byte(a.SecretKey), []byte(b.SecretKey)) == 1 &&
		a.AccessKey == b.AccessKey && a.IAMEndpoint == b.IAMEndpoint &&
		a.S3Endpoint == b.S3Endpoint && a.Region == b.Region && bytes.Equal(a.CA, b.CA)
}

// NewObjectStoreBackend builds an ObjectStoreBackend for the given svc-cosi credential.
func NewObjectStoreBackend(cfg *store.ServiceConfig) (ObjectStoreBackend, error) {
	client, err := newHTTPClient(cfg.CA)
	if err != nil {
		return nil, err
	}
	b := &awsBackend{cfg: cfg, http: client}
	b.iam = iam.NewFromConfig(b.awsConfig(cfg.AccessKey, cfg.SecretKey), func(o *iam.Options) {
		o.BaseEndpoint = aws.String(cfg.IAMEndpoint)
	})
	b.s3 = b.newS3(cfg.AccessKey, cfg.SecretKey)
	return b, nil
}

func (b *awsBackend) closeIdleConnections() {
	if b.http != nil {
		b.http.CloseIdleConnections()
	}
}

func newHTTPClient(ca []byte) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if len(ca) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("%s has no valid PEM certificate", "ca.crt")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport, Timeout: requestTimeout}, nil
}

func (b *awsBackend) awsConfig(accessKey, secretKey string) aws.Config {
	return aws.Config{
		Region:      b.cfg.Region,
		Credentials: credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		HTTPClient:  b.http,
	}
}

// newS3 builds a path-style S3 client for one object store.
func (b *awsBackend) newS3(accessKey, secretKey string) *s3.Client {
	return s3.NewFromConfig(b.awsConfig(accessKey, secretKey), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(b.cfg.S3Endpoint)
		o.UsePathStyle = true
		// Checksums only where an operation requires them.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
}

func (b *awsBackend) S3Endpoint() string { return b.cfg.S3Endpoint }
func (b *awsBackend) Region() string     { return b.cfg.Region }

func (b *awsBackend) CreateBucket(ctx context.Context, bucket string, opts BucketOptions) error {
	if err := b.createBucket(ctx, bucket, opts.ObjectLock); err != nil {
		return err
	}
	if !opts.Versioning {
		return nil
	}
	_, err := b.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket: aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{
			Status: s3types.BucketVersioningStatusEnabled,
		},
	})
	return classify(operationPutVersioning, err)
}

func (b *awsBackend) createBucket(ctx context.Context, bucket string, objectLock bool) error {
	input := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
	if objectLock {
		input.ObjectLockEnabledForBucket = aws.Bool(true)
	}
	if b.cfg.Region != "" && b.cfg.Region != "us-east-1" {
		input.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(b.cfg.Region),
		}
	}

	_, err := b.s3.CreateBucket(ctx, input)
	if code(err) == "BucketAlreadyOwnedByYou" {
		return nil
	}
	// Some S3-compatible backends use BucketAlreadyExists for both an
	// already-owned bucket and a name owned by another account. Confirm
	// ownership before deciding whether the request is idempotent.
	if code(err) == "BucketAlreadyExists" {
		exists, probeErr := b.BucketExists(ctx, bucket)
		if probeErr == nil && exists {
			return nil
		}
	}
	return classify(operationCreateBucket, err)
}

func (b *awsBackend) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := b.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	return classify(operationDeleteBucket, err)
}

func (b *awsBackend) BucketExists(ctx context.Context, bucket string) (bool, error) {
	_, err := b.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err == nil {
		return true, nil
	}
	classified := classify(operationHeadBucket, err)
	if errors.Is(classified, ErrNotFound) {
		return false, nil
	}
	return false, classified
}

func (b *awsBackend) CreateUser(ctx context.Context, user string) error {
	_, err := b.iam.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String(user)})
	return classify(operationCreateUser, err)
}

func (b *awsBackend) DeleteUser(ctx context.Context, user string) error {
	_, err := b.iam.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String(user)})
	return classify(operationDeleteUser, err)
}

func (b *awsBackend) GetUserPolicy(ctx context.Context, user, policyName string) (string, error) {
	out, err := b.iam.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
		UserName:   aws.String(user),
		PolicyName: aws.String(policyName),
	})
	if err != nil {
		return "", classify(operationGetUserPolicy, err)
	}
	if out.PolicyDocument == nil {
		return "", fmt.Errorf("GetUserPolicy returned no policy document: %w", ErrInvalidDocument)
	}
	document, err := url.PathUnescape(aws.ToString(out.PolicyDocument))
	if err != nil {
		return "", fmt.Errorf("decode GetUserPolicy document: %v: %w", err, ErrInvalidDocument)
	}
	return document, nil
}

func (b *awsBackend) PutUserPolicy(ctx context.Context, user, policyName, document string) error {
	_, err := b.iam.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
		UserName:       aws.String(user),
		PolicyName:     aws.String(policyName),
		PolicyDocument: aws.String(document),
	})
	return classify(operationPutUserPolicy, err)
}

func (b *awsBackend) DeleteUserPolicy(ctx context.Context, user, policyName string) error {
	_, err := b.iam.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
		UserName:   aws.String(user),
		PolicyName: aws.String(policyName),
	})
	return classify(operationDeleteUserPolicy, err)
}

func (b *awsBackend) ListAccessKeys(ctx context.Context, user string) ([]string, error) {
	out, err := b.iam.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String(user)})
	if err != nil {
		return nil, classify(operationListAccessKeys, err)
	}
	ids := make([]string, 0, len(out.AccessKeyMetadata))
	for _, key := range out.AccessKeyMetadata {
		ids = append(ids, aws.ToString(key.AccessKeyId))
	}
	return ids, nil
}

func (b *awsBackend) CreateAccessKey(ctx context.Context, user string) (store.Credential, error) {
	out, err := b.iam.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(user)})
	if err != nil {
		return store.Credential{}, classify(operationCreateAccessKey, err)
	}
	if out.AccessKey == nil || out.AccessKey.AccessKeyId == nil || out.AccessKey.SecretAccessKey == nil {
		return store.Credential{}, errors.New("CreateAccessKey returned no key")
	}
	return store.Credential{
		AccessKeyID: aws.ToString(out.AccessKey.AccessKeyId),
		SecretKey:   aws.ToString(out.AccessKey.SecretAccessKey),
	}, nil
}

func (b *awsBackend) DeleteAccessKey(ctx context.Context, user, accessKeyID string) error {
	_, err := b.iam.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName:    aws.String(user),
		AccessKeyId: aws.String(accessKeyID),
	})
	return classify(operationDeleteAccessKey, err)
}

// Probe lists instead of using HeadBucket: a HEAD reply has no body, so a key the store
// does not know yet (403 InvalidAccessKeyId) looks the same as a known key that may
// not list (403 AccessDenied).
func (b *awsBackend) Probe(ctx context.Context, credential store.Credential, bucket string) error {
	_, err := b.newS3(credential.AccessKeyID, credential.SecretKey).ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		MaxKeys: aws.Int32(1),
	})
	return classify(operationListObjects, err)
}

func code(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

// classify maps an SDK error to one of the backend or gRPC package errors. The
// original message is kept. Unrecognized errors come back unchanged and count
// as retryable. The operation is significant for response errors without an API
// error code: a code-less HTTP 404 is meaningful for HeadBucket, but is not
// evidence that a Delete or IAM operation succeeded.
func classify(op operation, err error) error {
	if err == nil {
		return nil
	}
	if httpStatusCode(err) == http.StatusNotFound && isCodeLessNotFound(err) {
		if op != operationHeadBucket {
			return err
		}
		return fmt.Errorf("%w: %s", ErrNotFound, err.Error())
	}
	var sentinel error
	switch code(err) {
	case "NoSuchEntity", "NoSuchBucket", "NotFound", "NoSuchKey":
		sentinel = ErrNotFound
	case "EntityAlreadyExists":
		sentinel = ErrAlreadyExists
	case "LimitExceeded", "TooManyBuckets", "QuotaExceeded":
		sentinel = ErrLimitExceeded
	case "BucketNotEmpty":
		sentinel = ErrBucketNotEmpty
	case "BucketAlreadyExists":
		sentinel = ErrBucketTaken
	case "AccessDenied", "AllAccessDisabled", "Forbidden":
		sentinel = ErrAccessDenied
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidClientTokenId", "AuthorizationHeaderMalformed":
		sentinel = ErrBadCredentials
	case "InvalidArgument", "InvalidBucketName", "InvalidInput", "InvalidLocationConstraint",
		"InvalidRequest", "MalformedPolicyDocument", "MalformedXML", "ValidationError":
		return fmt.Errorf("%w: %s rejected by object store: %s", ErrInvalidRequest, op, err.Error())
	case "DeleteConflict":
		return fmt.Errorf("%w: %s rejected by object store: %s", ErrConflict, op, err.Error())
	case "RequestTimeTooSkewed":
		return status.Errorf(codes.Unavailable, "%s rejected because the object-store request time is too skewed: %v", op, err)
	default:
		switch httpStatusCode(err) {
		case 403:
			sentinel = ErrAccessDenied
		case 404:
			sentinel = ErrNotFound
		default:
			return err
		}
	}
	return fmt.Errorf("%w: %s", sentinel, err.Error())
}

// The S3 SDK derives NotFound/Not Found from a bare HTTP 404 when the response
// contains no S3 error XML. Treat that pair as code-less too; otherwise a load
// balancer's HTML 404 can be mistaken for an idempotent delete success.
func isCodeLessNotFound(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.ErrorCode() == "NotFound" && apiErr.ErrorMessage() == http.StatusText(http.StatusNotFound)
}

func httpStatusCode(err error) int {
	var responseErr *smithyhttp.ResponseError
	if errors.As(err, &responseErr) {
		return responseErr.HTTPStatusCode()
	}
	return 0
}

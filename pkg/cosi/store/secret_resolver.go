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

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

const (
	serviceSecretHashLength = 12
	serviceSecretMaxLength  = 63
)

// ServiceSecretResolver selects the collision-safe service Secret for an
// ObjectStore from the driver's namespace.
type ServiceSecretResolver struct {
	secrets SecretClient
}

// NewServiceSecretResolver returns a resolver for Secrets named
// svc-cosi-<objectstore-namespace>-<objectstore-name>-<hash> in the driver's
// namespace. It also reads the legacy name during migration.
func NewServiceSecretResolver(secrets SecretClient) ServiceResolver {
	return &ServiceSecretResolver{secrets: secrets}
}

func (r *ServiceSecretResolver) Resolve(ctx context.Context, parameters map[string]string) (*ServiceConfig, error) {
	if r.secrets == nil {
		return nil, fmt.Errorf("COSI Secret client is required")
	}
	objectStoreNamespace, objectStoreName, err := parseObjectStoreRef(parameters[cositypes.ParameterObjectStore])
	if err != nil {
		return nil, err
	}
	name, err := serviceSecretName(objectStoreNamespace, objectStoreName)
	if err != nil {
		return nil, err
	}
	secret, err := r.secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// Keep existing installations working while the operator changes its
		// Secret naming to the collision-safe convention. New Secrets always
		// win when both names exist.
		legacyName := legacyServiceSecretName(objectStoreNamespace, objectStoreName)
		if legacyName != name {
			secret, err = r.secrets.Get(ctx, legacyName, metav1.GetOptions{})
			if !apierrors.IsNotFound(err) {
				name = legacyName
			}
		}
	}
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("secret %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to read secret %q: %w", name, err)
	}

	cfg := &ServiceConfig{
		AccessKey:   strings.TrimSpace(string(secret.Data[cositypes.ServiceKeyAccessKey])),
		SecretKey:   strings.TrimSpace(string(secret.Data[cositypes.ServiceKeySecretKey])),
		IAMEndpoint: strings.TrimSpace(string(secret.Data[cositypes.ServiceKeyIAMEndpoint])),
		S3Endpoint:  strings.TrimSpace(string(secret.Data[cositypes.ServiceKeyS3Endpoint])),
		Region:      strings.TrimSpace(string(secret.Data[cositypes.ServiceKeyRegion])),
		CA:          secret.Data[cositypes.ServiceKeyCA],
	}
	if cfg.Region == "" {
		cfg.Region = cositypes.DefaultRegion
	}

	var missing []string
	for key, value := range map[string]string{
		cositypes.ServiceKeyAccessKey:   cfg.AccessKey,
		cositypes.ServiceKeySecretKey:   cfg.SecretKey,
		cositypes.ServiceKeyIAMEndpoint: cfg.IAMEndpoint,
		cositypes.ServiceKeyS3Endpoint:  cfg.S3Endpoint,
	} {
		if value == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("secret %q is missing %v: %w", name, missing, ErrNotReady)
	}
	for key, value := range map[string]string{
		cositypes.ServiceKeyIAMEndpoint: cfg.IAMEndpoint,
		cositypes.ServiceKeyS3Endpoint:  cfg.S3Endpoint,
	} {
		if err := checkEndpoint(value); err != nil {
			return nil, fmt.Errorf("secret %q key %q: %w", name, key, err)
		}
	}
	return cfg, nil
}

func checkEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("%q is not an http or https URL: %w", endpoint, ErrNotReady)
	}
	return nil
}

func parseObjectStoreRef(ref string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(ref), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("parameter %q must be an ObjectStore namespace/name", cositypes.ParameterObjectStore)
	}
	return parts[0], parts[1], nil
}

func serviceSecretName(objectStoreNamespace, objectStoreName string) (string, error) {
	legacyName := legacyServiceSecretName(objectStoreNamespace, objectStoreName)
	digest := sha256.Sum256([]byte(objectStoreNamespace + "/" + objectStoreName))
	hash := hex.EncodeToString(digest[:])[:serviceSecretHashLength]
	name := legacyName + "-" + hash
	if len(name) > serviceSecretMaxLength {
		return "", status.Errorf(codes.InvalidArgument,
			"ObjectStore reference %q/%q produces service Secret name %q longer than %d characters",
			objectStoreNamespace, objectStoreName, name, serviceSecretMaxLength)
	}
	return name, nil
}

func legacyServiceSecretName(objectStoreNamespace, objectStoreName string) string {
	return cositypes.ServiceSecretPrefix + "-" + objectStoreNamespace + "-" + objectStoreName
}

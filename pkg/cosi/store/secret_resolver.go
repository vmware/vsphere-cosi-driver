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
	corev1 "k8s.io/api/core/v1"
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
	legacyName := legacyServiceSecretName(objectStoreNamespace, objectStoreName)
	name, nameErr := serviceSecretName(objectStoreNamespace, objectStoreName)
	if nameErr != nil && len(legacyName) > serviceSecretMaxLength {
		return nil, nameErr
	}
	var secret *corev1.Secret
	if nameErr == nil {
		secret, err = r.secrets.Get(ctx, name, metav1.GetOptions{})
	} else {
		// The collision-safe name does not fit, but an existing legacy Secret does.
		err = apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	if apierrors.IsNotFound(err) && legacyName != name {
		// Keep existing installations working while the operator moves to the
		// collision-safe name. The new Secret wins when both exist. Legacy names
		// are ambiguous (a-b/c and a/b-c), so a legacy Secret that names a different
		// ObjectStore in its annotation is ignored.
		legacy, legacyErr := r.secrets.Get(ctx, legacyName, metav1.GetOptions{})
		switch {
		case legacyErr == nil && legacyBelongsTo(legacy, objectStoreNamespace, objectStoreName):
			secret, err, name = legacy, nil, legacyName
		case legacyErr != nil && !apierrors.IsNotFound(legacyErr):
			secret, err, name = nil, legacyErr, legacyName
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

// legacyBelongsTo rejects a legacy-named Secret that declares a different
// ObjectStore. A Secret without the annotation is accepted for migration.
func legacyBelongsTo(secret *corev1.Secret, namespace, name string) bool {
	owner, ok := secret.Annotations[cositypes.AnnotationObjectStore]
	return !ok || owner == namespace+"/"+name
}

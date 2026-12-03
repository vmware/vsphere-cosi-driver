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

package service

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/policy"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

var (
	// S3 bucket names: 3 to 63 characters of lowercase letters, digits, '-' and '.'.
	bucketNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

	// COSI builds the user name as "ba-" + UID. The IAM limit is 64 characters.
	userNameRE = regexp.MustCompile(`^` + cositypes.UserPrefix + `[a-z0-9.-]{1,` +
		fmt.Sprint(cositypes.MaxUserNameLength-len(cositypes.UserPrefix)) + `}$`)
)

func invalid(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

func validateBucketName(name string) error {
	if !bucketNameRE.MatchString(name) || strings.Contains(name, "..") || net.ParseIP(name) != nil {
		return invalid("bucket %q is not a valid S3 bucket name", name)
	}
	return nil
}

// validateManagedBucket also requires the bc- prefix. The driver creates and deletes
// only buckets it named, so a statically provisioned bucket is never deleted by it.
func validateManagedBucket(name string) error {
	if err := validateBucketName(name); err != nil {
		return err
	}
	if !strings.HasPrefix(name, cositypes.BucketPrefix) {
		return invalid("bucket %q does not start with %q", name, cositypes.BucketPrefix)
	}
	return nil
}

func validateUserName(name string) error {
	if !userNameRE.MatchString(name) {
		return invalid("%q is not %q followed by 1 to %d characters of [a-z0-9.-]",
			name, cositypes.UserPrefix, cositypes.MaxUserNameLength-len(cositypes.UserPrefix))
	}
	return nil
}

// validateParameters rejects every class parameter except the ones the driver knows.
// The backend supports neither ACLs nor encryption, so a request for them must fail loudly.
func validateParameters(parameters map[string]string) error {
	var unknown []string
	for key := range parameters {
		if key != cositypes.ParameterObjectStore && key != cositypes.ParameterAllowedNamespaces {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return invalid("unsupported parameters %v, only %q and %q are accepted", unknown,
			cositypes.ParameterObjectStore, cositypes.ParameterAllowedNamespaces)
	}
	if objectStore := strings.TrimSpace(parameters[cositypes.ParameterObjectStore]); objectStore != "" {
		if err := validateObjectStoreRef(objectStore); err != nil {
			return err
		}
	}
	if allowed := strings.TrimSpace(parameters[cositypes.ParameterAllowedNamespaces]); allowed != "" {
		if _, err := parseAllowedNamespaces(allowed); err != nil {
			return invalid("parameter %q: %v", cositypes.ParameterAllowedNamespaces, err)
		}
	}
	return nil
}

func validateBucketClassParameters(parameters map[string]string) error {
	if err := validateParameters(parameters); err != nil {
		return err
	}
	if strings.TrimSpace(parameters[cositypes.ParameterObjectStore]) == "" {
		return invalid("required parameter %q is missing", cositypes.ParameterObjectStore)
	}
	if strings.TrimSpace(parameters[cositypes.ParameterAllowedNamespaces]) == "" {
		return invalid("required parameter %q is missing", cositypes.ParameterAllowedNamespaces)
	}
	return nil
}

func validateAccessClassParameters(parameters map[string]string) error {
	if err := validateParameters(parameters); err != nil {
		return err
	}
	if strings.TrimSpace(parameters[cositypes.ParameterObjectStore]) == "" {
		return invalid("required parameter %q is missing", cositypes.ParameterObjectStore)
	}
	return nil
}

func validateObjectStoreRef(ref string) error {
	parts := strings.Split(ref, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return invalid("parameter %q must be an ObjectStore namespace/name", cositypes.ParameterObjectStore)
	}
	if errs := validation.IsDNS1123Label(parts[0]); len(errs) > 0 {
		return invalid("ObjectStore namespace %q is invalid: %s", parts[0], strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Subdomain(parts[1]); len(errs) > 0 {
		return invalid("ObjectStore name %q is invalid: %s", parts[1], strings.Join(errs, "; "))
	}
	return nil
}

func parseAllowedNamespaces(value string) (map[string]struct{}, error) {
	var values []string
	if err := json.Unmarshal([]byte(value), &values); err != nil {
		return nil, fmt.Errorf("must be a JSON array of namespace names: %w", err)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("must contain at least one namespace")
	}

	namespaces := make(map[string]struct{}, len(values))
	for _, namespace := range values {
		if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
			return nil, fmt.Errorf("namespace %q is invalid: %s", namespace, strings.Join(errs, "; "))
		}
		if _, exists := namespaces[namespace]; exists {
			return nil, fmt.Errorf("namespace %q is listed more than once", namespace)
		}
		namespaces[namespace] = struct{}{}
	}
	return namespaces, nil
}

// validateProtocols accepts S3 only. An empty list defaults to S3.
func validateProtocols(protocols []*cosi.ObjectProtocol) error {
	for _, protocol := range protocols {
		if protocol.GetType() != cosi.ObjectProtocol_S3 {
			return invalid("protocol %q is not supported, only S3 is", protocol.GetType())
		}
	}
	return nil
}

func bucketAccesses(buckets []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket) ([]policy.BucketAccess, error) {
	if len(buckets) == 0 {
		return nil, invalid("at least one bucket is required")
	}
	if len(buckets) > cositypes.MaxBucketsPerAccess {
		return nil, invalid("%d buckets requested, the limit is %d", len(buckets), cositypes.MaxBucketsPerAccess)
	}

	seen := map[string]bool{}
	accesses := make([]policy.BucketAccess, 0, len(buckets))
	for _, bucket := range buckets {
		id := bucket.GetBucketId()
		if err := validateBucketName(id); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, invalid("bucket %q is listed twice", id)
		}
		seen[id] = true

		access := policy.BucketAccess{Bucket: id}
		for _, category := range []struct {
			name string
			in   *cosi.AccessMode
			out  *policy.Mode
		}{
			{"objectData", bucket.GetObjectDataAccessMode(), &access.ObjectData},
			{"objectMetadata", bucket.GetObjectMetadataAccessMode(), &access.ObjectMetadata},
			{"bucketMetadata", bucket.GetBucketMetadataAccessMode(), &access.BucketMetadata},
		} {
			mode, err := policy.ParseMode(category.in.GetMode())
			if err != nil {
				return nil, invalid("bucket %q %s: %v", id, category.name, err)
			}
			*category.out = mode
		}
		accesses = append(accesses, access)
	}
	return accesses, nil
}

func revokedBucketIDs(buckets []*cosi.DriverRevokeBucketAccessRequest_AccessedBucket) ([]string, error) {
	if len(buckets) == 0 {
		return nil, invalid("at least one bucket is required")
	}

	seen := map[string]bool{}
	ids := make([]string, 0, len(buckets))
	for _, bucket := range buckets {
		id := bucket.GetBucketId()
		if err := validateBucketName(id); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, invalid("bucket %q is listed twice", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

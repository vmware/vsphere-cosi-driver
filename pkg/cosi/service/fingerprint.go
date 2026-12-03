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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/policy"
)

// grantFingerprint is the immutable identity of a BucketAccess grant. COSI may
// retry a grant, but a reused account ID with different permissions is a
// different request and must not silently rewrite the IAM policy.
func grantFingerprint(
	req *cosi.DriverGrantBucketAccessRequest,
	accesses []policy.BucketAccess) string {
	type parameter struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	type bucket struct {
		Name           string      `json:"name"`
		ObjectData     policy.Mode `json:"objectData"`
		ObjectMetadata policy.Mode `json:"objectMetadata"`
		BucketMetadata policy.Mode `json:"bucketMetadata"`
	}
	type request struct {
		Protocol           cosi.ObjectProtocol_Type     `json:"protocol"`
		AuthenticationType cosi.AuthenticationType_Type `json:"authenticationType"`
		ServiceAccountName string                       `json:"serviceAccountName,omitempty"`
		Parameters         []parameter                  `json:"parameters"`
		Buckets            []bucket                     `json:"buckets"`
	}

	parameters := make([]parameter, 0, len(req.GetParameters()))
	for key, value := range req.GetParameters() {
		parameters = append(parameters, parameter{Key: key, Value: value})
	}
	sort.Slice(parameters, func(i, j int) bool {
		return parameters[i].Key < parameters[j].Key
	})

	buckets := make([]bucket, 0, len(accesses))
	for _, access := range accesses {
		buckets = append(buckets, bucket{
			Name:           access.Bucket,
			ObjectData:     access.ObjectData,
			ObjectMetadata: access.ObjectMetadata,
			BucketMetadata: access.BucketMetadata,
		})
	}
	sort.Slice(buckets, func(i, j int) bool {
		return buckets[i].Name < buckets[j].Name
	})

	canonical := request{
		Protocol:           req.GetProtocol().GetType(),
		AuthenticationType: req.GetAuthenticationType().GetType(),
		ServiceAccountName: req.GetServiceAccountName(),
		Parameters:         parameters,
		Buckets:            buckets,
	}
	raw, _ := json.Marshal(canonical)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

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

package types

import "time"

const (
	// Changing Name orphans existing Buckets and BucketAccesses.
	Name = "cosi.vsphere.vmware.com"

	// BucketPrefix starts every dynamically provisioned bucket. COSI builds the
	// name as "bc-" + BucketClaim UID and passes it to DriverGenerateBucketId.
	BucketPrefix = "bc-"

	// UserPrefix starts every backend user. COSI builds account_name as
	// "ba-" + BucketAccess UID (marked DO NOT CHANGE in the sidecar).
	UserPrefix = "ba-"

	// MaxUserNameLength is the object-store IAM UserName limit.
	MaxUserNameLength = 64

	// MaxBucketsPerAccess is the COSI API limit on claims in one BucketAccess.
	MaxBucketsPerAccess = 128

	// AccessPolicyName is the single inline policy on every backend user.
	AccessPolicyName = "cosi-access"

	// CredentialSecretPrefix prefixes the Secrets of the driver credential store.
	// The full name is this prefix plus the user name, for example cosi-cred-ba-UID.
	CredentialSecretPrefix = "cosi-cred-"

	// ParameterObjectStore names the ObjectStore (namespace/name); the reference
	// selects svc-cosi-<namespace>-<name>-<hash> in the driver's namespace.
	ParameterObjectStore = "objectStore"

	// ParameterProject names the project whose identity the class uses. It is part
	// of the service Secret's name, so one ObjectStore can serve several projects.
	ParameterProject = "project"

	// ParameterVersioning enables S3 versioning on the bucket when "true".
	ParameterVersioning = "versioning"

	// ParameterObjectLock creates the bucket with S3 Object Lock enabled when "true".
	// Object Lock needs versioning, so it turns versioning on unless the class
	// sets versioning to "false", which is rejected.
	ParameterObjectLock = "objectLock"

	// ParameterObjectStoreType names the kind of object store behind the class.
	// A class without it is a vSAN class.
	ParameterObjectStoreType = "objectStoreType"

	// ObjectStoreTypeVSAN is the only object store type the driver supports.
	ObjectStoreTypeVSAN = "vsan"

	// ObjectStoreAccessPolicyGroup identifies the vSphere COSI policy API.
	ObjectStoreAccessPolicyGroup                   = "objectstorage.vsphere.vmware.com"
	ObjectStoreAccessPolicyVersion                 = "v1alpha1"
	ObjectStoreAccessPolicyResource                = "objectstoreaccesspolicies"
	ObjectStoreAccessPolicyName                    = "default"
	ObjectStoreAccessPolicyAllowedObjectStoreField = "allowedObjectStore"

	DefaultNamespace    = "vmware-system-cosi"
	ServiceSecretPrefix = "svc-cosi"
	DefaultRegion       = "us-east-1"
	DefaultProbeTimeout = 30 * time.Second
)

// Keys of the per-ObjectStore svc-cosi Secret.
const (
	ServiceKeyAccessKey   = "akey"
	ServiceKeySecretKey   = "secret"
	ServiceKeyIAMEndpoint = "iamEndpoint"
	ServiceKeyS3Endpoint  = "s3Endpoint"
	// Optional. Defaults to DefaultRegion.
	ServiceKeyRegion = "region"
	// Optional PEM bundle that signs the ObjectStore certificates.
	ServiceKeyCA = "ca.crt"
)

// Keys of a credential store Secret.
const (
	CredentialKeyAccessKey = "akey"
	CredentialKeySecretKey = "secret"
	// CredentialKeyGrantFingerprint identifies the immutable BucketAccess request
	// that produced the stored credential.
	CredentialKeyGrantFingerprint = "grantFingerprint"
)

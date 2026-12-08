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

// Package policy turns COSI access modes into the inline IAM policy of a backend user.
package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

// Mode is the access a user gets for one category of one bucket.
type Mode int

const (
	None Mode = iota
	ReadOnly
	WriteOnly
	ReadWrite
)

// ParseMode converts a COSI access mode. ANY means the category was not requested,
// and gets no permissions. UNKNOWN is rejected, as the COSI spec advises.
func ParseMode(mode cosi.AccessMode_Mode) (Mode, error) {
	switch mode {
	case cosi.AccessMode_ANY:
		return None, nil
	case cosi.AccessMode_READ_ONLY:
		return ReadOnly, nil
	case cosi.AccessMode_WRITE_ONLY:
		return WriteOnly, nil
	case cosi.AccessMode_READ_WRITE:
		return ReadWrite, nil
	default:
		return 0, fmt.Errorf("unsupported access mode %q", mode)
	}
}

// BucketAccess is the access one user gets to one bucket.
type BucketAccess struct {
	Bucket         string
	ObjectData     Mode
	ObjectMetadata Mode
	BucketMetadata Mode
}

// NeedsBucketListing reports whether the object-data read contract includes
// bucket listing. S3 requires s3:ListBucket for ListObjectsV2 and HeadBucket;
// write-only access deliberately does not receive it.
func (access BucketAccess) NeedsBucketListing() bool {
	return access.ObjectData == ReadOnly || access.ObjectData == ReadWrite
}

type document struct {
	Version   string      `json:"Version"`
	Statement []statement `json:"Statement"`
}

type statement struct {
	Sid      string    `json:"Sid"`
	Effect   string    `json:"Effect"`
	Action   []string  `json:"Action"`
	Resource resources `json:"Resource"`
}

// resources keeps the compact AWS policy representation for a single resource
// while allowing equivalent statements to share a resource array.
type resources []string

func (r resources) MarshalJSON() ([]byte, error) {
	switch len(r) {
	case 0:
		return []byte("null"), nil
	case 1:
		return json.Marshal(r[0])
	default:
		return json.Marshal([]string(r))
	}
}

func (r *resources) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*r = resources{single}
		return nil
	}

	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*r = resources(many)
	return nil
}

// Build returns the inline policy for the given buckets. Equivalent action sets
// for the same resource scope are merged into one statement, which keeps the
// policy size bounded by the access profiles instead of the number of buckets.
// The profile supports ordinary reads/writes, bucket listing for read access,
// object multipart lifecycle operations for writers, and tag metadata. Never
// granted: bucket policy, ACL, IAM, global bucket listing, versioning, and
// location actions. The v1alpha2 access-mode contract does not require
// GetBucketLocation.
func Build(accesses []BucketAccess) (string, error) {
	if len(accesses) == 0 {
		return "", errors.New("at least one bucket is required")
	}

	type statementGroup struct {
		sidPrefix string
		actions   []string
		resources map[string]struct{}
	}
	groups := make(map[string]*statementGroup)
	add := func(sidPrefix, scope, resource string, actions []string) {
		if len(actions) == 0 {
			return
		}
		key := strings.Join([]string{sidPrefix, scope, strings.Join(actions, "\x00")}, "\x00")
		group, found := groups[key]
		if !found {
			group = &statementGroup{
				sidPrefix: sidPrefix,
				actions:   append([]string(nil), actions...),
				resources: make(map[string]struct{}),
			}
			groups[key] = group
		}
		group.resources[resource] = struct{}{}
	}

	for _, access := range accesses {
		bucket := "arn:aws:s3:::" + access.Bucket
		objects := bucket + "/*"

		objectData, err := objectDataActions(access.ObjectData)
		if err != nil {
			return "", fmt.Errorf("bucket %q object data: %w", access.Bucket, err)
		}
		add("ObjectData", "object", objects, objectData)
		if access.NeedsBucketListing() {
			add("ObjectDataBucketRead", "bucket", bucket, []string{"s3:ListBucket"})
		}

		objectMetadata, err := objectMetadataActions(access.ObjectMetadata)
		if err != nil {
			return "", fmt.Errorf("bucket %q object metadata: %w", access.Bucket, err)
		}
		add("ObjectMetadata", "object", objects, objectMetadata)

		bucketMetadata, err := bucketMetadataActions(access.BucketMetadata)
		if err != nil {
			return "", fmt.Errorf("bucket %q bucket metadata: %w", access.Bucket, err)
		}
		add("BucketMetadata", "bucket", bucket, bucketMetadata)
	}

	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	doc := document{Version: "2012-10-17", Statement: make([]statement, 0, len(keys))}
	sidNumbers := make(map[string]int)
	for _, key := range keys {
		group := groups[key]
		resourceList := make([]string, 0, len(group.resources))
		for resource := range group.resources {
			resourceList = append(resourceList, resource)
		}
		sort.Strings(resourceList)

		sidNumber := sidNumbers[group.sidPrefix]
		sidNumbers[group.sidPrefix]++
		doc.Statement = append(doc.Statement, statement{
			Sid:      fmt.Sprintf("%s%d", group.sidPrefix, sidNumber),
			Effect:   "Allow",
			Action:   group.actions,
			Resource: resources(resourceList),
		})
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("unable to encode policy: %w", err)
	}
	return string(out), nil
}

func objectDataActions(mode Mode) ([]string, error) {
	switch mode {
	case None:
		return nil, nil
	case ReadOnly:
		return []string{"s3:GetObject"}, nil
	case WriteOnly:
		return []string{
			"s3:AbortMultipartUpload",
			"s3:ListMultipartUploadParts",
			"s3:PutObject",
		}, nil
	case ReadWrite:
		return []string{
			"s3:AbortMultipartUpload",
			"s3:DeleteObject",
			"s3:GetObject",
			"s3:ListMultipartUploadParts",
			"s3:PutObject",
		}, nil
	default:
		return nil, fmt.Errorf("unsupported access mode %d", mode)
	}
}

func objectMetadataActions(mode Mode) ([]string, error) {
	switch mode {
	case None:
		return nil, nil
	case ReadOnly:
		return []string{"s3:GetObjectTagging"}, nil
	case WriteOnly:
		return []string{"s3:PutObjectTagging"}, nil
	case ReadWrite:
		return []string{
			"s3:GetObjectTagging",
			"s3:PutObjectTagging",
			"s3:DeleteObjectTagging",
		}, nil
	default:
		return nil, fmt.Errorf("unsupported access mode %d", mode)
	}
}

func bucketMetadataActions(mode Mode) ([]string, error) {
	switch mode {
	case None:
		return nil, nil
	case ReadOnly:
		return []string{"s3:GetBucketTagging"}, nil
	case WriteOnly:
		return []string{"s3:PutBucketTagging"}, nil
	case ReadWrite:
		return []string{
			"s3:GetBucketTagging",
			"s3:PutBucketTagging",
			"s3:DeleteBucketTagging",
		}, nil
	default:
		return nil, fmt.Errorf("unsupported access mode %d", mode)
	}
}

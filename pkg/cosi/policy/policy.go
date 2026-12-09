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
	Sid      string   `json:"Sid"`
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource string   `json:"Resource"`
}

// Build returns the inline policy for the given buckets. Each category of each
// bucket gets its own statement. The first-release profile supports ordinary
// reads/writes, bucket listing for read access, and tag metadata. Never granted:
// bucket policy, ACL, IAM, global bucket listing, multipart, versioning, and
// location actions until VBOSS policy acceptance is verified for them.
func Build(accesses []BucketAccess) (string, error) {
	if len(accesses) == 0 {
		return "", errors.New("at least one bucket is required")
	}

	doc := document{Version: "2012-10-17"}
	for i, access := range accesses {
		bucket := "arn:aws:s3:::" + access.Bucket
		objects := bucket + "/*"

		add := func(sid, resource string, actions []string) {
			if len(actions) == 0 {
				return
			}
			doc.Statement = append(doc.Statement, statement{
				Sid:      fmt.Sprintf("%s%d", sid, i),
				Effect:   "Allow",
				Action:   actions,
				Resource: resource,
			})
		}

		objectData, err := objectDataActions(access.ObjectData)
		if err != nil {
			return "", fmt.Errorf("bucket %q object data: %w", access.Bucket, err)
		}
		add("ObjectData", objects, objectData)
		if access.NeedsBucketListing() {
			add("ObjectDataBucketRead", bucket, []string{"s3:ListBucket"})
		}

		objectMetadata, err := objectMetadataActions(access.ObjectMetadata)
		if err != nil {
			return "", fmt.Errorf("bucket %q object metadata: %w", access.Bucket, err)
		}
		add("ObjectMetadata", objects, objectMetadata)

		bucketMetadata, err := bucketMetadataActions(access.BucketMetadata)
		if err != nil {
			return "", fmt.Errorf("bucket %q bucket metadata: %w", access.Bucket, err)
		}
		add("BucketMetadata", bucket, bucketMetadata)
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
		return []string{"s3:PutObject"}, nil
	case ReadWrite:
		return []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"}, nil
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
		// There is no s3:DeleteBucketTagging policy action in RGW or VBOSS: PutBucketTagging
		// also authorizes DeleteBucketTagging, and a policy naming the delete action is
		// rejected with MalformedPolicyDocument. Object tags do have a separate delete action.
		return []string{
			"s3:GetBucketTagging",
			"s3:PutBucketTagging",
		}, nil
	default:
		return nil, fmt.Errorf("unsupported access mode %d", mode)
	}
}

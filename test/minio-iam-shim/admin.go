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

package main

import (
	"context"
	"errors"

	"github.com/minio/madmin-go/v3"
)

// minioAdmin is the part of the MinIO admin API the shim uses. *madmin.AdminClient
// satisfies it.
type minioAdmin interface {
	AddUser(ctx context.Context, accessKey, secretKey string) error
	RemoveUser(ctx context.Context, accessKey string) error
	GetUserInfo(ctx context.Context, name string) (madmin.UserInfo, error)
	AddCannedPolicy(ctx context.Context, policyName string, policy []byte) error
	RemoveCannedPolicy(ctx context.Context, policyName string) error
	AttachPolicy(ctx context.Context, r madmin.PolicyAssociationReq) (madmin.PolicyAssociationResp, error)
	DetachPolicy(ctx context.Context, r madmin.PolicyAssociationReq) (madmin.PolicyAssociationResp, error)
	AddServiceAccount(ctx context.Context, opts madmin.AddServiceAccountReq) (madmin.Credentials, error)
	ListServiceAccounts(ctx context.Context, user string) (madmin.ListServiceAccountsResp, error)
	InfoServiceAccount(ctx context.Context, accessKey string) (madmin.InfoServiceAccountResp, error)
	DeleteServiceAccount(ctx context.Context, serviceAccount string) error
}

// MinIO admin error codes the shim acts on, as the pinned MinIO release returns them.
const (
	minioNoSuchUser           = "XMinioAdminNoSuchUser"
	minioNoSuchServiceAccount = "XMinioInvalidIAMCredentials"
	// A policy with no Version.
	minioMalformedPolicy = "MalformedPolicy"
	// A policy that is not valid JSON or not a valid policy.
	minioMalformedIAMPolicy = "XMinioMalformedIAMPolicy"
)

func minioCode(err error) string {
	var response madmin.ErrorResponse
	if errors.As(err, &response) {
		return response.Code
	}
	return ""
}

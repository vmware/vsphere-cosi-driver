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

package vks

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

// accountPrefix starts the account name the sidecar gives a BucketAccess: the
// prefix followed by the BucketAccess UID.
const accountPrefix = "ba-"

// errNotAccountName reports an account that is not of the form ba-<access UID>.
var errNotAccountName = errors.New("account is not a name of the form ba-<access UID>")

// accessUID returns the guest BucketAccess UID that an account names.
func accessUID(account string) (types.UID, error) {
	uid, ok := strings.CutPrefix(account, accountPrefix)
	if !ok || !config.IsCanonicalUID(types.UID(uid)) {
		return "", errNotAccountName
	}
	return types.UID(uid), nil
}

// supervisorBucketAccess returns the Supervisor copy of a guest BucketAccess for one
// Supervisor claim. The access Secret has the name of the copy, which is unique
// in the hosting namespace.
func (n supervisorNamer) supervisorBucketAccess(guest *cosiv1alpha2.BucketAccess, claimName string,
	modes cosiv1alpha2.BucketAccessModes) (*cosiv1alpha2.BucketAccess, error) {
	meta, err := n.objectMeta(guest)
	if err != nil {
		return nil, err
	}
	return &cosiv1alpha2.BucketAccess{
		ObjectMeta: meta,
		Spec: cosiv1alpha2.BucketAccessSpec{
			BucketClaims: []cosiv1alpha2.BucketClaimAccess{{
				BucketClaimName:  claimName,
				AccessModes:      modes,
				AccessSecretName: meta.Name,
			}},
			BucketAccessClassName: guest.Spec.BucketAccessClassName,
			Protocol:              guest.Spec.Protocol,
		},
	}, nil
}

// apiAccessMode maps an RPC access mode to the API value. A mode that names no
// restriction maps to the empty value, which leaves the choice to the class.
func apiAccessMode(m *cosi.AccessMode) cosiv1alpha2.BucketAccessMode {
	switch m.GetMode() {
	case cosi.AccessMode_READ_WRITE:
		return cosiv1alpha2.BucketAccessModeReadWrite
	case cosi.AccessMode_READ_ONLY:
		return cosiv1alpha2.BucketAccessModeReadOnly
	case cosi.AccessMode_WRITE_ONLY:
		return cosiv1alpha2.BucketAccessModeWriteOnly
	default:
		return ""
	}
}

// checkS3Key rejects any request that is not S3 with an access key.
func checkS3Key(protocol *cosi.ObjectProtocol, auth *cosi.AuthenticationType) error {
	if protocol.GetType() != cosi.ObjectProtocol_S3 {
		return status.Error(codes.InvalidArgument, "only the S3 protocol is supported")
	}
	if auth.GetType() != cosi.AuthenticationType_KEY {
		return status.Error(codes.InvalidArgument, "only access key authentication is supported")
	}
	return nil
}

// DriverGenerateBucketAccessId returns the account name as the account ID, so
// that every later call can find the guest BucketAccess from the ID alone.
func (p *Provisioner) DriverGenerateBucketAccessId(_ context.Context,
	req *cosi.DriverGenerateBucketAccessIdRequest) (*cosi.DriverGenerateBucketAccessIdResponse, error) {
	if err := checkS3Key(req.GetProtocol(), req.GetAuthenticationType()); err != nil {
		return nil, err
	}
	if _, err := accessUID(req.GetAccountName()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &cosi.DriverGenerateBucketAccessIdResponse{AccountId: req.GetAccountName()}, nil
}

// DriverGrantBucketAccess creates the Supervisor BucketAccess for the guest one
// and returns the credentials the Supervisor issued. It returns Unavailable
// until the Supervisor has issued them, so the sidecar retries.
func (p *Provisioner) DriverGrantBucketAccess(ctx context.Context,
	req *cosi.DriverGrantBucketAccessRequest) (*cosi.DriverGrantBucketAccessResponse, error) {
	if err := checkS3Key(req.GetProtocol(), req.GetAuthenticationType()); err != nil {
		return nil, err
	}
	uid, err := accessUID(req.GetAccountId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.GetBuckets()) != 1 {
		return nil, status.Error(codes.OutOfRange, "access to more than one bucket in one account is not supported")
	}
	requested := req.GetBuckets()[0]
	claimName, err := p.supervisorClaimName(requested.GetBucketId())
	if err != nil {
		return nil, err
	}
	guest, err := p.guest.FindBucketAccess(ctx, uid)
	if err != nil {
		return nil, guestReadError(err, "bucket access")
	}
	supervisorAccess, err := p.namer.supervisorBucketAccess(guest, claimName, cosiv1alpha2.BucketAccessModes{
		ObjectData:     apiAccessMode(requested.GetObjectDataAccessMode()),
		ObjectMetadata: apiAccessMode(requested.GetObjectMetadataAccessMode()),
		BucketMetadata: apiAccessMode(requested.GetBucketMetadataAccessMode()),
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "unable to build the Supervisor bucket access")
	}
	if err := p.supervisor.CreateBucketAccess(ctx, supervisorAccess); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			p.log.Errorw("unable to create the Supervisor bucket access", "access", supervisorAccess.Name, "error", err)
			return nil, status.Error(codes.Unavailable, "unable to create the Supervisor bucket access")
		}
		if err := p.checkExistingAccess(ctx, supervisorAccess); err != nil {
			return nil, err
		}
	}
	creds, err := p.supervisorCredentials(ctx, supervisorAccess)
	if err != nil {
		return nil, err
	}
	info, err := p.supervisorBucketInfo(ctx, claimName)
	if err != nil {
		return nil, err
	}
	p.log.Infow("bucket access is ready", "access", supervisorAccess.Name)
	return &cosi.DriverGrantBucketAccessResponse{
		Buckets:     []*cosi.DriverGrantBucketAccessResponse_AccessGrantedBucket{{BucketId: requested.GetBucketId(), BucketInfo: info}},
		Credentials: creds,
	}, nil
}

// checkExistingAccess returns nil if the Supervisor access that already has the
// name of want was made for the same claim, modes, class and protocol, and
// AlreadyExists if it was made for something else, so that the credentials of
// another grant are never returned.
func (p *Provisioner) checkExistingAccess(ctx context.Context, want *cosiv1alpha2.BucketAccess) error {
	have, err := p.supervisor.GetBucketAccess(ctx, want.Name)
	if apierrors.IsNotFound(err) {
		return status.Error(codes.Unavailable, "the Supervisor bucket access was deleted")
	}
	if err != nil {
		return status.Error(codes.Unavailable, "unable to read the Supervisor bucket access")
	}
	if !sameAccessRequest(have.Spec, want.Spec) {
		return status.Error(codes.AlreadyExists, "the Supervisor bucket access exists with a different claim, modes, class or protocol")
	}
	return nil
}

// sameAccessRequest reports whether two Supervisor access specs ask for the
// same grant. want holds exactly one claim, as supervisorBucketAccess builds it.
func sameAccessRequest(have, want cosiv1alpha2.BucketAccessSpec) bool {
	return have.BucketAccessClassName == want.BucketAccessClassName &&
		have.Protocol == want.Protocol &&
		len(have.BucketClaims) == 1 &&
		have.BucketClaims[0].BucketClaimName == want.BucketClaims[0].BucketClaimName &&
		have.BucketClaims[0].AccessModes == want.BucketClaims[0].AccessModes
}

// DriverRevokeBucketAccess deletes the Supervisor BucketAccess. It returns
// Unavailable until the access is gone, so the sidecar does not report the
// grant revoked while the Supervisor still holds the credentials, and carries
// the Supervisor's error if the access reports one. An access that is already
// gone is success.
func (p *Provisioner) DriverRevokeBucketAccess(ctx context.Context,
	req *cosi.DriverRevokeBucketAccessRequest) (*cosi.DriverRevokeBucketAccessResponse, error) {
	uid, err := accessUID(req.GetAccountId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	accessName, err := p.namer.name(uid)
	if err != nil {
		return nil, status.Error(codes.Internal, "unable to name the Supervisor bucket access")
	}
	if err := p.supervisor.DeleteBucketAccess(ctx, accessName); err != nil && !apierrors.IsNotFound(err) {
		p.log.Errorw("unable to delete the Supervisor bucket access", "access", accessName, "error", err)
		return nil, status.Error(codes.Unavailable, "unable to delete the Supervisor bucket access")
	}
	have, err := p.supervisor.GetBucketAccess(ctx, accessName)
	if err == nil {
		if have.Status.Error != nil {
			return nil, p.supervisorError("bucket access", accessName, have.Status.Error)
		}
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket access is still being deleted")
	}
	if !apierrors.IsNotFound(err) {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor bucket access")
	}
	p.log.Infow("bucket access is revoked", "access", accessName)
	return &cosi.DriverRevokeBucketAccessResponse{}, nil
}

// supervisorCredentials returns the S3 credentials the Supervisor issued for the
// requested access, or Unavailable while it has not made them ready.
func (p *Provisioner) supervisorCredentials(ctx context.Context,
	requested *cosiv1alpha2.BucketAccess) (*cosi.CredentialInfo, error) {
	supervisorAccess, err := p.supervisor.GetBucketAccess(ctx, requested.Name)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor bucket access")
	}
	if supervisorAccess.Status.Error != nil {
		return nil, p.supervisorError("bucket access", requested.Name, supervisorAccess.Status.Error)
	}
	if !provisioned(supervisorAccess.Status.Conditions, supervisorAccess.Status.ReadyToUse) {
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket access is not ready")
	}
	secret, err := p.supervisor.GetSecret(ctx, requested.Spec.BucketClaims[0].AccessSecretName)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor access secret")
	}
	keyID := string(secret.Data[string(cosiv1alpha2.CredentialVar_S3_AccessKeyId)])
	secretKey := string(secret.Data[string(cosiv1alpha2.CredentialVar_S3_AccessSecretKey)])
	if keyID == "" || secretKey == "" {
		return nil, status.Error(codes.Unavailable, "the Supervisor access secret has no S3 credentials yet")
	}
	return &cosi.CredentialInfo{S3: &cosi.S3CredentialInfo{AccessKeyId: keyID, AccessSecretKey: secretKey}}, nil
}

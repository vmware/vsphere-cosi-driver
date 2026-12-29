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
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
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

// supervisorBucketAccess returns the Supervisor copy of a guest BucketAccess with one
// entry in claims for each Supervisor claim it grants access to.
func (n supervisorNamer) supervisorBucketAccess(guest *cosiv1alpha2.BucketAccess,
	claims []cosiv1alpha2.BucketClaimAccess) (*cosiv1alpha2.BucketAccess, error) {
	meta, err := n.objectMeta(guest)
	if err != nil {
		return nil, err
	}
	return &cosiv1alpha2.BucketAccess{
		ObjectMeta: meta,
		Spec: cosiv1alpha2.BucketAccessSpec{
			BucketClaims:          claims,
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

// DriverGrantBucketAccess creates the Supervisor BucketAccess for the guest one,
// with an entry for each requested bucket, and returns the credentials the
// Supervisor issued. It returns Unavailable until the Supervisor has issued
// them, so the sidecar retries.
func (p *Provisioner) DriverGrantBucketAccess(ctx context.Context,
	req *cosi.DriverGrantBucketAccessRequest) (*cosi.DriverGrantBucketAccessResponse, error) {
	if err := checkS3Key(req.GetProtocol(), req.GetAuthenticationType()); err != nil {
		return nil, err
	}
	uid, err := accessUID(req.GetAccountId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	buckets := req.GetBuckets()
	if len(buckets) == 0 || len(buckets) > cositypes.MaxBucketsPerAccess {
		return nil, status.Errorf(codes.InvalidArgument, "an access needs between 1 and %d buckets",
			cositypes.MaxBucketsPerAccess)
	}
	guest, err := p.guest.FindBucketAccess(ctx, uid)
	if err != nil {
		return nil, guestReadError(err, "bucket access")
	}
	claims, err := p.supervisorClaimAccesses(ctx, guest, buckets)
	if err != nil {
		return nil, err
	}
	supervisorAccess, err := p.namer.supervisorBucketAccess(guest, claims)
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
	granted := make([]*cosi.DriverGrantBucketAccessResponse_AccessGrantedBucket, 0, len(buckets))
	for _, requested := range buckets {
		claimName, err := p.supervisorClaimName(requested.GetBucketId())
		if err != nil {
			return nil, err
		}
		info, err := p.supervisorBucketInfo(ctx, claimName)
		if err != nil {
			return nil, err
		}
		granted = append(granted, &cosi.DriverGrantBucketAccessResponse_AccessGrantedBucket{
			BucketId: requested.GetBucketId(), BucketInfo: info,
		})
	}
	p.log.Infow("bucket access is ready", "access", supervisorAccess.Name)
	return &cosi.DriverGrantBucketAccessResponse{Buckets: granted, Credentials: creds}, nil
}

// supervisorClaimAccesses returns the entries of the Supervisor access for the requested
// buckets, ordered by claim name so that a repeated grant builds the same list.
func (p *Provisioner) supervisorClaimAccesses(ctx context.Context, guest *cosiv1alpha2.BucketAccess,
	buckets []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket) ([]cosiv1alpha2.BucketClaimAccess, error) {
	claims := make([]cosiv1alpha2.BucketClaimAccess, 0, len(buckets))
	seen := make(map[string]bool, len(buckets))
	for _, requested := range buckets {
		claimName, err := p.supervisorClaimName(requested.GetBucketId())
		if err != nil {
			return nil, err
		}
		if seen[claimName] {
			return nil, status.Error(codes.InvalidArgument, "a bucket is listed twice")
		}
		seen[claimName] = true
		secretName, err := p.supervisorSecretName(ctx, guest, requested.GetBucketId())
		if err != nil {
			return nil, err
		}
		claims = append(claims, cosiv1alpha2.BucketClaimAccess{
			BucketClaimName: claimName,
			AccessModes: cosiv1alpha2.BucketAccessModes{
				ObjectData:     apiAccessMode(requested.GetObjectDataAccessMode()),
				ObjectMetadata: apiAccessMode(requested.GetObjectMetadataAccessMode()),
				BucketMetadata: apiAccessMode(requested.GetBucketMetadataAccessMode()),
			},
			AccessSecretName: secretName,
		})
	}
	slices.SortFunc(claims, func(a, b cosiv1alpha2.BucketClaimAccess) int {
		return strings.Compare(a.BucketClaimName, b.BucketClaimName)
	})
	return claims, nil
}

// supervisorSecretName returns the Supervisor Secret name for the access Secret that the
// guest access names for the claim behind bucketID.
func (p *Provisioner) supervisorSecretName(ctx context.Context, guest *cosiv1alpha2.BucketAccess,
	bucketID string) (string, error) {
	uid, err := claimUID(bucketID)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	ref, err := p.guestBucketRef(ctx, bucketID, uid)
	if err != nil {
		return "", err
	}
	if ref.Namespace != guest.Namespace {
		return "", status.Error(codes.FailedPrecondition, "the bucket claim is not in the namespace of the bucket access")
	}
	for _, entry := range guest.Spec.BucketClaims {
		if entry.BucketClaimName != ref.Name {
			continue
		}
		name, err := p.namer.accessSecretName(guest.Namespace, entry.AccessSecretName)
		if errors.Is(err, errAccessSecretName) {
			return "", status.Error(codes.InvalidArgument,
				"the access secret name is too long or invalid once the Supervisor prefixes it with the cluster UID and the namespace")
		}
		if err != nil {
			return "", status.Error(codes.Internal, "unable to name the Supervisor access secret")
		}
		return name, nil
	}
	return "", status.Error(codes.FailedPrecondition, "the bucket access does not list the claim of the bucket")
}

// checkExistingAccess returns nil if the Supervisor access that already has the
// name of want was made for the same claims, modes, Secret names, class and protocol, and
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
// same grant, whatever the order of their claims.
func sameAccessRequest(have, want cosiv1alpha2.BucketAccessSpec) bool {
	if have.BucketAccessClassName != want.BucketAccessClassName || have.Protocol != want.Protocol ||
		len(have.BucketClaims) != len(want.BucketClaims) {
		return false
	}
	wanted := make(map[string]cosiv1alpha2.BucketClaimAccess, len(want.BucketClaims))
	for _, claim := range want.BucketClaims {
		wanted[claim.BucketClaimName] = claim
	}
	for _, claim := range have.BucketClaims {
		if w, ok := wanted[claim.BucketClaimName]; !ok || w != claim {
			return false
		}
	}
	return true
}

// DriverRevokeBucketAccess deletes the Supervisor BucketAccess. It returns
// Unavailable until the access is gone, so the sidecar does not report the
// grant revoked while the Supervisor still holds the credentials. An access
// that is already gone is success.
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
	_, err = p.supervisor.GetBucketAccess(ctx, accessName)
	if err == nil {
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

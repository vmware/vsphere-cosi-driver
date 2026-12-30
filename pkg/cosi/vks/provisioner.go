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

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	cosiv1alpha2 "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"
	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/vks/config"
)

// guestBucketPrefix starts the name the sidecar gives a Bucket it creates for a
// claim: the prefix followed by the claim UID.
const guestBucketPrefix = "bc-"

// errNotGuestBucketID reports a bucket ID that is not a dynamically provisioned
// guest Bucket name.
var errNotGuestBucketID = errors.New("bucket ID is not a name of the form bc-<claim UID>")

// Provisioner serves the COSI Provisioner RPCs for a VKS cluster by creating
// and deleting the BucketClaim that hosts each guest bucket on the Supervisor.
type Provisioner struct {
	cosi.UnimplementedProvisionerServer

	guest      GuestClient
	supervisor SupervisorClient
	namer      supervisorNamer
	log        *zap.SugaredLogger
}

// NewProvisioner returns a Provisioner for the cluster identified by cluster.
func NewProvisioner(guest GuestClient, supervisor SupervisorClient,
	cluster config.ClusterIdentity, log *zap.SugaredLogger) (*Provisioner, error) {
	namer, err := newSupervisorNamer(cluster)
	if err != nil {
		return nil, err
	}
	return &Provisioner{guest: guest, supervisor: supervisor, namer: namer, log: log}, nil
}

// claimUID returns the guest claim UID that a bucket ID names.
func claimUID(bucketID string) (types.UID, error) {
	uid, ok := strings.CutPrefix(bucketID, guestBucketPrefix)
	if !ok || !config.IsCanonicalUID(types.UID(uid)) {
		return "", errNotGuestBucketID
	}
	return types.UID(uid), nil
}

// DriverGenerateBucketId returns the bucket name as the bucket ID, so that
// every later call can find the claim from the ID alone.
func (p *Provisioner) DriverGenerateBucketId(_ context.Context,
	req *cosi.DriverGenerateBucketIdRequest) (*cosi.DriverGenerateBucketIdResponse, error) {
	if _, err := claimUID(req.GetName()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &cosi.DriverGenerateBucketIdResponse{BucketId: req.GetName()}, nil
}

// DriverCreateBucket creates the Supervisor claim for the guest claim that owns
// the bucket. It returns Unavailable until the Supervisor reports the bucket,
// so the sidecar retries.
func (p *Provisioner) DriverCreateBucket(ctx context.Context,
	req *cosi.DriverCreateBucketRequest) (*cosi.DriverCreateBucketResponse, error) {
	uid, err := claimUID(req.GetBucketId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	guestClaim, err := p.guestClaim(ctx, req.GetBucketId(), uid)
	if err != nil {
		return nil, err
	}
	supervisorClaim, err := p.namer.supervisorBucketClaim(guestClaim)
	if errors.Is(err, errExistingBucketName) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "unable to build the Supervisor bucket claim")
	}
	if err := p.supervisor.CreateBucketClaim(ctx, supervisorClaim); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			p.log.Errorw("unable to create the Supervisor bucket claim", "claim", supervisorClaim.Name, "error", err)
			return nil, status.Error(codes.Unavailable, "unable to create the Supervisor bucket claim")
		}
		if err := p.checkExistingClaim(ctx, supervisorClaim); err != nil {
			return nil, err
		}
	}
	info, err := p.supervisorBucketInfo(ctx, supervisorClaim.Name)
	if err != nil {
		return nil, err
	}
	p.log.Infow("bucket is ready", "claim", supervisorClaim.Name)
	return &cosi.DriverCreateBucketResponse{BucketInfo: info}, nil
}

// checkExistingClaim returns nil if the Supervisor claim that already has the
// name of want was made for the same class and protocols, and AlreadyExists if
// it was made for something else.
func (p *Provisioner) checkExistingClaim(ctx context.Context, want *cosiv1alpha2.BucketClaim) error {
	have, err := p.supervisor.GetBucketClaim(ctx, want.Name)
	if apierrors.IsNotFound(err) {
		return status.Error(codes.Unavailable, "the Supervisor bucket claim was deleted")
	}
	if err != nil {
		return status.Error(codes.Unavailable, "unable to read the Supervisor bucket claim")
	}
	if have.Spec.BucketClassName != want.Spec.BucketClassName || !slices.Equal(have.Spec.Protocols, want.Spec.Protocols) {
		return status.Error(codes.AlreadyExists, "the Supervisor bucket claim exists with a different class or protocols")
	}
	return nil
}

// DriverGetBucket returns the information of a bucket that already exists.
func (p *Provisioner) DriverGetBucket(ctx context.Context,
	req *cosi.DriverGetBucketRequest) (*cosi.DriverGetBucketResponse, error) {
	claimName, err := p.supervisorClaimName(req.GetBucketId())
	if err != nil {
		return nil, err
	}
	info, err := p.supervisorBucketInfo(ctx, claimName)
	if err != nil {
		return nil, err
	}
	return &cosi.DriverGetBucketResponse{BucketInfo: info}, nil
}

// DriverDeleteBucket deletes the Supervisor claim. It returns Unavailable until
// the claim is gone, so the sidecar keeps the guest Bucket while the Supervisor
// still holds the bucket behind it, and carries the Supervisor's error if the
// claim or its bound Bucket reports one. A claim that is already gone is
// success.
func (p *Provisioner) DriverDeleteBucket(ctx context.Context,
	req *cosi.DriverDeleteBucketRequest) (*cosi.DriverDeleteBucketResponse, error) {
	claimName, err := p.supervisorClaimName(req.GetBucketId())
	if err != nil {
		return nil, err
	}
	if err := p.supervisor.DeleteBucketClaim(ctx, claimName); err != nil && !apierrors.IsNotFound(err) {
		p.log.Errorw("unable to delete the Supervisor bucket claim", "claim", claimName, "error", err)
		return nil, status.Error(codes.Unavailable, "unable to delete the Supervisor bucket claim")
	}
	have, err := p.supervisor.GetBucketClaim(ctx, claimName)
	if err == nil {
		if have.Status.Error != nil {
			return nil, p.supervisorError("bucket claim", claimName, have.Status.Error)
		}
		if failure := p.boundBucketError(ctx, have.Status.BoundBucketName); failure != nil {
			return nil, p.supervisorError("bucket", have.Status.BoundBucketName, failure)
		}
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket claim is still being deleted")
	}
	if !apierrors.IsNotFound(err) {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor bucket claim")
	}
	p.log.Infow("bucket is deleted", "claim", claimName)
	return &cosi.DriverDeleteBucketResponse{}, nil
}

// boundBucketError returns the error on the Supervisor Bucket behind a deleting
// claim. The Supervisor claim controller clears the claim's own error once
// deletion starts, so a backend failure such as a non-empty bucket is recorded
// only on the Bucket. A Bucket that cannot be read is treated as having no
// error; the caller still reports Unavailable.
func (p *Provisioner) boundBucketError(ctx context.Context, name string) *cosiv1alpha2.TimestampedError {
	if name == "" {
		return nil
	}
	bucket, err := p.supervisor.GetBucket(ctx, name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			p.log.Warnw("unable to read the Supervisor bucket", "bucket", name, "error", err)
		}
		return nil
	}
	return bucket.Status.Error
}

// supervisorClaimName returns the name of the Supervisor claim for a bucket ID.
func (p *Provisioner) supervisorClaimName(bucketID string) (string, error) {
	uid, err := claimUID(bucketID)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	claimName, err := p.namer.name(uid)
	if err != nil {
		return "", status.Error(codes.Internal, "unable to name the Supervisor bucket claim")
	}
	return claimName, nil
}

// guestClaim returns the guest claim that the guest Bucket bucketName belongs to.
func (p *Provisioner) guestClaim(ctx context.Context, bucketName string,
	uid types.UID) (*cosiv1alpha2.BucketClaim, error) {
	bucket, err := p.guest.GetBucket(ctx, bucketName)
	if err != nil {
		return nil, guestReadError(err, "bucket")
	}
	ref := bucket.Spec.BucketClaimRef
	if ref.UID != uid {
		return nil, status.Error(codes.FailedPrecondition, "the bucket does not belong to the claim its name refers to")
	}
	claim, err := p.guest.GetBucketClaim(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, guestReadError(err, "bucket claim")
	}
	if claim.UID != uid {
		return nil, status.Error(codes.FailedPrecondition, "the bucket claim was replaced")
	}
	return claim, nil
}

func guestReadError(err error, what string) error {
	if apierrors.IsNotFound(err) {
		return status.Error(codes.NotFound, "the guest "+what+" does not exist")
	}
	return status.Error(codes.Unavailable, "unable to read the guest "+what)
}

// supervisorBucketInfo returns the S3 information of the bucket behind a
// Supervisor claim, or Unavailable while the Supervisor has not made it ready.
func (p *Provisioner) supervisorBucketInfo(ctx context.Context, claimName string) (*cosi.BucketInfo, error) {
	claim, err := p.supervisor.GetBucketClaim(ctx, claimName)
	if apierrors.IsNotFound(err) {
		return nil, status.Error(codes.NotFound, "the Supervisor bucket claim does not exist")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor bucket claim")
	}
	if claim.Status.Error != nil {
		return nil, p.supervisorError("bucket claim", claimName, claim.Status.Error)
	}
	if !provisioned(claim.Status.Conditions, claim.Status.ReadyToUse) || claim.Status.BoundBucketName == "" {
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket claim is not ready")
	}
	bucket, err := p.supervisor.GetBucket(ctx, claim.Status.BoundBucketName)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "unable to read the Supervisor bucket")
	}
	return toRPCBucketInfo(bucket)
}

// maxSupervisorMessage is the most characters of a Supervisor error message
// that are passed on.
const maxSupervisorMessage = 512

// supervisorError returns the error for a Supervisor object, named name, whose
// status reports failure. Its message goes to the guest object so that the
// cause is visible there. The code stays Unavailable because the Supervisor
// controller clears the error when the object recovers, so the sidecar must
// keep retrying.
func (p *Provisioner) supervisorError(kind, name string, failure *cosiv1alpha2.TimestampedError) error {
	message := ptr.Deref(failure.Message, "")
	if runes := []rune(message); len(runes) > maxSupervisorMessage {
		message = string(runes[:maxSupervisorMessage]) + "..."
	}
	p.log.Warnw("the Supervisor "+kind+" reports an error", "name", name, "message", message)
	if message == "" {
		return status.Error(codes.Unavailable, "the Supervisor "+kind+" reports an error")
	}
	return status.Error(codes.Unavailable, "the Supervisor "+kind+" reports an error: "+message)
}

// toRPCBucketInfo maps the bucket information the Supervisor sidecar published
// to the RPC message.
func toRPCBucketInfo(bucket *cosiv1alpha2.Bucket) (*cosi.BucketInfo, error) {
	info := bucket.Status.BucketInfo
	name := info[string(cosiv1alpha2.BucketInfoVar_S3_BucketName)]
	if name == "" {
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket has no S3 information yet")
	}
	style, err := toRPCAddressingStyle(info[string(cosiv1alpha2.BucketInfoVar_S3_AddressingStyle)])
	if err != nil {
		return nil, err
	}
	return &cosi.BucketInfo{
		S3: &cosi.S3BucketInfo{
			BucketName:      name,
			Endpoint:        info[string(cosiv1alpha2.BucketInfoVar_S3_Endpoint)],
			Region:          info[string(cosiv1alpha2.BucketInfoVar_S3_Region)],
			AddressingStyle: style,
		},
	}, nil
}

// The values the Supervisor bucket info uses for the S3 addressing style.
const (
	addressingStylePath    = "path"
	addressingStyleVirtual = "virtual"
)

// toRPCAddressingStyle maps the style published on the Supervisor bucket to the
// RPC message. The sidecar requires one, so a missing value is retried.
func toRPCAddressingStyle(value string) (*cosi.S3AddressingStyle, error) {
	switch value {
	case addressingStylePath:
		return &cosi.S3AddressingStyle{Style: cosi.S3AddressingStyle_PATH}, nil
	case addressingStyleVirtual:
		return &cosi.S3AddressingStyle{Style: cosi.S3AddressingStyle_VIRTUAL}, nil
	case "":
		return nil, status.Error(codes.Unavailable, "the Supervisor bucket has no S3 addressing style yet")
	default:
		return nil, status.Errorf(codes.Internal, "the Supervisor bucket reports the unknown S3 addressing style %q", value)
	}
}

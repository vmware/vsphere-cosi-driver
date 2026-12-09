"""The BucketAccess permission contract, written independently of the driver.

`expected_allowed` is the oracle for the access-matrix smoke test. It states, from
the COSI access-mode semantics and the VBOSS policy model, which S3 operations a key
may perform for one (objectData, objectMetadata, bucketMetadata) combination. It must
not import or mirror the driver's policy builder: the test is worthless if the oracle
and the implementation share a bug.

Rules encoded here:
  * objectData ReadOnly      -> GetObject, ListBucket (HeadBucket, ListObjectsV2)
  * objectData WriteOnly     -> PutObject and multipart upload, part listing, abort
  * objectData ReadWrite     -> both, plus DeleteObject
  * objectMetadata R/W/RW    -> Get/Put/Delete object tagging (Delete only with RW)
  * bucketMetadata R/W/RW    -> Get/Put bucket tagging; DeleteBucketTagging is
                                authorized by PutBucketTagging (there is no separate
                                policy action), so it follows Put
  * a category left unset gets no access (it does not default to ReadOnly)
  * nothing else is ever granted: policies, ACLs, versioning, location, bucket
    listing, deleting the bucket, other buckets
"""

import itertools

UNSET, READ, WRITE, READWRITE = "N", "R", "W", "X"
MODE_NAMES = {UNSET: None, READ: "ReadOnly", WRITE: "WriteOnly", READWRITE: "ReadWrite"}
MODES = (UNSET, READ, WRITE, READWRITE)

# HTTP statuses that mean "the request was not performed": 403 is a policy denial; 405 and
# 501 mean this VBOSS does not implement the API at all (it does not implement
# Get/PutBucketAcl or PutBucketVersioning), so those calls can never succeed either.
REFUSED = (403, 405, 501)


def is_refused(status):
    return status in REFUSED


# Operations a combination may legitimately perform, in probe order.
GRANTABLE_OPS = (
    "HeadBucket", "ListObjectsV2", "GetObject", "PutObject", "DeleteObject",
    "CreateMultipartUpload", "UploadPart", "ListParts", "AbortMultipartUpload",
    "GetObjectTagging", "PutObjectTagging", "DeleteObjectTagging",
    "GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging",
)

# Operations no BucketAccess may ever perform, whatever its modes.
NEVER_ALLOWED_OPS = (
    "ListMultipartUploads", "GetBucketLocation", "PutBucketPolicy", "GetBucketPolicy",
    "PutBucketAcl", "GetBucketAcl", "PutBucketVersioning", "DeleteBucket", "ListAllMyBuckets",
)

# Operations against a different bucket in the same account.
OTHER_BUCKET_OPS = ("OtherBucketHead", "OtherBucketList", "OtherBucketGet", "OtherBucketPut")

ALL_OPS = GRANTABLE_OPS + NEVER_ALLOWED_OPS + OTHER_BUCKET_OPS


def combinations():
    """Every (objectData, objectMetadata, bucketMetadata) combination: 4^3 = 64."""
    return list(itertools.product(MODES, repeat=3))


def combo_id(data, object_metadata, bucket_metadata):
    return f"{data}{object_metadata}{bucket_metadata}"


def access_modes(data, object_metadata, bucket_metadata):
    """The BucketAccess `accessModes` for a combination; unset categories are omitted."""
    modes = {}
    for key, mode in (
        ("objectData", data), ("objectMetadata", object_metadata), ("bucketMetadata", bucket_metadata),
    ):
        if MODE_NAMES[mode]:
            modes[key] = MODE_NAMES[mode]
    return modes


def expected_allowed(data, object_metadata, bucket_metadata):
    """Operations that must be authorized for the combination; every other op must be denied."""
    allowed = set()
    if data in (READ, READWRITE):
        allowed |= {"GetObject", "ListObjectsV2", "HeadBucket"}
    if data in (WRITE, READWRITE):
        allowed |= {
            "PutObject", "CreateMultipartUpload", "UploadPart", "ListParts", "AbortMultipartUpload",
        }
    if data == READWRITE:
        allowed.add("DeleteObject")
    if object_metadata in (READ, READWRITE):
        allowed.add("GetObjectTagging")
    if object_metadata in (WRITE, READWRITE):
        allowed.add("PutObjectTagging")
    if object_metadata == READWRITE:
        allowed.add("DeleteObjectTagging")
    if bucket_metadata in (READ, READWRITE):
        allowed.add("GetBucketTagging")
    if bucket_metadata in (WRITE, READWRITE):
        allowed |= {"PutBucketTagging", "DeleteBucketTagging"}
    return allowed


def expected_denied(data, object_metadata, bucket_metadata):
    return set(ALL_OPS) - expected_allowed(data, object_metadata, bucket_metadata)

# BucketAccess end-to-end tests

These tests check the permission contract of a BucketAccess with a real S3 workload, not by
reading the generated policy. A probe runs in a pod in the test namespace with the issued credentials and signs requests
exactly as an application would. One runner pod lives for the whole session and each probe is an exec into it. The expected behavior lives in `support/oracle.py` and is never
imported from the driver, so the oracle and the implementation cannot share a bug.

## Layout

Tests are grouped by what they prove.

```
bucketaccess/
  conftest.py       fixtures: env, the 63-access matrix, multi_access_class
  permissions/      what a key may and may not do
  access_shapes/    how a BucketAccess is composed
  lifecycle/        create, revoke, delete
  resilience/       driver restart, credential rotation
  isolation/        which namespace and store may use which bucket
  provisioning/     bucket creation, deletion and cleanup
  support/
    oracle.py       independent model of what each accessModes combination may do
    s3_probe.py     the in-pod workload (standard library only, SigV4)
    workload.py     run_probe, request builders (put_object, ...), result parsing
    resources.py    temporary_claim, bucket_access, delete_bucket_access, access_body
    credentials.py  read the keys COSI issues and the driver's service credential
    rollout.py      restart the driver or the COSI controller
    policy.py       change or remove the namespace's ObjectStoreAccessPolicy, restored afterwards
    sweep.py        remove leftovers of an interrupted run
    environment.py, modes.py, k8s.py
```

Each folder has a marker of the same name (`permissions`, `access_shapes`, `lifecycle`,
`resilience`, `isolation`, `provisioning`), and everything has `bucketaccess`.

```bash
# everything (63 users)
make test-e2e ARGS="-m bucketaccess"
# one area
make test-e2e ARGS="-m 'bucketaccess and permissions'"
# the opt-in scale scenario (N accesses on one bucket)
COSI_SMOKE_SCALE=100 make test-e2e ARGS="-m bucketaccess smoke/bucketaccess/lifecycle/test_scale.py"
```

The oracle and the probe's request signing are unit-tested without a cluster in
`test/e2e/unit/test_access_matrix.py`. Only S3 with Key authentication is supported; the tests in
`access_shapes/` check that everything else is refused. One run at a time per namespace: the
start-of-run sweep removes `pytest-cosi-*` leftovers.

## The access-mode matrix

**What it is.** A BucketAccess carries three independent access modes, one per category of S3
operation. Each mode is `unset`, `ReadOnly`, `WriteOnly` or `ReadWrite`, so there are 4 x 4 x 4 = 64
combinations. All-unset is refused (see `access_shapes/test_empty_access_modes.py`), which leaves **63
combinations that grant something**. The suite creates one BucketAccess for each, on one shared bucket.

| Category | Covers | Resource |
| --- | --- | --- |
| `objectData` | reading, writing and deleting object bytes, listing the bucket, multipart upload | `bucket/*` and the bucket (for `ListBucket`) |
| `objectMetadata` | object tags | `bucket/*` |
| `bucketMetadata` | bucket tags | the bucket |

**Combination ID.** Three letters in the order data, object metadata, bucket metadata. `N` = unset,
`R` = ReadOnly, `W` = WriteOnly, `X` = ReadWrite. So `RNX` is data ReadOnly, object metadata unset, bucket
metadata ReadWrite, and `XXX` is ReadWrite everywhere.

**What each mode grants** (this is the whole oracle in `support/oracle.py`):

| Category | ReadOnly | WriteOnly | ReadWrite | unset |
| --- | --- | --- | --- | --- |
| `objectData` | `GetObject`, `ListObjectsV2`, `HeadBucket` | `PutObject`, `CreateMultipartUpload`, `UploadPart`, `ListParts`, `AbortMultipartUpload` | both columns, plus `DeleteObject` | nothing |
| `objectMetadata` | `GetObjectTagging` | `PutObjectTagging` | Get, Put and `DeleteObjectTagging` | nothing |
| `bucketMetadata` | `GetBucketTagging` | `PutBucketTagging` and `DeleteBucketTagging` | all three | nothing |

`DeleteBucketTagging` follows `PutBucketTagging`: the object store has no separate action for it. A
category left unset grants nothing; it does not default to ReadOnly.

**Never granted, whatever the modes:** `ListMultipartUploads`, `GetBucketLocation`,
`Get/PutBucketPolicy`, `Get/PutBucketAcl`, `PutBucketVersioning`, `DeleteBucket`, `ListAllMyBuckets`,
and any call against another bucket in the same account (`head`, `list`, `get`, `put`).

**How it is checked, three ways** (each catches a different bug):

| Check | Test | Compares |
| --- | --- | --- |
| Behavior | `permissions/test_granted_operations.py` | Live status of every operation, per key, with the oracle: 63 keys x 28 operations |
| Stored policy | `permissions/test_stored_policies.py` | The inline policy stored for each user: no wildcard, no non-S3 action, no action the store lacks, one bucket resource |
| Meaning | `permissions/test_mode_semantics.py`, `test_refused_operations.py` | Read-only cannot write, write-only cannot read, unset grants nothing, nothing administrative is reachable |

**What counts as refused.** `403` is a policy denial. `405` and `501` mean the object store does not
implement the API at all (it does not implement `Get/PutBucketAcl` or `PutBucketVersioning`), so those
calls can never succeed either. Any other status means the call was authorized: a missing key or tag
set returns `404`, which still proves the policy let the call through. A granted call must not return
a `5xx`.

**How the run is built.** Once per session: one claim for the shared bucket, one more for the "other"
bucket, and 63 BucketAccess objects. The sidecar provisions one access at a time, so this setup takes
a couple of minutes. Then a single probe per combination exercises every operation using that
combination's own key. The seed object is written with the all-ReadWrite key (`XXX`) and deleted again.

**Reading the table.** `G`, `P`, `D` in the tag columns mean get, put and delete; `-` means not granted.
Generated from `support/oracle.py`, and checked by `test/e2e/unit/test_access_matrix.py`, so it cannot
drift from what the tests expect.

<!-- matrix:start -->
| ID | objectData | objectMetadata | bucketMetadata | read data | write data | delete object | object tags | bucket tags | operations |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `NNR` | unset | unset | ReadOnly | - | - | - | none | G-- | 1 of 15 |
| `NNW` | unset | unset | WriteOnly | - | - | - | none | -PD | 2 of 15 |
| `NNX` | unset | unset | ReadWrite | - | - | - | none | GPD | 3 of 15 |
| `NRN` | unset | ReadOnly | unset | - | - | - | G-- | none | 1 of 15 |
| `NRR` | unset | ReadOnly | ReadOnly | - | - | - | G-- | G-- | 2 of 15 |
| `NRW` | unset | ReadOnly | WriteOnly | - | - | - | G-- | -PD | 3 of 15 |
| `NRX` | unset | ReadOnly | ReadWrite | - | - | - | G-- | GPD | 4 of 15 |
| `NWN` | unset | WriteOnly | unset | - | - | - | -P- | none | 1 of 15 |
| `NWR` | unset | WriteOnly | ReadOnly | - | - | - | -P- | G-- | 2 of 15 |
| `NWW` | unset | WriteOnly | WriteOnly | - | - | - | -P- | -PD | 3 of 15 |
| `NWX` | unset | WriteOnly | ReadWrite | - | - | - | -P- | GPD | 4 of 15 |
| `NXN` | unset | ReadWrite | unset | - | - | - | GPD | none | 3 of 15 |
| `NXR` | unset | ReadWrite | ReadOnly | - | - | - | GPD | G-- | 4 of 15 |
| `NXW` | unset | ReadWrite | WriteOnly | - | - | - | GPD | -PD | 5 of 15 |
| `NXX` | unset | ReadWrite | ReadWrite | - | - | - | GPD | GPD | 6 of 15 |
| `RNN` | ReadOnly | unset | unset | yes | - | - | none | none | 3 of 15 |
| `RNR` | ReadOnly | unset | ReadOnly | yes | - | - | none | G-- | 4 of 15 |
| `RNW` | ReadOnly | unset | WriteOnly | yes | - | - | none | -PD | 5 of 15 |
| `RNX` | ReadOnly | unset | ReadWrite | yes | - | - | none | GPD | 6 of 15 |
| `RRN` | ReadOnly | ReadOnly | unset | yes | - | - | G-- | none | 4 of 15 |
| `RRR` | ReadOnly | ReadOnly | ReadOnly | yes | - | - | G-- | G-- | 5 of 15 |
| `RRW` | ReadOnly | ReadOnly | WriteOnly | yes | - | - | G-- | -PD | 6 of 15 |
| `RRX` | ReadOnly | ReadOnly | ReadWrite | yes | - | - | G-- | GPD | 7 of 15 |
| `RWN` | ReadOnly | WriteOnly | unset | yes | - | - | -P- | none | 4 of 15 |
| `RWR` | ReadOnly | WriteOnly | ReadOnly | yes | - | - | -P- | G-- | 5 of 15 |
| `RWW` | ReadOnly | WriteOnly | WriteOnly | yes | - | - | -P- | -PD | 6 of 15 |
| `RWX` | ReadOnly | WriteOnly | ReadWrite | yes | - | - | -P- | GPD | 7 of 15 |
| `RXN` | ReadOnly | ReadWrite | unset | yes | - | - | GPD | none | 6 of 15 |
| `RXR` | ReadOnly | ReadWrite | ReadOnly | yes | - | - | GPD | G-- | 7 of 15 |
| `RXW` | ReadOnly | ReadWrite | WriteOnly | yes | - | - | GPD | -PD | 8 of 15 |
| `RXX` | ReadOnly | ReadWrite | ReadWrite | yes | - | - | GPD | GPD | 9 of 15 |
| `WNN` | WriteOnly | unset | unset | - | yes | - | none | none | 5 of 15 |
| `WNR` | WriteOnly | unset | ReadOnly | - | yes | - | none | G-- | 6 of 15 |
| `WNW` | WriteOnly | unset | WriteOnly | - | yes | - | none | -PD | 7 of 15 |
| `WNX` | WriteOnly | unset | ReadWrite | - | yes | - | none | GPD | 8 of 15 |
| `WRN` | WriteOnly | ReadOnly | unset | - | yes | - | G-- | none | 6 of 15 |
| `WRR` | WriteOnly | ReadOnly | ReadOnly | - | yes | - | G-- | G-- | 7 of 15 |
| `WRW` | WriteOnly | ReadOnly | WriteOnly | - | yes | - | G-- | -PD | 8 of 15 |
| `WRX` | WriteOnly | ReadOnly | ReadWrite | - | yes | - | G-- | GPD | 9 of 15 |
| `WWN` | WriteOnly | WriteOnly | unset | - | yes | - | -P- | none | 6 of 15 |
| `WWR` | WriteOnly | WriteOnly | ReadOnly | - | yes | - | -P- | G-- | 7 of 15 |
| `WWW` | WriteOnly | WriteOnly | WriteOnly | - | yes | - | -P- | -PD | 8 of 15 |
| `WWX` | WriteOnly | WriteOnly | ReadWrite | - | yes | - | -P- | GPD | 9 of 15 |
| `WXN` | WriteOnly | ReadWrite | unset | - | yes | - | GPD | none | 8 of 15 |
| `WXR` | WriteOnly | ReadWrite | ReadOnly | - | yes | - | GPD | G-- | 9 of 15 |
| `WXW` | WriteOnly | ReadWrite | WriteOnly | - | yes | - | GPD | -PD | 10 of 15 |
| `WXX` | WriteOnly | ReadWrite | ReadWrite | - | yes | - | GPD | GPD | 11 of 15 |
| `XNN` | ReadWrite | unset | unset | yes | yes | yes | none | none | 9 of 15 |
| `XNR` | ReadWrite | unset | ReadOnly | yes | yes | yes | none | G-- | 10 of 15 |
| `XNW` | ReadWrite | unset | WriteOnly | yes | yes | yes | none | -PD | 11 of 15 |
| `XNX` | ReadWrite | unset | ReadWrite | yes | yes | yes | none | GPD | 12 of 15 |
| `XRN` | ReadWrite | ReadOnly | unset | yes | yes | yes | G-- | none | 10 of 15 |
| `XRR` | ReadWrite | ReadOnly | ReadOnly | yes | yes | yes | G-- | G-- | 11 of 15 |
| `XRW` | ReadWrite | ReadOnly | WriteOnly | yes | yes | yes | G-- | -PD | 12 of 15 |
| `XRX` | ReadWrite | ReadOnly | ReadWrite | yes | yes | yes | G-- | GPD | 13 of 15 |
| `XWN` | ReadWrite | WriteOnly | unset | yes | yes | yes | -P- | none | 10 of 15 |
| `XWR` | ReadWrite | WriteOnly | ReadOnly | yes | yes | yes | -P- | G-- | 11 of 15 |
| `XWW` | ReadWrite | WriteOnly | WriteOnly | yes | yes | yes | -P- | -PD | 12 of 15 |
| `XWX` | ReadWrite | WriteOnly | ReadWrite | yes | yes | yes | -P- | GPD | 13 of 15 |
| `XXN` | ReadWrite | ReadWrite | unset | yes | yes | yes | GPD | none | 12 of 15 |
| `XXR` | ReadWrite | ReadWrite | ReadOnly | yes | yes | yes | GPD | G-- | 13 of 15 |
| `XXW` | ReadWrite | ReadWrite | WriteOnly | yes | yes | yes | GPD | -PD | 14 of 15 |
| `XXX` | ReadWrite | ReadWrite | ReadWrite | yes | yes | yes | GPD | GPD | 15 of 15 |
<!-- matrix:end -->

## What each file proves

### permissions/

| File | What it proves |
| --- | --- |
| `test_granted_operations.py` | Each of the 63 keys can do exactly what its modes grant: every granted operation is authorized and every other one, including all non-compliant reads and writes, is refused; no granted call returns a 5xx |
| `test_refused_operations.py` | No key reaches another bucket in the account, and none can change policy, ACL, versioning or location, list uploads or buckets, or delete the bucket |
| `test_mode_semantics.py` | Read-only cannot write, write-only cannot read, an unset category grants nothing, and `DeleteBucketTagging` follows `PutBucketTagging` |
| `test_stored_policies.py` | The inline policy stored for each of the 63 users has no wildcard, no non-S3 action, none of the actions the store does not implement, and only the claim's bucket as a resource. This separates "not granted" from "API not implemented" |
| `test_data_round_trip.py` | Bytes written are the bytes read through other keys; a ranged read, a listing and a delete behave; a write-only key overwrites but cannot read |
| `test_object_lifecycle.py` | Multipart upload, copy, presigned URLs and unicode object tags work through issued keys; read-only keys cannot write, copy, complete or retag |

### access_shapes/

| File | What it proves |
| --- | --- |
| `test_multi_bucket_access.py` | With `MultipleBuckets`, one BucketAccess over several claims applies each bucket's own modes (A read-only, B read-write, C not listed) with one credential; the policy covers 3 and 8 buckets and nothing else |
| `test_single_bucket_class.py` | With `SingleBucket` (the default) the COSI controller refuses an access over two claims before the driver is called; no key or user is created |
| `test_empty_access_modes.py` | An access with no mode is refused and issues no key |
| `test_unsupported_access_types.py` | `Azure` and `GCS` protocols and `ServiceAccount` authentication are refused and issue no key |

### lifecycle/

| File | What it proves |
| --- | --- |
| `test_revoke_isolation.py` | Deleting one BucketAccess stops its key; other accesses on the bucket keep their modes |
| `test_concurrent_accesses.py` | 10 accesses created at once with a driver restart mid-way all become ready with distinct keys, then delete cleanly together |
| `test_scale.py` | Opt-in: N accesses on one bucket become ready and a sample of keys works |

### resilience/

| File | What it proves |
| --- | --- |
| `test_driver_restart.py` | One driver restart, observed by five tests: issued keys stay, what each key can do stays, a policy weakened behind the driver's back is restored, and all 63 matrix keys and results are unchanged |
| `test_service_credential_rotation.py` | A wrong driver service credential blocks provisioning; restoring it recovers without a restart |

### provisioning/

| File | What it proves |
| --- | --- |
| `test_claim_deletion.py` | Deleting a claim waits for its accesses; the bucket and keys work until the access is gone; then everything is removed (xfail on the controller stall below) |
| `test_bucket_cleanup_without_policy.py` | A claim and its bucket are deleted when the ObjectStoreAccessPolicy is removed or narrowed |

### isolation/

| File | What it proves |
| --- | --- |
| `test_cross_namespace.py` | Keys from two namespaces on one store reach only their own bucket |
| `test_access_policy_enforcement.py` | The policy exists and is used: a claim and an access succeed when it allows the store, and are refused with `PermissionDenied` when it excludes the store or is missing; a refused access is granted once the policy is restored; an existing access can still be revoked without the policy |

Scope: access, permissions, S3 behavior, credentials (Secrets), the ObjectStoreAccessPolicy and
backend behavior, plus the bucket provisioning checks in `provisioning/` (claim and bucket deletion,
cleanup without a policy). Static buckets, deletion policy and namespace teardown are covered by the
Retain tests under `smoke/crs/`.

Not covered here: a driver started without a needed `svc-cosi` permission needs the
account root key (not available to the suite), and a multi-replica driver.

## Findings from live runs

- `GetBucketAcl`, `PutBucketAcl` and `PutBucketVersioning` return 405 (not implemented); the oracle counts 403, 405 and 501 as refused.
- Bucket tag values are stricter than object tag values: `&` is rejected with 400, and non-ASCII, `+` and `=` also failed in the lifecycle test, so it uses a plain bucket tag value.
- The COSI controller can leave a BucketClaim terminating after its BucketAccess is deleted (`issue-cosi-controller-claim-stuck-terminating`); only a controller restart clears it. `provisioning/test_claim_deletion.py` restarts the controller and reports xfail; `support/sweep.py` restarts it when that blocks cleanup of a leftover claim.
- Restarting `cosi-controller` with a rolling update deadlocks (host network, fixed ports, `maxUnavailable: 0`), so `restart_cosi_controller` deletes the pod instead.

## Cleanup rule

The driver never deletes objects, so a bucket that still holds one blocks its claim's deletion.
Every test removes what it writes (the matrix probe deletes its seed object; scenarios finish with
a `DELETE` using a key that may delete). If a run is killed, empty the buckets before deleting
leftover `pytest-cosi-*` claims.

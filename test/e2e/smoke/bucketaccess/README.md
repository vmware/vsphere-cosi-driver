# BucketAccess end-to-end tests

These tests check the permission contract of a BucketAccess with a real S3 workload, not by
reading the generated policy. A probe pod mounts the issued credentials and signs requests
exactly as an application would. The expected behavior lives in `support/oracle.py` and is never
imported from the driver, so the oracle and the implementation cannot share a bug.

## Layout

```
bucketaccess/
  conftest.py                  fixtures: env, matrix_accesses, matrix_results, multi_access_class
  support/
    oracle.py                  independent model of what each accessModes combination may do
    s3_probe.py                the in-pod workload (standard library only, SigV4)
    workload.py                run_probe, request builders (put_object, ...), result parsing
    resources.py               temporary_claim, bucket_access, delete_bucket_access, access_body
    credentials.py             read the keys COSI issues and the driver's service credential
    rollout.py                 restart the driver or the COSI controller
    environment.py, modes.py   the Env handle and named accessModes
    k8s.py                     lifecycle-suite helpers under public names
  matrix/                      every accessModes combination against the oracle
  scenarios/                   one BucketAccess behaviour per file
```

Markers: `bucketaccess` (all of these), `matrix`, `scenario`.

```bash
# everything (about 20 minutes: 63 users, many probe pods)
make test-e2e ARGS="-m bucketaccess"
# only the matrix, or only the scenarios
make test-e2e ARGS="-m 'bucketaccess and matrix'"
make test-e2e ARGS="-m 'bucketaccess and scenario'"
# the opt-in scale scenario (N accesses on one bucket)
COSI_SMOKE_SCALE=100 make test-e2e ARGS="-m bucketaccess smoke/bucketaccess/scenarios/test_scale.py"
```

The oracle and the probe's request signing are unit-tested without a cluster in
`test/e2e/unit/test_access_matrix.py`.

## Matrix

One claim and a second "other" claim (another bucket in the same account) are created, then 63
BucketAccess objects: every `(objectData, objectMetadata, bucketMetadata)` combination of
`unset | ReadOnly | WriteOnly | ReadWrite` (4^3 = 64, minus all-unset). One probe pod runs each key
through every operation. A refused call returns 403 (policy denial) or 405/501 (the API is not
implemented by the object store); any other status means the call was authorized (a missing key or
tag set is a 404, which still proves authorization).

| Group | Operations | Granted by |
| --- | --- | --- |
| Bucket and object data | `HeadBucket`, `ListObjectsV2`, `GetObject` | objectData ReadOnly or ReadWrite |
| | `PutObject`, `CreateMultipartUpload`, `UploadPart`, `ListParts`, `AbortMultipartUpload` | objectData WriteOnly or ReadWrite |
| | `DeleteObject` | objectData ReadWrite |
| Object metadata | `GetObjectTagging` / `PutObjectTagging` / `DeleteObjectTagging` | objectMetadata ReadOnly / WriteOnly / ReadWrite (Delete only with ReadWrite) |
| Bucket metadata | `GetBucketTagging` / `PutBucketTagging` | bucketMetadata ReadOnly / WriteOnly / ReadWrite |
| | `DeleteBucketTagging` | follows `PutBucketTagging` (there is no separate action) |
| Never granted | `ListMultipartUploads`, `GetBucketLocation`, `Get/PutBucketPolicy`, `Get/PutBucketAcl`, `PutBucketVersioning`, `DeleteBucket`, `ListAllMyBuckets` | nothing |
| Other bucket | head, list, get, put on a different bucket in the account | nothing |

| File | Test | What it proves |
| --- | --- | --- |
| `matrix/test_granted_operations.py` | `test_key_can_do_exactly_what_its_access_modes_grant[...]` (63) | Each granted operation is authorized and every other operation, including all non-compliant reads and writes, is refused |
| | `test_granted_operations_never_fail_with_a_server_error` | No granted call returns a 5xx |
| `matrix/test_refused_operations.py` | `test_no_combination_reaches_another_bucket` | Bucket isolation for all 63 keys |
| | `test_no_combination_can_administer_the_bucket` | No key changes policy, ACL, versioning or location, lists uploads or buckets, or deletes the bucket |
| `matrix/test_mode_semantics.py` | `test_read_only_data_cannot_write`, `test_write_only_data_cannot_read` | The read/write split, stated directly |
| | `test_categories_left_unset_grant_nothing` | A category missing from `accessModes` does not default to ReadOnly |
| | `test_delete_bucket_tagging_follows_put_bucket_tagging` | The tagging rule holds for all 63 keys |
| `matrix/test_empty_access_modes.py` | `test_access_without_any_mode_is_refused` | The all-unset combination is refused and issues no key |

## Scenarios

| File | What it proves |
| --- | --- |
| `scenarios/test_multi_bucket_access.py` | With `MultipleBuckets`, one BucketAccess over several claims applies each bucket's own modes (A read-only, B read-write, C not listed) and uses one credential; the policy covers 3 and 8 listed buckets and nothing else |
| `scenarios/test_single_bucket_class.py` | With `SingleBucket` (the default) the COSI controller refuses an access over two claims before the driver is called; no key or user is created |
| `scenarios/test_revoke_isolation.py` | Deleting one BucketAccess stops its key; other accesses on the bucket keep their modes |
| `scenarios/test_driver_restart.py` | A restart keeps issued keys and permissions (repeat grant); a policy weakened behind the driver's back is restored |
| `scenarios/test_objectstore_access_policy.py` | A namespace whose ObjectStoreAccessPolicy excludes the store gets `PermissionDenied`, and nothing is created |
| `scenarios/test_service_credential_rotation.py` | A wrong driver service credential blocks provisioning; restoring it recovers without a restart |
| `scenarios/test_claim_deletion.py` | Deleting a claim waits for its accesses; the bucket and keys work until the access is gone; then everything is removed (xfail on the controller stall below) |
| `scenarios/test_object_lifecycle.py` | Multipart upload, copy, presigned URLs and unicode object tags work through issued keys; read-only keys cannot write, copy, complete or retag |
| `scenarios/test_scale.py` | Opt-in: N accesses on one bucket become ready and a sample of keys works |

Not covered yet: one access across two namespaces, the 1000-user account cap, behaviour at the
inline-policy size limit, and a driver restart with all 63 matrix accesses present.

## Findings from live runs

- `GetBucketAcl`, `PutBucketAcl` and `PutBucketVersioning` return 405 (not implemented); the oracle counts 403, 405 and 501 as refused.
- Bucket tag values are stricter than object tag values: `&` is rejected with 400, and non-ASCII, `+` and `=` also failed in the lifecycle test, so it uses a plain bucket tag value.
- The COSI controller can leave a BucketClaim terminating after its BucketAccess is deleted. The claim is woken when the BucketAccess removes its reference annotation, but the BucketAccess is still listed at that moment, so the claim goes back to sleep and nothing wakes it again; only a controller restart clears it. `test_claim_deletion.py` restarts the controller and reports xfail.
- Restarting `cosi-controller` with a rolling update deadlocks (host network, fixed ports, `maxUnavailable: 0`), so `restart_cosi_controller` deletes the pod instead.

## Cleanup rule

The driver never deletes objects, so a bucket that still holds one blocks its claim's deletion.
Every test removes what it writes (the matrix probe deletes its seed object; scenarios finish with
a `DELETE` using a key that may delete). If a run is killed, empty the buckets before deleting
leftover `pytest-cosi-*` claims.

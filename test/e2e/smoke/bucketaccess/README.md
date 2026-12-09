# BucketAccess access matrix

`test_bucket_access_matrix.py` in this directory checks the permission contract of every
BucketAccess with a real S3 workload, not by reading the generated policy. The expected
behavior is written down in `access_matrix.py` and never imported from the driver, so the
oracle and the implementation cannot share a bug.

How it runs:

1. One BucketClaim and a second "other" BucketClaim (a second bucket in the same account).
2. 63 BucketAccess objects, one for every `(objectData, objectMetadata, bucketMetadata)`
   combination of `unset | ReadOnly | WriteOnly | ReadWrite` (4^3 = 64, minus all-unset).
3. One probe pod (`s3_probe.py`, standard library only) mounts every Secret and runs each
   key through every operation. A 403 means denied; any other status means the policy let
   the call through (a missing key or tag set is a 404, which still proves authorization).
4. The results are compared with the oracle, one test per combination.

Operations probed with every key:

| Group | Operations | Granted by |
| --- | --- | --- |
| Bucket and object data | `HeadBucket`, `ListObjectsV2` | objectData ReadOnly or ReadWrite |
| | `GetObject` | objectData ReadOnly or ReadWrite |
| | `PutObject`, `CreateMultipartUpload`, `UploadPart`, `ListParts`, `AbortMultipartUpload` | objectData WriteOnly or ReadWrite |
| | `DeleteObject` | objectData ReadWrite |
| Object metadata | `GetObjectTagging` / `PutObjectTagging` / `DeleteObjectTagging` | objectMetadata ReadOnly / WriteOnly / ReadWrite (Delete only with ReadWrite) |
| Bucket metadata | `GetBucketTagging` / `PutBucketTagging` | bucketMetadata ReadOnly / WriteOnly / ReadWrite |
| | `DeleteBucketTagging` | follows `PutBucketTagging` (VBOSS has no separate action) |
| Never granted | `ListMultipartUploads`, `GetBucketLocation`, `Get/PutBucketPolicy`, `Get/PutBucketAcl`, `PutBucketVersioning`, `DeleteBucket`, `ListAllMyBuckets` | nothing |
| Other bucket | head, list, get, put on a different bucket in the account | nothing |

What each test covers:

| Test | Matrix coverage |
| --- | --- |
| `test_key_can_do_exactly_what_its_access_modes_grant[...]` (63 cases) | Every combination: each granted operation is authorized and every other operation, including all non-compliant reads and writes, is refused |
| `test_granted_operations_do_not_fail_for_other_reasons` | No granted call returns a 5xx |
| `test_no_combination_reaches_another_bucket` | Bucket isolation for all 63 keys |
| `test_no_combination_can_administer_the_bucket` | No key can change policy, ACL, versioning, location, list uploads, list buckets or delete the bucket |
| `test_read_only_keys_cannot_write_and_write_only_keys_cannot_read` | The read/write split, stated directly |
| `test_unset_categories_grant_nothing` | A category left out of `accessModes` does not default to ReadOnly |
| `test_delete_bucket_tagging_follows_put_bucket_tagging` | The VBOSS tagging rule holds for all 63 keys |
| `test_access_without_any_mode_is_refused` | The all-unset combination is refused and issues no key |

Run only the matrix (it provisions 63 users and one pod; allow about ten minutes):

```bash
make test-e2e ARGS="-m smoke smoke/bucketaccess/test_bucket_access_matrix.py"
```

The oracle and the probe's request signing are unit-tested without a cluster in
`test/e2e/unit/test_access_matrix.py`.

### Planned combinations (not implemented yet)

| Scenario | What it adds | Check |
| --- | --- | --- |
| Multi-bucket access (`multiBucketAccess: MultipleBuckets`) | One BucketAccess over two claims with different modes per bucket, and over 3, 8 and 16 buckets | Each bucket obeys its own modes; the policy merges statements; a bucket outside the access stays denied; behavior at the policy size limit |
| `SingleBucket` class with two claims | `SingleBucket` (the default) allows one claim per BucketAccess; the COSI controller enforces it before the driver is called | The BucketAccess is refused and no key or user is created; with `MultipleBuckets` the same object is accepted |
| Revoke | Delete one BucketAccess among several on the same bucket | Its key stops working (`InvalidAccessKeyId`); the others and the bucket are untouched |
| Repeat grant | Restart the driver and sidecar with all 63 accesses present | Keys do not change; policies stay equal (no rewrite); no access is lost or widened |
| Policy repair | Remove or corrupt one user's inline policy in VBOSS, then restart | The driver rewrites it and the key works as its modes say |
| Same access, two namespaces | OSAP allows one namespace, not the other | The allowed namespace gets a key; the other claim is refused and creates nothing |
| Object lifecycle through the key | Multipart upload with `CompleteMultipartUpload` for WriteOnly and ReadWrite keys; copy between objects; presigned URLs | The operations work end to end, beyond the authorization check |
| Tag content | Put and read object and bucket tags with values and unicode keys | The permission model holds for non-trivial payloads |
| Key rotation of `svc-cosi` | Replace the service Secret while accesses exist | The driver picks up the new credential; existing keys keep working |
| Scale | 200 accesses on one bucket, then 20 buckets with 10 accesses each | Provisioning time, account user cap (1000), and policy size per user |
| Bucket delete with live keys | Delete the claim while accesses exist | Defined order: accesses revoked first, bucket then removed; no orphan users |

### Cleanup rule

The driver never deletes objects, so a bucket that still holds one blocks its claim's deletion.
Every test removes what it writes (the matrix probe deletes its seed object; scenarios finish
with a `DELETE` using a key that may delete). If a run is killed, empty the buckets before
deleting leftover `pytest-cosi-*` claims.

## Findings from live runs on VBOSS

- `GetBucketAcl`, `PutBucketAcl` and `PutBucketVersioning` return 405 (not implemented); the oracle counts 403/405/501 as refused.
- Bucket tag values are stricter than object tags: `&` and (at least) non-ASCII, `+`, `=` are rejected with 400, so the lifecycle test uses a plain bucket tag value.
- The upstream COSI controller can leave a BucketClaim terminating after its BucketAccess is deleted until `kube-system/cosi-controller` restarts; `test_deleting_a_claim_waits_for_its_accesses_then_removes_everything` restarts it and reports xfail.

# BucketClaim and bucket provisioning tests

Claims and the buckets behind them, against a real object store. They share `smoke/support/` and the
`env` fixture with the BucketAccess and OSAP tests.

| File | What it proves |
| --- | --- |
| `test_bucket_claim.py` | A BucketClaim becomes ready |
| `test_bucket_class.py` | A BucketClass selects the ObjectStore |
| `test_bucket_class_retain.py` | With `deletionPolicy: Retain`, deleting the claim keeps the bucket, its Bucket object and the stored object. The object is written and read back with a temporary backend user (`support/backend_user.py`), because the service user cannot read or write object data |
| `test_claim_deletion.py` | Deleting a claim waits for its accesses; the bucket and keys work until the access is gone; then everything is removed (xfail on the controller stall described in the BucketAccess README) |
| `test_bucket_cleanup_without_policy.py` | A claim and its bucket are deleted when the ObjectStoreAccessPolicy is removed or narrowed |

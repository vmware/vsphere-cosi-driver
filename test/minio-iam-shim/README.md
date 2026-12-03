# MinIO IAM shim

Serves the AWS IAM calls the driver makes (`pkg/cosi/backend/client.go`) on the kind testbed, where MinIO stands in for the object store. MinIO serves no IAM API, so the shim answers in the IAM query protocol and does the work through MinIO's admin API. Each IAM user is a MinIO user, each inline policy is a MinIO canned policy attached to that user, and each access key is a MinIO service account of that user. Keys issued through the shim are real MinIO credentials, and MinIO enforces the policies attached to them.

**Deployment.** `hack/deploy-kind-cluster.sh` builds the image (`make minio-iam-shim-image`) and runs it as Deployment and Service `minio-iam-shim` on port 9100, next to MinIO in namespace `minio` (`hack/kind/minio.yaml`). The shim keeps no state, so it runs in its own pod: a new shim image does not recreate MinIO, whose data lives in an `emptyDir`. The script also writes the driver's `svc-cosi-minio-minio` Secret, with the MinIO root pair as `akey`/`secret`, MinIO as `s3Endpoint` and the shim as `iamEndpoint`. A BucketClass or BucketAccessClass on kind selects it with `objectStore: minio/minio`.

**Contract.** The shim serves a request only when its `Authorization` header names the MinIO root key ID, and runs one action at a time.

| IAM action         | MinIO admin calls                                                                  | IAM errors                                                                  |
|--------------------|------------------------------------------------------------------------------------|-----------------------------------------------------------------------------|
| `CreateUser`       | `GetUserInfo`, then `AddUser` with a random secret that is never returned          | 409 `EntityAlreadyExists`                                                   |
| `DeleteUser`       | `RemoveUser`                                                                       | 404 `NoSuchEntity`; 409 `DeleteConflict` while keys or policies remain       |
| `PutUserPolicy`    | `AddCannedPolicy("iam-inline:<user>:<policy>")`, then `AttachPolicy` if not attached | 404 `NoSuchEntity`; 400 `MalformedPolicyDocument`                           |
| `DeleteUserPolicy` | `DetachPolicy`, then `RemoveCannedPolicy`                                          | 404 `NoSuchEntity` for an unknown user or policy                            |
| `ListAccessKeys`   | `ListServiceAccounts`                                                              | 404 `NoSuchEntity`                                                          |
| `CreateAccessKey`  | `AddServiceAccount` for the user, with no policy of its own                        | 404 `NoSuchEntity`; 409 `LimitExceeded` at 2 keys                           |
| `DeleteAccessKey`  | `InfoServiceAccount` (the parent must be the user), then `DeleteServiceAccount`    | 404 `NoSuchEntity`                                                          |

A caller signing with another key gets 403 `InvalidClientTokenId`; any other action gets 400 `InvalidAction`; a MinIO failure is 500 `ServiceFailure`.

**What it cannot prove.**

- That the vSAN object store accepts or enforces a policy the way MinIO does. MinIO evaluates the driver's policy documents with its own policy engine.
- Request signatures. The shim reads the caller's key ID from the `Authorization` header and checks nothing else.
- IAM eventual consistency. MinIO applies a new key or policy at once, so the driver's probe retry loop never runs.
- Names MinIO reserves characters of. IAM allows `,` in user and policy names and `=` in user names; MinIO separates policy names with `,` and forbids both in access keys, so the shim rejects such names with `ValidationError`.
- Paths, tags, groups, managed policies, and every IAM action not in the table.

**Tests.**

```bash
make test-minio-iam-shim               # unit tests: the driver's IAM client against the shim over a fake MinIO
make test-minio-iam-shim-integration   # also the shim against a MinIO container from the pinned image (needs docker)
```

The shim is its own Go module, so madmin-go stays out of the driver's dependencies. Its tests build the driver's backend client through a `replace` directive, and `TestAWSSDKMatchesDriver` fails when its AWS SDK versions drift from the driver's `go.mod`. Because of the `replace`, a dependency upgrade in the driver's `go.mod` can leave this module's `go.mod` stale; `make check` then fails with `updates to go.mod needed`, and `go mod tidy` in this directory fixes it.

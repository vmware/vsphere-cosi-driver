# COSI smoke tests

These are reusable pytest smoke tests. The interactive workflow is implemented by
`hack/cosi-e2e-smoke.py`; `hack/cosi-e2e-smoke.sh` remains a compatibility wrapper. This suite
provides fixture-driven tests with one folder per resource under test.

The layout follows the resource boundary directly:

```text
smoke/
├── crs/
│   ├── service_secret/
│   ├── bucket_class/
│   ├── bucket_claim/
│   ├── bucket_access_class/
│   └── bucket_access/
└── consumers-pod/
```

Run the full bucket lifecycle scenario after setting `smoke.objectstore_name` in the selected
YAML file:

```bash
make test-e2e ARGS="-m smoke"
```

The kubeconfig, context, and ObjectStore can also be passed directly:

```bash
make test-e2e CONFIG=test/e2e/config/examples/supervisor.yaml \
  ARGS="-m smoke --kubeconfig ~/.kube/supervisor.yaml --context supervisor \
        --objectstore-name smoke-os-1 --objectstore-namespace smoke-os-1-ns \
        --target-namespace cosi-e2e-claims"
```

The fixture reads the existing `svc-cosi-<namespace>-<name>` Secret. If it is absent, the
admin kubeconfig reads `vboss-admin-secret` from the ObjectStore namespace. The fixture then
uses a temporary in-cluster Python pod to call the signed vBOSS admin API, creates the inferred
account-root service user and key, and writes the service Secret. Teardown removes only the
Secret, temporary service user, and bootstrap pod created by that test run.

The fixture creates the target namespace when needed, then creates an
`ObjectStoreAccessPolicy` in that namespace. Its `spec.allowedObjectStore` entry is the
authorization for the ObjectStore selected by the BucketClass. It then creates and cleans up
the BucketClass, BucketClaim, BucketAccessClass, BucketAccess, access Secret, and consumer pod
in dependency order. The ObjectStore CR is never created or modified.

Run one resource test while developing with, for example:

```bash
make test-e2e ARGS="-m smoke -k bucket_claim"
```

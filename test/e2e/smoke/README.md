# COSI smoke tests

These are reusable pytest smoke-test utilities. The interactive standalone workflow is maintained
with the internal VCF packaging repository; this upstream tree contains the automated pytest
scenarios. Each resource has its own folder; feature branches add assertions there.

The layout follows the resource boundary directly:

```text
smoke/
├── conftest.py       # shared Supervisor fixtures and lifecycle helpers
├── cosi_admin.py     # admin API bootstrap copied into the pod: creates the account root user, then the non-root svc-cosi service user (scoped policy); only that key is handed to the driver
├── support/          # shared helpers: probe runner, claims and accesses, policy changes, sweep
├── bucketclaim/      # BucketClaim and BucketClass: provisioning, Retain, claim deletion, cleanup
├── bucketaccess/     # BucketAccess and BucketAccessClass: permissions, shapes, resilience, isolation
├── osap/             # ObjectStoreAccessPolicy and what it allows
├── service_secret/   # the driver's service Secret contract
└── consumer_pod/     # consumer-pod Secret-mount smoke assertion
```

Run feature smoke scenarios after setting `smoke.objectstore_name` in the selected YAML file
and applying the feature branches:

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

The shared fixture validates the cluster and creates the target namespace when needed. Resource
fixtures and assertions live with the provisioning and BucketAccess implementations so each
feature PR carries only its own end-to-end coverage.

The admin bootstrap module has no Kubernetes or third-party dependencies because it is copied
into the short-lived Python bootstrap pod. Its request signing, account selection, in-memory
credential handoff, error handling, and cleanup behavior are covered by:

```bash
pytest test/e2e/unit -m unit
```

The bootstrap CLI never prints access or secret keys. It publishes them to a short-lived Secret
through the pod ServiceAccount; the fixture reads and deletes that handoff before creating the
driver Secret.

The BucketAccess access matrix (every mode combination exercised with a real S3 workload) lives in
`bucketaccess/`; see `bucketaccess/README.md`.

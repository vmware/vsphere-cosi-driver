# COSI smoke tests

These are reusable pytest smoke-test utilities. The interactive workflow is implemented by
`hack/cosi-e2e-smoke.py`. Each resource has its own folder; feature branches add assertions there.

The layout follows the resource boundary directly:

```text
smoke/
├── conftest.py       # shared Supervisor fixtures and lifecycle helpers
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
  PRECHECK_ARGS="--kubeconfig ~/.kube/supervisor.yaml --context supervisor \
        --objectstore-name smoke-os-1 --objectstore-namespace smoke-os-1-ns \
        --target-namespace cosi-e2e-claims" ARGS="-m smoke"
```

The shared fixture validates the cluster and creates the target namespace when needed. Resource
fixtures and assertions live with the provisioning and BucketAccess implementations so each
feature PR carries only its own end-to-end coverage.

The COSI driver service Secret must already exist in the configured system namespace under its
canonical ObjectStore-specific name. A session fixture checks the required keys before running
smoke scenarios and fails fast when the Secret is missing or incomplete. The tests leave this
Secret in place.

The reusable test helpers are covered by:

```bash
pytest test/e2e/unit -m unit
```

The BucketAccess access matrix (every mode combination exercised with a real S3 workload) lives in
`bucketaccess/`; see `bucketaccess/README.md`.

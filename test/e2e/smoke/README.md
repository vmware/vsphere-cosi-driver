# COSI smoke tests

These are reusable pytest smoke-test utilities. The interactive workflow is implemented by
`hack/cosi-e2e-smoke.py`. Feature branches add resource-specific assertions under `crs/`.

The layout follows the resource boundary directly:

```text
smoke/
└── conftest.py       # shared Supervisor fixtures and lifecycle helpers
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

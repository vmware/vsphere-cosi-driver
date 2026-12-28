"""Read-only checks that run before the E2E scenarios start."""
import os

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_config
import e2e_wait

FIX = ("Deploy the driver first (local testbed: `make local-dev`; real "
       "Supervisor: your own deployment) and check the names in the --config file.")


def _forbidden(e, what):
    """Fails with the missing permission when the API refuses a read; otherwise returns."""
    if e.status in (401, 403):
        pytest.fail(f"Not allowed to read {what} (HTTP {e.status}). The suite needs read "
                    "access to Deployments in the driver and controller namespaces, Leases, "
                    "the configured ObjectStore, and its COSI service Secret.", pytrace=False)


def _deployment_ready(apps_v1, namespace, name):
    what = f"Deployment {namespace}/{name}"
    try:
        d = apps_v1.read_namespaced_deployment(name, namespace)
    except ApiException as e:
        _forbidden(e, what)
        if e.status == 404:  # may be mid-apply: keep polling until the timeout
            return False, f"{what} not found"
        raise
    want = d.spec.replicas or 0
    status = d.status
    available = status.available_replicas or 0
    updated = status.updated_replicas or 0
    # available_replicas also counts pods of the previous ReplicaSet, so a rollout is only
    # done once the controller has seen this spec and every replica runs it.
    observed = (status.observed_generation or 0) >= (d.metadata.generation or 0)
    return (observed and updated == want and available >= want > 0,
            f"{available}/{want} replicas available, {updated}/{want} updated"
            + ("" if observed else ", spec change not yet observed"))


def _wait_deployment(apps_v1, namespace, name):
    try:
        e2e_wait.until(lambda: _deployment_ready(apps_v1, namespace, name),
                       f"Deployment {namespace}/{name} to be Available")
    except TimeoutError as e:
        pytest.fail(f"{e}. {FIX}", pytrace=False)


def _smoke_objectstore(cfg, request):
    name = (
        request.config.getoption("--objectstore-name")
        or os.environ.get("COSI_OBJECTSTORE_NAME")
        or cfg.smoke.objectstore_name
    )
    target_namespace = (
        request.config.getoption("--target-namespace")
        or os.environ.get("COSI_TARGET_NAMESPACE")
        or cfg.smoke.target_namespace
    )
    namespace = (
        request.config.getoption("--objectstore-namespace")
        or os.environ.get("COSI_OBJECTSTORE_NAMESPACE")
        or cfg.smoke.objectstore_namespace
        or target_namespace
    )
    return name, namespace


def test_cluster_reachable(api_client):
    """The configured context answers; the api_client fixture fails otherwise."""
    version = client.VersionApi(api_client).get_code(_request_timeout=15)
    assert version.git_version


def test_driver_deployment_available(apps_v1, cfg):
    """The driver Deployment has all its replicas Available."""
    _wait_deployment(apps_v1, cfg.driver.namespace, cfg.driver.deployment)


def test_controller_deployment_available(apps_v1, cfg):
    """The upstream COSI controller Deployment has all its replicas Available."""
    _wait_deployment(apps_v1, cfg.controller.namespace, cfg.controller.deployment)


def test_driver_leader_lease_live(coordination_v1, cfg):
    """The sidecar holds, and keeps renewing, its leader Lease for the driver.

    This shows the sidecar won leader election for this driver name. It does not show that
    the driver answered DriverGetInfo. Liveness is the Lease's renewTime advancing between
    two reads, so the local clock is not compared with the cluster's.
    """
    name = f"cosi-sidecar-leader-{cfg.driver.name}"
    ns = cfg.driver.namespace
    first_seen = []

    def check():
        try:
            lease = coordination_v1.read_namespaced_lease(name, ns)
        except ApiException as e:
            _forbidden(e, f"Lease {ns}/{name}")
            if e.status == 404:
                return False, f"Lease {ns}/{name} does not exist"
            raise
        holder = lease.spec.holder_identity
        renewed = lease.spec.renew_time
        if not holder or renewed is None:
            return False, f"Lease {ns}/{name} has no holder"
        if not first_seen:
            first_seen.append(renewed)
            return False, f"Lease {ns}/{name} held by {holder}; waiting for a renewal"
        if renewed > first_seen[0]:
            return True, ""
        return False, f"Lease {ns}/{name} held by {holder} is not being renewed"

    try:
        e2e_wait.until(check, f"sidecar Lease {name}", timeout=30)
    except TimeoutError as e:
        pytest.fail(f"{e}. Check that driver.name matches the driver's registered name "
                    "and that the sidecar container is running.", pytrace=False)


def test_configured_objectstore_healthy(api_client, cfg, request):
    """The configured ObjectStore exists and has no active reconciliation failure."""
    name, namespace = _smoke_objectstore(cfg, request)
    if not name:
        pytest.skip("smoke.objectstore_name is not configured")
    what = f"ObjectStore {namespace}/{name}"
    try:
        obj = client.CustomObjectsApi(api_client).get_namespaced_custom_object(
            "objectstore.vsan.broadcom.com", "v1alpha1", namespace, "objectstores", name
        )
    except ApiException as e:
        _forbidden(e, what)
        if e.status == 404:
            pytest.fail(
                f"{what} does not exist; install the ObjectStore before running E2E",
                pytrace=False,
            )
        raise

    status = obj.get("status") or {}
    conditions = status.get("conditions") or []
    failed = next(
        (
            condition
            for condition in conditions
            if condition.get("type") in {"SystemFailed", "ReconcileFailing"}
            and condition.get("status") == "True"
        ),
        None,
    )
    if failed:
        reason = failed.get("reason") or "unknown reason"
        message = failed.get("message") or "no diagnostic message"
        pytest.fail(f"{what} reports {failed['type']}=True ({reason}): {message}", pytrace=False)

    health = status.get("healthState")
    if health != "Healthy":
        pytest.fail(f"{what} healthState is {health or 'missing'}; expected Healthy", pytrace=False)


def test_canonical_cosi_service_secret_exists(core_v1, cfg, request):
    """Smoke tests require the precreated ObjectStore-specific service Secret."""
    objectstore_name, objectstore_namespace = _smoke_objectstore(cfg, request)
    if not objectstore_name:
        pytest.skip("smoke.objectstore_name is not configured")

    system_namespace = (
        request.config.getoption("--system-namespace")
        or os.environ.get("COSI_SYSTEM_NAMESPACE")
        or cfg.driver.namespace
    )
    name = e2e_config.service_secret_name(objectstore_namespace, objectstore_name)
    what = f"COSI service Secret {system_namespace}/{name}"
    try:
        secret = core_v1.read_namespaced_secret(name, system_namespace)
    except ApiException as e:
        _forbidden(e, what)
        if e.status == 404:
            pytest.fail(
                f"required {what} does not exist; run the COSI ObjectStore bootstrap utility first",
                pytrace=False,
            )
        raise

    required = {"akey", "secret", "iamEndpoint", "s3Endpoint"}
    missing = sorted(key for key in required if not (secret.data or {}).get(key))
    if missing:
        pytest.fail(
            f"required {what} is missing or has empty keys: {', '.join(missing)}",
            pytrace=False,
        )

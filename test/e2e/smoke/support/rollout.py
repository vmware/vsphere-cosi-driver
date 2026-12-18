"""Restart a Deployment and wait for the rollout."""

import datetime

import e2e_wait

COSI_CONTROLLER = "cosi-controller"
COSI_CONTROLLER_SELECTOR = "app=container-object-storage-interface-controller"


def restart_cosi_controller(env):
    """Restart the upstream COSI controller by deleting its pod.

    A rolling restart deadlocks: the Deployment runs on the host network with fixed ports and
    maxUnavailable 0, so the replacement pod cannot bind while the old one still runs.
    """
    deployment = COSI_CONTROLLER
    namespace = env.smoke.system_namespace
    for pod in env.core_v1.list_namespaced_pod(namespace, label_selector=COSI_CONTROLLER_SELECTOR).items:
        env.core_v1.delete_namespaced_pod(pod.metadata.name, namespace)

    def running_again():
        pods = env.core_v1.list_namespaced_pod(namespace, label_selector=COSI_CONTROLLER_SELECTOR).items
        ready = [p for p in pods if p.status.phase == "Running" and not p.metadata.deletion_timestamp
                 and all(c.ready for c in p.status.container_statuses or [])]
        return len(ready) == 1 and len(pods) == 1, f"{len(ready)} ready of {len(pods)} controller pods"

    e2e_wait.until(running_again, f"{namespace}/{deployment} pod restart", timeout=300, interval=3)


def restart_driver(env):
    """Roll the driver Deployment (driver and sidecar restart together)."""
    _rollout(env, "vsphere-cosi-controller", env.smoke.system_namespace)


def _rollout(env, deployment, namespace):
    stamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
    env.apps_v1.patch_namespaced_deployment(deployment, namespace, {
        "spec": {"template": {"metadata": {"annotations": {"pytest.cosi/restartedAt": stamp}}}}})

    def rolled_out():
        current = env.apps_v1.read_namespaced_deployment(deployment, namespace)
        status, wanted = current.status, current.spec.replicas
        done = ((status.observed_generation or 0) >= current.metadata.generation
                and (status.updated_replicas or 0) == wanted
                and (status.available_replicas or 0) == wanted
                and (status.unavailable_replicas or 0) == 0)
        return done, f"rollout not finished: {status.updated_replicas}/{wanted} updated"

    e2e_wait.until(rolled_out, f"Deployment {namespace}/{deployment} rollout", timeout=300, interval=3)

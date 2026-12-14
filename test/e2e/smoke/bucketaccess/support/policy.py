"""Change the namespace's ObjectStoreAccessPolicy for a test and put it back afterwards."""

import copy
from contextlib import contextmanager

from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support.k8s import POLICY_GROUP, POLICY_NAME, POLICY_PLURAL, POLICY_VERSION


def get_policy(env):
    return env.custom_objects.get_namespaced_custom_object(
        POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, POLICY_NAME)


@contextmanager
def allowed_stores(env, stores):
    """Point the namespace policy at `stores`; the original spec is restored on exit."""
    original = get_policy(env)["spec"]["allowedObjectStore"]
    env.custom_objects.patch_namespaced_custom_object(
        POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, POLICY_NAME,
        {"spec": {"allowedObjectStore": stores}})
    try:
        yield
    finally:
        env.custom_objects.patch_namespaced_custom_object(
            POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, POLICY_NAME,
            {"spec": {"allowedObjectStore": original}})


@contextmanager
def policy_absent(env):
    """Delete the namespace policy; it is recreated unchanged on exit."""
    saved = get_policy(env)
    env.custom_objects.delete_namespaced_custom_object(
        POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, POLICY_NAME)
    e2e_wait.until(lambda: policy_gone(env), "ObjectStoreAccessPolicy to be deleted", timeout=env.smoke.timeout)
    try:
        yield
    finally:
        restored = copy.deepcopy(saved)
        restored["metadata"] = {"name": POLICY_NAME, "namespace": env.namespace}
        restored.pop("status", None)
        try:
            env.custom_objects.create_namespaced_custom_object(
                POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, restored)
        except ApiException as exc:
            if exc.status != 409:
                raise


def policy_gone(env):
    try:
        get_policy(env)
    except ApiException as exc:
        if exc.status == 404:
            return True, ""
        raise
    return False, "policy still exists"

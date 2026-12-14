"""Keys from two namespaces on one object store reach only their own buckets."""

import uuid
from dataclasses import replace

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.k8s import POLICY_GROUP, POLICY_NAME, POLICY_PLURAL, POLICY_VERSION
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.workload import DENIED, delete_object, put_object, run_probe, statuses

pytestmark = [pytest.mark.bucketaccess, pytest.mark.isolation]


@pytest.fixture
def second_namespace(env, core_v1, custom_objects, smoke):
    """A second namespace on the same cluster with its own ObjectStoreAccessPolicy for the store."""
    cluster_id = core_v1.read_namespace(env.namespace).metadata.labels["vSphereClusterID"]
    name = f"pytest-cosi-ns-{uuid.uuid4().hex[:8]}"
    core_v1.create_namespace(client.V1Namespace(
        metadata=client.V1ObjectMeta(name=name, labels={"vSphereClusterID": cluster_id})))
    try:
        custom_objects.create_namespaced_custom_object(POLICY_GROUP, POLICY_VERSION, name, POLICY_PLURAL, {
            "apiVersion": f"{POLICY_GROUP}/{POLICY_VERSION}", "kind": "ObjectStoreAccessPolicy",
            "metadata": {"name": POLICY_NAME, "namespace": name},
            "spec": {"allowedObjectStore": [
                {"name": smoke.objectstore_name, "namespace": smoke.objectstore_namespace}]},
        })
        yield name
    finally:
        try:
            core_v1.delete_namespace(name)
        except ApiException as exc:
            if exc.status != 404:
                raise


def test_each_namespaces_key_reaches_only_its_own_bucket(env, second_namespace):
    other = replace(env, namespace=second_namespace)
    (secret_a,), (secret_b,) = unique("pytest-cosi-xa"), unique("pytest-cosi-xb")
    with temporary_claim(env) as (claim_a, bucket_a), temporary_claim(other) as (claim_b, bucket_b):
        with bucket_access(env, [(claim_a, secret_a, DATA_RW)]), \
                bucket_access(other, [(claim_b, secret_b, DATA_RW)]):
            keys = {"a": read_credentials(env, secret_a), "b": read_credentials(other, secret_b)}
            got = statuses(run_probe(env, "exec", keys, [
                put_object("a-own", "a", bucket_a), put_object("a-other", "a", bucket_b),
                put_object("b-own", "b", bucket_b), put_object("b-other", "b", bucket_a),
                delete_object("clean-a", "a", bucket_a), delete_object("clean-b", "b", bucket_b),
            ]))
    assert got["a-own"] != DENIED and got["b-own"] != DENIED
    assert got["a-other"] == DENIED, "namespace A's key reached namespace B's bucket"
    assert got["b-other"] == DENIED, "namespace B's key reached namespace A's bucket"

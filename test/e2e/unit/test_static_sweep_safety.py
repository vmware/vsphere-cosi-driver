"""The smoke sweep must not delete static buckets based on a name alone."""

import datetime
from types import SimpleNamespace
from unittest.mock import Mock

import pytest

from smoke.support import sweep


def bucket(name, namespace, created="2026-01-01T00:00:00Z"):
    return {
        "metadata": {"name": name, "creationTimestamp": created},
        "spec": {"bucketClaimRef": {"namespace": namespace}},
    }


def test_static_sweep_stops_before_any_deletion():
    env = SimpleNamespace(namespace="test-ns", custom_objects=Mock(), core_v1=Mock())
    env.custom_objects.list_cluster_custom_object.return_value = {
        "items": [bucket("pytest-cosi-static-bucket-old", "test-ns")]
    }
    env.custom_objects.list_namespaced_custom_object.return_value = {"items": []}
    before = datetime.datetime(2026, 2, 1, tzinfo=datetime.timezone.utc)

    with pytest.raises(RuntimeError, match="manual ownership verification"):
        sweep.sweep_leftovers(env, before)

    env.core_v1.assert_not_called()
    env.custom_objects.delete_cluster_custom_object.assert_not_called()
    env.custom_objects.delete_namespaced_custom_object.assert_not_called()


def test_static_sweep_only_reports_older_buckets_in_target_namespace():
    env = SimpleNamespace(namespace="test-ns", custom_objects=Mock())
    env.custom_objects.list_cluster_custom_object.return_value = {
        "items": [
            bucket("pytest-cosi-static-bucket-other", "other-ns"),
            bucket("pytest-cosi-static-bucket-new", "test-ns", "2026-03-01T00:00:00Z"),
            bucket("pytest-cosi-static-bucket-old", "test-ns"),
            bucket("unrelated-bucket", "test-ns"),
        ]
    }
    before = datetime.datetime(2026, 2, 1, tzinfo=datetime.timezone.utc)

    assert sweep._static_bucket_names(env, before) == ["pytest-cosi-static-bucket-old"]


def test_static_sweep_detects_claim_even_if_its_bucket_is_missing():
    env = SimpleNamespace(namespace="test-ns", custom_objects=Mock(), core_v1=Mock())
    env.custom_objects.list_cluster_custom_object.return_value = {"items": []}
    env.custom_objects.list_namespaced_custom_object.return_value = {"items": [{
        "metadata": {"name": "pytest-cosi-static-claim-a", "creationTimestamp": "2026-01-01T00:00:00Z"},
        "spec": {"existingBucketName": "a-preexisting-bucket"},
    }]}
    before = datetime.datetime(2026, 2, 1, tzinfo=datetime.timezone.utc)

    with pytest.raises(RuntimeError, match="bucketclaim/pytest-cosi-static-claim-a"):
        sweep.sweep_leftovers(env, before)
    env.core_v1.assert_not_called()


def test_static_claim_is_never_deleted_by_generic_sweep(monkeypatch):
    env = SimpleNamespace(namespace="test-ns", custom_objects=Mock())
    monkeypatch.setattr(sweep, "get_custom", lambda *args: {
        "spec": {"existingBucketName": "a-preexisting-bucket"},
    })
    delete = Mock()
    monkeypatch.setattr(sweep, "delete_custom", delete)

    with pytest.raises(RuntimeError, match="requires manual cleanup"):
        sweep._empty_and_delete_claim(env, "pytest-cosi-static-claim-a")
    delete.assert_not_called()

"""End-to-end validation for the S3 Retain lifecycle."""

import textwrap
import uuid

import e2e_wait
from kubernetes import client
from kubernetes.client.rest import ApiException


GROUP = "objectstorage.k8s.io"
VERSION = "v1alpha2"
BUCKET_CLASS_PLURAL = "bucketclasses"
BUCKET_CLAIM_PLURAL = "bucketclaims"
BUCKET_PLURAL = "buckets"
CLAIM_DELETING_ANNOTATION = "objectstorage.k8.io/bucketclaim-being-deleted"
PROTECTION_FINALIZER = "objectstorage.k8s.io/protection"


def _get_custom(api, plural, name, namespace=None):
    if namespace is None:
        return api.get_cluster_custom_object(GROUP, VERSION, plural, name)
    return api.get_namespaced_custom_object(GROUP, VERSION, namespace, plural, name)


def _delete_custom(api, plural, name, namespace=None):
    try:
        if namespace is None:
            api.delete_cluster_custom_object(GROUP, VERSION, plural, name)
        else:
            api.delete_namespaced_custom_object(GROUP, VERSION, namespace, plural, name)
    except ApiException as exc:
        if exc.status != 404:
            raise


def _wait_custom_deleted(api, plural, name, namespace, what, timeout):
    def check():
        try:
            _get_custom(api, plural, name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"{what} still exists"

    e2e_wait.until(check, f"{what} deletion", timeout=timeout)


def _wait_pod_deleted(core_v1, name, namespace, timeout):
    def check():
        try:
            core_v1.read_namespaced_pod(name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"pod {namespace}/{name} still exists"

    e2e_wait.until(check, f"pod {namespace}/{name} deletion", timeout=timeout)


def _run_s3_probe(
    core_v1, smoke, probe_namespace, probe_secret, bucket, object_key, script
):
    """Run one S3 assertion with the driver service credentials."""
    name = f"pytest-cosi-retain-{uuid.uuid4().hex[:10]}"

    def secret(env_name, key):
        return client.V1EnvVar(
            name=env_name,
            value_from=client.V1EnvVarSource(
                secret_key_ref=client.V1SecretKeySelector(name=probe_secret, key=key)
            ),
        )

    pod = client.V1Pod(
        metadata=client.V1ObjectMeta(name=name, namespace=probe_namespace),
        spec=client.V1PodSpec(
            restart_policy="Never",
            containers=[client.V1Container(
                name="s3-probe",
                image=smoke.consumer_image,
                command=["/bin/sh", "-ec", textwrap.dedent(script).strip()],
                env=[
                    secret("AWS_ACCESS_KEY_ID", "akey"),
                    secret("AWS_SECRET_ACCESS_KEY", "secret"),
                    client.V1EnvVar(name="AWS_ENDPOINT_URL", value_from=client.V1EnvVarSource(
                        secret_key_ref=client.V1SecretKeySelector(
                            name=probe_secret, key="s3Endpoint"
                        )
                    )),
                    client.V1EnvVar(name="AWS_DEFAULT_REGION", value="us-east-1"),
                    client.V1EnvVar(name="BUCKET_NAME", value=bucket),
                    client.V1EnvVar(name="OBJECT_KEY", value=object_key),
                ],
            )],
        ),
    )
    core_v1.create_namespaced_pod(probe_namespace, pod)
    try:
        def completed():
            current = core_v1.read_namespaced_pod(name, probe_namespace)
            if current.status.phase in {"Succeeded", "Failed"}:
                return True, ""
            return False, f"pod phase is {current.status.phase}"

        e2e_wait.until(
            completed,
            f"S3 probe pod {name} to complete",
            timeout=smoke.timeout,
        )
        current = core_v1.read_namespaced_pod(name, probe_namespace)
        logs = core_v1.read_namespaced_pod_log(name, probe_namespace)
        if current.status.phase != "Succeeded":
            raise AssertionError(f"S3 probe failed for bucket {bucket!r}: {logs}")
        return logs
    finally:
        try:
            core_v1.delete_namespaced_pod(
                name, probe_namespace, grace_period_seconds=0
            )
        except ApiException as exc:
            if exc.status != 404:
                raise
        _wait_pod_deleted(core_v1, name, probe_namespace, smoke.timeout)


def _copy_service_secret(core_v1, smoke, service_secret, namespace):
    source = core_v1.read_namespaced_secret(service_secret, smoke.system_namespace)
    data = {key: source.data[key] for key in ("akey", "secret", "s3Endpoint")}
    name = f"pytest-cosi-retain-secret-{uuid.uuid4().hex[:10]}"
    core_v1.create_namespaced_secret(
        namespace,
        client.V1Secret(
            metadata=client.V1ObjectMeta(name=name),
            type="Opaque",
            data=data,
        ),
    )
    return name


def _create_object_script():
    return """
        set -eu
        printf 'COSI Retain validation\\n' >/tmp/payload
        aws s3api head-bucket --bucket "$BUCKET_NAME" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION"
        aws s3api put-object --bucket "$BUCKET_NAME" --key "$OBJECT_KEY" \
          --body /tmp/payload --endpoint-url "$AWS_ENDPOINT_URL" \
          --region "$AWS_DEFAULT_REGION" >/dev/null
        aws s3api head-object --bucket "$BUCKET_NAME" --key "$OBJECT_KEY" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION" >/dev/null
    """


def _check_object_script():
    return """
        set -eu
        aws s3api head-bucket --bucket "$BUCKET_NAME" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION"
        aws s3api head-object --bucket "$BUCKET_NAME" --key "$OBJECT_KEY" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION" >/dev/null
    """


def _cleanup_object_script():
    return """
        set +e
        aws s3api delete-object --bucket "$BUCKET_NAME" --key "$OBJECT_KEY" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION" >/dev/null 2>&1
        aws s3api delete-bucket --bucket "$BUCKET_NAME" \
          --endpoint-url "$AWS_ENDPOINT_URL" --region "$AWS_DEFAULT_REGION" >/dev/null 2>&1
        exit 0
    """


def test_retain_claim_deletion_preserves_s3_bucket_and_object(
    custom_objects,
    core_v1,
    smoke,
    target_namespace,
    service_secret,
    objectstore_access_policy,
):
    """Retain must preserve the dynamic S3 bucket and its data after claim deletion."""
    bucket_class_name = f"pytest-cosi-retain-bc-{uuid.uuid4().hex[:10]}"
    claim_name = f"pytest-cosi-retain-claim-{uuid.uuid4().hex[:10]}"
    probe_secret = None
    bucket_name = None
    backend_bucket_name = None
    object_key = f"pytest-cosi-retain-{uuid.uuid4().hex}.txt"

    bucket_class = {
        "apiVersion": f"{GROUP}/{VERSION}",
        "kind": "BucketClass",
        "metadata": {"name": bucket_class_name},
        "spec": {
            "deletionPolicy": "Retain",
            "driverName": smoke.driver_name,
            "parameters": {"objectStore": smoke.objectstore_ref},
        },
    }
    claim = {
        "apiVersion": f"{GROUP}/{VERSION}",
        "kind": "BucketClaim",
        "metadata": {"name": claim_name, "namespace": target_namespace},
        "spec": {
            "bucketClassName": bucket_class_name,
            "protocols": ["S3"],
        },
    }

    custom_objects.create_cluster_custom_object(
        GROUP, VERSION, BUCKET_CLASS_PLURAL, bucket_class
    )
    try:
        probe_secret = _copy_service_secret(
            core_v1, smoke, service_secret, target_namespace
        )
        custom_objects.create_namespaced_custom_object(
            GROUP, VERSION, target_namespace, BUCKET_CLAIM_PLURAL, claim
        )
        try:
            def claim_ready():
                current = _get_custom(
                    custom_objects, BUCKET_CLAIM_PLURAL, claim_name, target_namespace
                )
                status = current.get("status", {})
                if status.get("readyToUse") is True and status.get("boundBucketName"):
                    return True, ""
                return False, str(status.get("error") or "claim is not ready")

            e2e_wait.until(
                claim_ready,
                f"BucketClaim {target_namespace}/{claim_name} to become ready",
                timeout=smoke.timeout,
            )
            bound_claim = _get_custom(
                custom_objects, BUCKET_CLAIM_PLURAL, claim_name, target_namespace
            )
            bucket_name = bound_claim["status"]["boundBucketName"]
            bucket = _get_custom(custom_objects, BUCKET_PLURAL, bucket_name)
            assert bucket["spec"]["deletionPolicy"] == "Retain"
            assert bucket["status"]["readyToUse"] is True
            backend_bucket_name = bucket["status"]["bucketID"]

            _run_s3_probe(
                core_v1,
                smoke,
                target_namespace,
                probe_secret,
                backend_bucket_name,
                object_key,
                _create_object_script(),
            )

            _delete_custom(
                custom_objects, BUCKET_CLAIM_PLURAL, claim_name, target_namespace
            )
            _wait_custom_deleted(
                custom_objects,
                BUCKET_CLAIM_PLURAL,
                claim_name,
                target_namespace,
                f"BucketClaim {target_namespace}/{claim_name}",
                smoke.timeout,
            )

            retained_bucket = _get_custom(custom_objects, BUCKET_PLURAL, bucket_name)
            assert retained_bucket["spec"]["deletionPolicy"] == "Retain"
            assert CLAIM_DELETING_ANNOTATION in retained_bucket["metadata"].get(
                "annotations", {}
            )
            assert PROTECTION_FINALIZER in retained_bucket["metadata"].get(
                "finalizers", []
            )

            _run_s3_probe(
                core_v1,
                smoke,
                target_namespace,
                probe_secret,
                backend_bucket_name,
                object_key,
                _check_object_script(),
            )
        finally:
            _delete_custom(
                custom_objects, BUCKET_CLAIM_PLURAL, claim_name, target_namespace
            )
            _wait_custom_deleted(
                custom_objects,
                BUCKET_CLAIM_PLURAL,
                claim_name,
                target_namespace,
                f"BucketClaim {target_namespace}/{claim_name}",
                smoke.timeout,
            )

            if bucket_name and backend_bucket_name:
                _run_s3_probe(
                    core_v1,
                    smoke,
                    target_namespace,
                    probe_secret,
                    backend_bucket_name,
                    object_key,
                    _cleanup_object_script(),
                )
                try:
                    custom_objects.patch_cluster_custom_object(
                        GROUP,
                        VERSION,
                        BUCKET_PLURAL,
                        bucket_name,
                        {"spec": {"deletionPolicy": "Delete"}},
                    )
                    _delete_custom(custom_objects, BUCKET_PLURAL, bucket_name)
                    _wait_custom_deleted(
                        custom_objects,
                        BUCKET_PLURAL,
                        bucket_name,
                        None,
                        f"Bucket {bucket_name}",
                        smoke.timeout,
                    )
                except ApiException as exc:
                    if exc.status != 404:
                        raise
    finally:
        if probe_secret:
            try:
                core_v1.delete_namespaced_secret(probe_secret, target_namespace)
            except ApiException as exc:
                if exc.status != 404:
                    raise
        _delete_custom(custom_objects, BUCKET_CLASS_PLURAL, bucket_class_name)
        _wait_custom_deleted(
            custom_objects,
            BUCKET_CLASS_PLURAL,
            bucket_class_name,
            None,
            f"BucketClass {bucket_class_name}",
            smoke.timeout,
        )

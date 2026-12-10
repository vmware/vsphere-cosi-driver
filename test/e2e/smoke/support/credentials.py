"""Read the credentials COSI issues, as the workload would see them."""

import base64

CREDENTIAL_KEYS = ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ENDPOINT_URL", "BUCKET_NAME")


def read_credentials(env, secret_name, namespace=None):
    """The credentials in a BucketAccess Secret, decoded (BUCKET_NAME may be absent)."""
    data = env.core_v1.read_namespaced_secret(secret_name, namespace or env.namespace).data
    return {key: base64.b64decode(value).decode() for key, value in data.items() if key in CREDENTIAL_KEYS}


def read_service_credentials(env):
    """The driver's svc-cosi credential, shaped like a BucketAccess Secret so it can sign IAM calls."""
    data = env.core_v1.read_namespaced_secret(env.smoke.service_secret, env.smoke.system_namespace).data
    decoded = {key: base64.b64decode(value).decode() for key, value in data.items()}
    return {
        "AWS_ACCESS_KEY_ID": decoded["akey"],
        "AWS_SECRET_ACCESS_KEY": decoded["secret"],
        "AWS_ENDPOINT_URL": decoded["iamEndpoint"],
    }

"""A temporary object-store user with full access to one bucket, created through the service credential.

For tests that must read or write a bucket that no BucketAccess covers, for example a bucket that is
retained after its claim is deleted. The service user may manage `ba-*` users, so the user is named like
one, and it is removed again on exit.
"""

import base64
import json
import re
import uuid
from contextlib import contextmanager

from smoke.support.credentials import read_service_credentials
from smoke.support.workload import bodies, run_probe, statuses


def _iam(rid, action, *params):
    return {"id": rid, "creds": "svc", "service": "iam", "action": action,
            "params": [list(pair) for pair in params], "body_limit": 20000}


@contextmanager
def bucket_user(env, bucket):
    """Yield credentials (shaped like a BucketAccess Secret) that can do anything in `bucket`."""
    service = read_service_credentials(env)
    s3_endpoint = base64.b64decode(
        env.core_v1.read_namespaced_secret(env.smoke.service_secret, env.smoke.system_namespace).data["s3Endpoint"]
    ).decode()
    user = f"ba-pytest-{uuid.uuid4().hex[:10]}"
    policy = json.dumps({"Version": "2012-10-17", "Statement": [{
        "Effect": "Allow", "Action": "s3:*",
        "Resource": [f"arn:aws:s3:::{bucket}", f"arn:aws:s3:::{bucket}/*"]}]})

    def call(*items):
        return run_probe(env, "exec", {"svc": service}, list(items))

    access_key = None
    try:
        created = call(_iam("create", "CreateUser", ("UserName", user)),
                       _iam("policy", "PutUserPolicy", ("UserName", user), ("PolicyName", "pytest"),
                            ("PolicyDocument", policy)),
                       _iam("key", "CreateAccessKey", ("UserName", user)))
        code = statuses(created)
        if any(code[step] != 200 for step in ("create", "policy", "key")):
            raise RuntimeError(f"could not create the backend user {user}: {code}")
        body = bodies(created)["key"]
        access_key = re.search(r"<AccessKeyId>([^<]+)</AccessKeyId>", body).group(1)
        secret_key = re.search(r"<SecretAccessKey>([^<]+)</SecretAccessKey>", body).group(1)
        yield {"AWS_ACCESS_KEY_ID": access_key, "AWS_SECRET_ACCESS_KEY": secret_key,
               "AWS_ENDPOINT_URL": s3_endpoint, "BUCKET_NAME": bucket}
    finally:
        key_ids = [access_key] if access_key else []
        list_error = None
        if not key_ids:
            try:
                listed = call(_iam("list-keys", "ListAccessKeys", ("UserName", user)))
                key_ids = re.findall(
                    r"<AccessKeyId>([^<]+)</AccessKeyId>", bodies(listed).get("list-keys", "")
                )
            except Exception as error:
                list_error = error
        cleanup = [
            _iam(f"delete-key-{key_id}", "DeleteAccessKey", ("UserName", user), ("AccessKeyId", key_id))
            for key_id in key_ids
        ]
        cleanup.extend([
            _iam("delete-policy", "DeleteUserPolicy", ("UserName", user), ("PolicyName", "pytest")),
            _iam("delete-user", "DeleteUser", ("UserName", user)),
        ])
        try:
            call(*cleanup)
        except Exception as cleanup_error:
            if list_error is not None:
                raise cleanup_error from list_error
            raise
        if list_error is not None:
            raise list_error

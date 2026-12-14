"""Small standard-library client for bootstrapping a COSI service user.

The smoke fixture copies this module into a short-lived bootstrap pod. Keep
this module self-contained: the pod image only provides Python and the
credentials are supplied through environment variables.
"""

import argparse
import base64
import datetime
import hashlib
import hmac
import json
import os
import re
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request


REGION = "us-east-1"
SERVICE = "s3"
REQUEST_TIMEOUT = 20
IAM_VERSION = "2010-05-08"
DEFAULT_SERVICE_USER = "svc-cosi"
IAM_RETRIES = 8
IAM_RETRY_DELAY = 3
SERVICE_ACCOUNT_TOKEN = "/var/run/secrets/kubernetes.io/serviceaccount/token"
SERVICE_ACCOUNT_CA = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"


class AdminApiError(RuntimeError):
    """An error returned by the ObjectStore admin API."""

    def __init__(self, method, path, status, message):
        self.method = method
        self.path = path
        self.status = status
        self.message = message
        super().__init__(f"admin API {method} {path} returned {status}: {message}")


def _required_env(name):
    try:
        return os.environ[name]
    except KeyError as exc:
        raise RuntimeError(f"required environment variable {name} is missing") from exc


def _derive_key(key, value):
    return hmac.new(key, value.encode(), hashlib.sha256).digest()


def _error_message(body):
    try:
        payload = json.loads(body)
    except json.JSONDecodeError:
        return body
    if isinstance(payload, dict):
        return payload.get("Message") or payload.get("message") or body
    return body


def _sigv4_headers(method, parsed, path, query, payload, access_key, secret_key, service, now, extra=None):
    """Return the signed request headers (SigV4) for one request."""
    now = now or datetime.datetime.now(datetime.timezone.utc)
    amz_date = now.strftime("%Y%m%dT%H%M%SZ")
    date = now.strftime("%Y%m%d")
    payload_hash = hashlib.sha256(payload).hexdigest()
    headers = {
        "host": parsed.netloc,
        "x-amz-content-sha256": payload_hash,
        "x-amz-date": amz_date,
    }
    headers.update(extra or {})
    signed_headers = ";".join(sorted(headers))
    canonical_headers = "".join(f"{key}:{headers[key]}\n" for key in sorted(headers))
    canonical_request = "\n".join(
        [method, path, query, canonical_headers, signed_headers, payload_hash]
    )
    scope = f"{date}/{REGION}/{service}/aws4_request"
    string_to_sign = "\n".join(
        [
            "AWS4-HMAC-SHA256",
            amz_date,
            scope,
            hashlib.sha256(canonical_request.encode()).hexdigest(),
        ]
    )
    signing_key = _derive_key(
        _derive_key(_derive_key(("AWS4" + secret_key).encode(), date), REGION),
        service,
    )
    signing_key = _derive_key(signing_key, "aws4_request")
    signature = hmac.new(signing_key, string_to_sign.encode(), hashlib.sha256).hexdigest()
    headers["authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, "
        f"SignedHeaders={signed_headers}, Signature={signature}"
    )
    return headers


def _send(method, parsed, path, query, headers, payload, timeout):
    request = urllib.request.Request(
        urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, path, query, "")),
        method=method,
        headers=headers,
        data=payload or None,
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read().decode("utf-8")
    except urllib.error.HTTPError as error:
        body = error.read().decode("utf-8", errors="replace")
        raise AdminApiError(method, path, error.code, _error_message(body)) from error
    except urllib.error.URLError as error:
        raise RuntimeError(f"admin API {method} {path} failed: {error.reason}") from error


def signed_request(method, endpoint, path, params, *, now=None, timeout=REQUEST_TIMEOUT):
    """Send one SigV4-signed admin request using the pod environment credentials."""
    parsed = urllib.parse.urlsplit(endpoint)
    if not parsed.scheme or not parsed.netloc:
        raise ValueError(f"invalid admin endpoint {endpoint!r}")
    query = urllib.parse.urlencode(sorted(params.items()), quote_via=urllib.parse.quote)
    headers = _sigv4_headers(
        method, parsed, path, query, b"",
        _required_env("AWS_ACCESS_KEY_ID"), _required_env("AWS_SECRET_ACCESS_KEY"),
        SERVICE, now,
    )
    return _send(method, parsed, path, query, headers, b"", timeout)


def iam_request(endpoint, action, params, access_key, secret_key, *, now=None, timeout=REQUEST_TIMEOUT):
    """Send one SigV4-signed IAM query call with explicit (account root) credentials."""
    parsed = urllib.parse.urlsplit(endpoint)
    if not parsed.scheme or not parsed.netloc:
        raise ValueError(f"invalid IAM endpoint {endpoint!r}")
    form = [("Action", action), ("Version", IAM_VERSION)] + sorted(params.items())
    payload = urllib.parse.urlencode(form, quote_via=urllib.parse.quote).encode()
    headers = _sigv4_headers(
        "POST", parsed, "/", "", payload, access_key, secret_key, "iam", now,
        {"content-type": "application/x-www-form-urlencoded"},
    )
    return _send("POST", parsed, "/", "", headers, payload, timeout)


def choose_account(endpoint, preferred_names, request_fn=None):
    """Select the highest-priority preferred ObjectStore account by name."""
    request_fn = request_fn or signed_request
    preferred_names = [name for name in preferred_names if name]
    _, body = request_fn("GET", endpoint, "/admin/metadata/account", {})
    account_ids = json.loads(body)
    accounts = []
    for account_id in account_ids:
        _, body = request_fn("GET", endpoint, "/admin/account", {"id": account_id})
        details = json.loads(body)
        accounts.append(details)

    for preferred_name in preferred_names:
        for details in accounts:
            if details.get("name") == preferred_name:
                return details

    names = ", ".join(preferred_names)
    available = ", ".join(details.get("name", "<unnamed>") for details in accounts)
    raise RuntimeError(
        f"no ObjectStore account matched [{names}]; available accounts: [{available}]"
    )


def publish_handoff_secret(name, namespace, credentials):
    """Publish credentials to a short-lived Kubernetes Secret without logging them."""
    with open(SERVICE_ACCOUNT_TOKEN, encoding="utf-8") as token_file:
        token = token_file.read().strip()
    host = _required_env("KUBERNETES_SERVICE_HOST")
    port = os.environ.get("KUBERNETES_SERVICE_PORT_HTTPS", "443")
    path = f"/api/v1/namespaces/{urllib.parse.quote(namespace, safe='')}/secrets"
    data = {
        key: base64.b64encode(value.encode("utf-8")).decode("ascii")
        for key, value in credentials.items()
    }
    body = json.dumps({
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": name},
        "type": "Opaque",
        "data": data,
    }).encode("utf-8")
    request = urllib.request.Request(
        f"https://{host}:{port}{path}",
        data=body,
        method="POST",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
    )
    try:
        with urllib.request.urlopen(
            request,
            timeout=REQUEST_TIMEOUT,
            context=ssl.create_default_context(cafile=SERVICE_ACCOUNT_CA),
        ) as response:
            if response.status not in (200, 201):
                raise RuntimeError(f"Kubernetes API returned unexpected status {response.status}")
    except urllib.error.HTTPError as error:
        message = _error_message(error.read().decode("utf-8", errors="replace"))
        raise RuntimeError(f"Kubernetes Secret handoff returned {error.code}: {message}") from error
    except urllib.error.URLError as error:
        raise RuntimeError(f"Kubernetes Secret handoff failed: {error.reason}") from error


def service_policy(account_id):
    """The policy the driver's non-root service user runs with.

    It manages only `ba-*` users and `bc-*` buckets of this account. It cannot touch
    root, VCFA users or itself. `iam:GetUserPolicy` lets a repeat grant compare the
    stored policy before rewriting it; `s3:ListBucket` is needed for HeadBucket.
    """
    return json.dumps(
        {
            "Version": "2012-10-17",
            "Statement": [
                {
                    "Sid": "ManageAccessUsers",
                    "Effect": "Allow",
                    "Action": [
                        "iam:CreateUser",
                        "iam:DeleteUser",
                        "iam:PutUserPolicy",
                        "iam:DeleteUserPolicy",
                        "iam:GetUserPolicy",
                        "iam:ListAccessKeys",
                        "iam:CreateAccessKey",
                        "iam:DeleteAccessKey",
                    ],
                    "Resource": f"arn:aws:iam::{account_id}:user/ba-*",
                },
                {
                    "Sid": "ManageBuckets",
                    "Effect": "Allow",
                    "Action": ["s3:CreateBucket", "s3:DeleteBucket", "s3:ListBucket"],
                    "Resource": "arn:aws:s3:::bc-*",
                },
            ],
        },
        separators=(",", ":"),
    )


def _iam_with_retry(iam_fn, endpoint, action, params, root, sleep):
    """A new key or policy can take seconds to reach every instance: retry 403."""
    for attempt in range(IAM_RETRIES):
        try:
            return iam_fn(endpoint, action, params, root["access_key"], root["secret_key"])
        except AdminApiError as error:
            if error.status != 403 or attempt == IAM_RETRIES - 1:
                raise
            sleep(IAM_RETRY_DELAY)


def create_service_user(endpoint, account_id, name, root, *, iam_fn=None, sleep=time.sleep):
    """As the account root: create the non-root service user, its policy and one key."""
    iam_fn = iam_fn or iam_request
    _iam_with_retry(iam_fn, endpoint, "CreateUser", {"UserName": name}, root, sleep)
    try:
        _iam_with_retry(
            iam_fn, endpoint, "PutUserPolicy",
            {"UserName": name, "PolicyName": "cosi-service", "PolicyDocument": service_policy(account_id)},
            root, sleep,
        )
        _, body = _iam_with_retry(iam_fn, endpoint, "CreateAccessKey", {"UserName": name}, root, sleep)
    except Exception:
        delete_service_user(endpoint, name, root, iam_fn=iam_fn, sleep=sleep)
        raise
    access = re.search(r"<AccessKeyId>([^<]+)</AccessKeyId>", body)
    secret = re.search(r"<SecretAccessKey>([^<]+)</SecretAccessKey>", body)
    if not access or not secret:
        delete_service_user(endpoint, name, root, iam_fn=iam_fn, sleep=sleep)
        raise RuntimeError("IAM did not return an access key for the service user")
    return {"access_key": access.group(1), "secret_key": secret.group(1)}


def delete_service_user(endpoint, name, root, *, iam_fn=None, sleep=time.sleep):
    """Delete the service user's keys, policy and the user itself; absent parts are fine."""
    iam_fn = iam_fn or iam_request

    def call(action, params):
        try:
            return _iam_with_retry(iam_fn, endpoint, action, params, root, sleep)[1]
        except AdminApiError as error:
            if error.status != 404:
                raise
            return ""

    for key_id in re.findall(r"<AccessKeyId>([^<]+)</AccessKeyId>", call("ListAccessKeys", {"UserName": name})):
        call("DeleteAccessKey", {"UserName": name, "AccessKeyId": key_id})
    call("DeleteUserPolicy", {"UserName": name, "PolicyName": "cosi-service"})
    call("DeleteUser", {"UserName": name})


def create(args, *, request_fn=None, iam_fn=None, sleep=time.sleep):
    """Create the account root user, then a non-root service user, and return the
    service user's credentials without persisting them."""
    request_fn = request_fn or signed_request
    if getattr(args, "account_id", None):
        _, body = request_fn(
            "GET", args.endpoint, "/admin/account", {"id": args.account_id}
        )
        details = json.loads(body)
    else:
        details = choose_account(args.endpoint, args.preferred_account, request_fn)
    user_id = f"{details['id']}{args.user}"
    try:
        request_fn("GET", args.endpoint, "/admin/user", {"uid": user_id})
    except AdminApiError as error:
        if error.status != 404:
            raise
    else:
        raise RuntimeError(f"IAM user {args.user!r} already exists without its COSI Secret")

    created_user = True
    try:
        _, body = request_fn(
            "PUT",
            args.endpoint,
            "/admin/user",
            {
                "uid": user_id,
                "display-name": args.user,
                "account-id": details["id"],
                "account-root": "true",
                "generate-key": "true",
                "user-caps": "buckets=*;users=*;usage=read;metadata=read;zone=read",
            },
        )
        response = json.loads(body)
        keys = response.get("keys", [])
        if len(keys) != 1 or not keys[0].get("access_key") or not keys[0].get("secret_key"):
            raise RuntimeError("admin API did not return exactly one access key")
        root = {"access_key": keys[0]["access_key"], "secret_key": keys[0]["secret_key"]}
        service_user = getattr(args, "service_user", None) or DEFAULT_SERVICE_USER
        # The driver never runs as account root. Root is used here once, to create
        # the scoped service user; only that user's key is handed over.
        service = create_service_user(
            args.endpoint, details["id"], service_user, root, iam_fn=iam_fn, sleep=sleep
        )
        credentials = {
            "user_id": user_id,
            "service_user": service_user,
            "access_key": service["access_key"],
            "secret_key": service["secret_key"],
        }
        handoff_name = getattr(args, "handoff_secret_name", None)
        if handoff_name:
            handoff_namespace = getattr(args, "handoff_secret_namespace", None)
            if not handoff_namespace:
                raise ValueError("handoff secret namespace is required with its name")
            publish_handoff_secret(
                handoff_name,
                handoff_namespace,
                credentials,
            )
        return credentials
    except Exception:
        if created_user:
            try:
                request_fn("DELETE", args.endpoint, "/admin/user", {"uid": user_id})
            except Exception:
                pass
        raise


def resolve(args, *, request_fn=None):
    """Resolve and validate an unused service-user identity without creating it."""
    request_fn = request_fn or signed_request
    details = choose_account(args.endpoint, args.preferred_account, request_fn)
    user_id = f"{details['id']}{args.user}"
    try:
        request_fn("GET", args.endpoint, "/admin/user", {"uid": user_id})
    except AdminApiError as error:
        if error.status == 404:
            return {"account_id": details["id"], "user_id": user_id}
        raise
    raise RuntimeError(f"IAM user {args.user!r} already exists without its COSI Secret")


def delete(args, *, request_fn=None, iam_fn=None, sleep=time.sleep):
    """Delete the service user and the bootstrap root user; absent users are fine."""
    request_fn = request_fn or signed_request
    service_user = getattr(args, "service_user", None)
    if service_user:
        # The service user can only be removed by the account root, whose key was
        # discarded after bootstrap: issue a fresh one for this cleanup.
        try:
            _, body = request_fn(
                "POST", args.endpoint, "/admin/user",
                {"uid": args.user_id, "generate-key": "true"},
            )
        except AdminApiError as error:
            if error.status != 404:
                raise
        else:
            keys = json.loads(body).get("keys", [])
            if keys:
                root = {"access_key": keys[-1]["access_key"], "secret_key": keys[-1]["secret_key"]}
                delete_service_user(args.endpoint, service_user, root, iam_fn=iam_fn, sleep=sleep)
    try:
        request_fn("DELETE", args.endpoint, "/admin/user", {"uid": args.user_id})
    except AdminApiError as error:
        if error.status != 404:
            raise


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="action", required=True)

    create_parser = subparsers.add_parser("create")
    create_parser.add_argument("--endpoint", required=True)
    create_parser.add_argument("--user", required=True)
    create_parser.add_argument("--preferred-account", action="append", default=[])
    create_parser.add_argument("--account-id")
    create_parser.add_argument("--service-user", default=DEFAULT_SERVICE_USER)
    create_parser.add_argument("--handoff-secret-name")
    create_parser.add_argument("--handoff-secret-namespace")

    resolve_parser = subparsers.add_parser("resolve")
    resolve_parser.add_argument("--endpoint", required=True)
    resolve_parser.add_argument("--user", required=True)
    resolve_parser.add_argument("--preferred-account", action="append", default=[])

    delete_parser = subparsers.add_parser("delete")
    delete_parser.add_argument("--endpoint", required=True)
    delete_parser.add_argument("--user-id", required=True)
    delete_parser.add_argument("--service-user", default=DEFAULT_SERVICE_USER)
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    if args.action == "create":
        created = create(args)
        safe_output = {"user_id": created["user_id"]}
        print(json.dumps(safe_output, sort_keys=True))
    elif args.action == "resolve":
        print(json.dumps(resolve(args), sort_keys=True))
    else:
        delete(args)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

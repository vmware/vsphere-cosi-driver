"""Unit tests for the standard-library admin bootstrap module."""

import datetime
import hashlib
import io
import json
import re
from types import SimpleNamespace
import urllib.error

import pytest

from smoke import cosi_admin


class FakeResponse:
    def __init__(self, status, body):
        self.status = status
        self._body = body.encode()

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def read(self):
        return self._body


IAM_KEY_XML = (
    "<CreateAccessKeyResponse><CreateAccessKeyResult><AccessKey>"
    "<AccessKeyId>SVCKEY</AccessKeyId><SecretAccessKey>SVCSECRET</SecretAccessKey>"
    "</AccessKey></CreateAccessKeyResult></CreateAccessKeyResponse>"
)


class FakeIam:
    """Records IAM calls made with the account root key and answers like IAM."""

    def __init__(self, fail_on=None):
        self.calls = []
        self.fail_on = fail_on

    def __call__(self, endpoint, action, params, access_key, secret_key):
        self.calls.append((action, dict(params), access_key))
        if action == self.fail_on:
            raise cosi_admin.AdminApiError("POST", "/", 400, "boom")
        if action == "CreateAccessKey":
            return 200, IAM_KEY_XML
        if action == "ListAccessKeys":
            return 200, "<AccessKeyMetadata><AccessKeyId>SVCKEY</AccessKeyId></AccessKeyMetadata>"
        return 200, "<ok/>"


def no_sleep(_seconds):
    pass


def args_for_create():
    return SimpleNamespace(
        endpoint="http://metadata.example:8080",
        user="svc-cosi-smoke-os-1",
        preferred_account=["org-1", "smoke-os-1"],
    )


def test_signed_request_builds_canonical_s3_signature(monkeypatch):
    monkeypatch.setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
    captured = {}

    def open_request(request, timeout):
        captured["request"] = request
        captured["timeout"] = timeout
        return FakeResponse(200, "{}")

    monkeypatch.setattr(cosi_admin.urllib.request, "urlopen", open_request)
    status, body = cosi_admin.signed_request(
        "GET",
        "http://metadata.example:8080",
        "/admin/user",
        {"z": "a b", "a": "1"},
        now=datetime.datetime(2026, 12, 4, 3, 4, 5, tzinfo=datetime.timezone.utc),
    )

    assert (status, body) == (200, "{}")
    request = captured["request"]
    assert request.full_url == "http://metadata.example:8080/admin/user?a=1&z=a%20b"
    assert captured["timeout"] == cosi_admin.REQUEST_TIMEOUT
    headers = {key.lower(): value for key, value in request.header_items()}
    assert headers["host"] == "metadata.example:8080"
    assert headers["x-amz-date"] == "20261204T030405Z"
    assert headers["x-amz-content-sha256"] == hashlib.sha256(b"").hexdigest()
    assert headers["authorization"].startswith(
        "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20261204/us-east-1/s3/aws4_request"
    )
    assert re.search(r"Signature=[0-9a-f]{64}$", headers["authorization"])


def test_signed_request_reports_json_http_errors(monkeypatch):
    monkeypatch.setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
    error = urllib.error.HTTPError(
        "http://metadata.example/admin/user",
        403,
        "Forbidden",
        {},
        io.BytesIO(b'{"Message":"access denied"}'),
    )

    def open_request(*args, **kwargs):
        raise error

    monkeypatch.setattr(cosi_admin.urllib.request, "urlopen", open_request)

    with pytest.raises(cosi_admin.AdminApiError, match="returned 403: access denied") as raised:
        cosi_admin.signed_request("GET", "http://metadata.example", "/admin/user", {})
    assert raised.value.status == 403


def test_choose_account_respects_preferred_order_over_listing_order():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/metadata/account":
            return 200, json.dumps(["account-a", "account-b"])
        details = {
            "account-a": {"id": "account-a", "name": "svc-cosi"},
            "account-b": {"id": "account-b", "name": "org-1"},
        }
        return 200, json.dumps(details[params["id"]])

    result = cosi_admin.choose_account(
        "http://metadata.example", ["", "org-1", "svc-cosi"], request
    )

    assert result == {"id": "account-b", "name": "org-1"}
    assert calls[-1] == ("GET", "/admin/account", {"id": "account-b"})


def test_choose_account_reports_available_accounts():
    def request(method, endpoint, path, params):
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        return 200, '{"id":"account-a","name":"available"}'

    with pytest.raises(RuntimeError, match=r"preferred.*available"):
        cosi_admin.choose_account("http://metadata.example", ["preferred"], request)


def test_create_returns_credentials_and_uses_put_response():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        if path == "/admin/account":
            return 200, '{"id":"account-a","name":"org-1"}'
        if method == "GET":
            raise cosi_admin.AdminApiError(method, path, 404, "missing")
        return 200, json.dumps({"keys": [{"access_key": "AKIA1", "secret_key": "secret1"}]})

    iam = FakeIam()
    assert cosi_admin.create(args_for_create(), request_fn=request, iam_fn=iam, sleep=no_sleep) == {
        "user_id": "account-asvc-cosi-smoke-os-1",
        "service_user": "svc-cosi",
        "access_key": "SVCKEY",
        "secret_key": "SVCSECRET",
    }
    assert calls[-1][0:2] == ("PUT", "/admin/user")
    # The service user is created with the root key; the root key is not handed over.
    assert [action for action, _, _ in iam.calls] == ["CreateUser", "PutUserPolicy", "CreateAccessKey"]
    assert {key for _, _, key in iam.calls} == {"AKIA1"}


def test_create_uses_resolved_account_id():
    calls = []
    args = SimpleNamespace(
        endpoint="http://metadata.example:8080",
        user="svc-cosi-smoke-os-1",
        account_id="account-a",
        preferred_account=[],
    )

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/account":
            return 200, '{"id":"account-a","name":"org-1"}'
        if method == "GET":
            raise cosi_admin.AdminApiError(method, path, 404, "missing")
        return 200, '{"keys":[{"access_key":"AKIA1","secret_key":"secret1"}]}'

    result = cosi_admin.create(args, request_fn=request, iam_fn=FakeIam(), sleep=no_sleep)

    assert result["user_id"] == "account-asvc-cosi-smoke-os-1"
    assert calls[0] == ("GET", "/admin/account", {"id": "account-a"})
    assert all(path != "/admin/metadata/account" for _, path, _ in calls)


def test_resolve_returns_account_and_user_id_without_creating_user():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        if path == "/admin/account":
            return 200, '{"id":"account-a","name":"org-1"}'
        if path == "/admin/user":
            raise cosi_admin.AdminApiError(method, path, 404, "missing")
        raise AssertionError(f"unexpected request: {method} {path} {params}")

    result = cosi_admin.resolve(args_for_create(), request_fn=request)

    assert result == {
        "account_id": "account-a",
        "user_id": "account-asvc-cosi-smoke-os-1",
    }
    assert all(call[0] != "PUT" for call in calls)


def test_publish_handoff_secret_uses_kubernetes_secret(monkeypatch, tmp_path):
    token_path = tmp_path / "token"
    token_path.write_text("service-account-token", encoding="utf-8")
    captured = {}

    def open_request(request, timeout, context):
        captured["request"] = request
        captured["timeout"] = timeout
        captured["context"] = context
        return FakeResponse(201, "")

    monkeypatch.setattr(cosi_admin, "SERVICE_ACCOUNT_TOKEN", str(token_path))
    monkeypatch.setattr(cosi_admin, "SERVICE_ACCOUNT_CA", str(token_path))
    monkeypatch.setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
    monkeypatch.setenv("KUBERNETES_SERVICE_PORT_HTTPS", "443")
    monkeypatch.setattr(cosi_admin.ssl, "create_default_context", lambda cafile: cafile)
    monkeypatch.setattr(cosi_admin.urllib.request, "urlopen", open_request)

    cosi_admin.publish_handoff_secret(
        "handoff",
        "smoke-ns",
        {"user_id": "user-1", "access_key": "AKIA1", "secret_key": "secret1"},
    )

    request = captured["request"]
    payload = json.loads(request.data)
    assert request.full_url == "https://10.0.0.1:443/api/v1/namespaces/smoke-ns/secrets"
    assert request.get_header("Authorization") == "Bearer service-account-token"
    assert payload["metadata"] == {"name": "handoff"}
    assert payload["data"] == {
        "user_id": "dXNlci0x",
        "access_key": "QUtJQTE=",
        "secret_key": "c2VjcmV0MQ==",
    }


def test_create_removes_user_when_key_response_is_invalid():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        if path == "/admin/account":
            return 200, '{"id":"account-a","name":"org-1"}'
        if method == "GET":
            raise cosi_admin.AdminApiError(method, path, 404, "missing")
        if method == "PUT":
            return 200, '{"keys":[]}'
        return 204, ""

    with pytest.raises(RuntimeError, match="exactly one access key"):
        cosi_admin.create(args_for_create(), request_fn=request)
    assert calls[-1][0:2] == ("DELETE", "/admin/user")


def test_main_does_not_print_credentials(monkeypatch, capsys):
    monkeypatch.setattr(
        cosi_admin,
        "create",
        lambda args: {
            "user_id": "account-aservice-user",
            "access_key": "AKIA1",
            "secret_key": "secret1",
        },
    )

    assert cosi_admin.main([
        "create",
        "--endpoint",
        "http://metadata.example",
        "--user",
        "service-user",
    ]) == 0
    output = capsys.readouterr().out
    assert json.loads(output) == {"user_id": "account-aservice-user"}
    assert "AKIA1" not in output
    assert "secret1" not in output


def test_create_rejects_existing_user_without_deleting_it():
    def request(method, endpoint, path, params):
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        if path == "/admin/account":
            return 200, '{"id":"account-a","name":"org-1"}'
        return 200, '{}'

    with pytest.raises(RuntimeError, match="already exists"):
        cosi_admin.create(args_for_create(), request_fn=request)


def test_delete_ignores_not_found_and_reports_other_errors():
    calls = []

    def not_found(method, endpoint, path, params):
        calls.append(path)
        raise cosi_admin.AdminApiError(method, path, 404, "missing")

    cosi_admin.delete(
        SimpleNamespace(endpoint="http://metadata.example", user_id="account-auser"),
        request_fn=not_found,
    )
    assert calls == ["/admin/user"]

    def forbidden(method, endpoint, path, params):
        raise cosi_admin.AdminApiError(method, path, 403, "denied")

    with pytest.raises(cosi_admin.AdminApiError, match="returned 403"):
        cosi_admin.delete(
            SimpleNamespace(endpoint="http://metadata.example", user_id="account-auser"),
            request_fn=forbidden,
        )


def test_service_policy_is_scoped_and_includes_get_user_policy():
    policy = json.loads(cosi_admin.service_policy("acct-1"))
    iam, s3 = policy["Statement"]
    assert iam["Resource"] == "arn:aws:iam::acct-1:user/ba-*"
    assert set(iam["Action"]) == {
        "iam:CreateUser", "iam:DeleteUser", "iam:PutUserPolicy", "iam:DeleteUserPolicy",
        "iam:GetUserPolicy", "iam:ListAccessKeys", "iam:CreateAccessKey", "iam:DeleteAccessKey",
    }
    assert s3["Resource"] == "arn:aws:s3:::bc-*"
    assert set(s3["Action"]) == {"s3:CreateBucket", "s3:DeleteBucket", "s3:ListBucket"}
    assert all(st["Effect"] == "Allow" for st in policy["Statement"])


def test_create_service_user_attaches_the_policy_and_returns_its_key():
    iam = FakeIam()
    key = cosi_admin.create_service_user(
        "http://iam", "acct-1", "svc-cosi",
        {"access_key": "ROOT", "secret_key": "ROOTSECRET"}, iam_fn=iam, sleep=no_sleep,
    )
    assert key == {"access_key": "SVCKEY", "secret_key": "SVCSECRET"}
    put = [params for action, params, _ in iam.calls if action == "PutUserPolicy"][0]
    assert put["UserName"] == "svc-cosi" and put["PolicyName"] == "cosi-service"
    assert put["PolicyDocument"] == cosi_admin.service_policy("acct-1")


def test_create_service_user_cleans_up_when_policy_fails():
    iam = FakeIam(fail_on="PutUserPolicy")
    with pytest.raises(cosi_admin.AdminApiError):
        cosi_admin.create_service_user(
            "http://iam", "acct-1", "svc-cosi",
            {"access_key": "ROOT", "secret_key": "S"}, iam_fn=iam, sleep=no_sleep,
        )
    assert [a for a, _, _ in iam.calls][-1] == "DeleteUser"


def test_iam_calls_retry_while_a_new_key_propagates():
    attempts = []

    def flaky(endpoint, action, params, access_key, secret_key):
        attempts.append(action)
        if len(attempts) < 3:
            raise cosi_admin.AdminApiError("POST", "/", 403, "InvalidAccessKeyId")
        return 200, "<ok/>"

    cosi_admin._iam_with_retry(flaky, "http://iam", "CreateUser", {}, {"access_key": "a", "secret_key": "b"}, no_sleep)
    assert len(attempts) == 3


def test_delete_removes_service_user_with_a_fresh_root_key_then_the_root_user():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, dict(params)))
        if method == "POST":
            return 200, '{"keys":[{"access_key":"OLD","secret_key":"x"},{"access_key":"NEWROOT","secret_key":"y"}]}'
        return 204, ""

    iam = FakeIam()
    cosi_admin.delete(
        SimpleNamespace(endpoint="http://e", user_id="acct-1root", service_user="svc-cosi"),
        request_fn=request, iam_fn=iam, sleep=no_sleep,
    )
    assert calls[0] == ("POST", "/admin/user", {"uid": "acct-1root", "generate-key": "true"})
    assert [a for a, _, _ in iam.calls] == [
        "ListAccessKeys", "DeleteAccessKey", "DeleteUserPolicy", "DeleteUser",
    ]
    assert {key for _, _, key in iam.calls} == {"NEWROOT"}
    assert calls[-1][0:2] == ("DELETE", "/admin/user")

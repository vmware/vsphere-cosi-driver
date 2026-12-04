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


def test_choose_account_returns_first_preferred_match():
    calls = []

    def request(method, endpoint, path, params):
        calls.append((method, path, params))
        if path == "/admin/metadata/account":
            return 200, json.dumps(["account-a", "account-b"])
        details = {
            "account-a": {"id": "account-a", "name": "other"},
            "account-b": {"id": "account-b", "name": "preferred"},
        }
        return 200, json.dumps(details[params["id"]])

    result = cosi_admin.choose_account("http://metadata.example", ["preferred"], request)

    assert result == {"id": "account-b", "name": "preferred"}
    assert calls[-1] == ("GET", "/admin/account", {"id": "account-b"})


def test_choose_account_reports_available_accounts():
    def request(method, endpoint, path, params):
        if path == "/admin/metadata/account":
            return 200, '["account-a"]'
        return 200, '{"id":"account-a","name":"available"}'

    with pytest.raises(RuntimeError, match=r"preferred.*available"):
        cosi_admin.choose_account("http://metadata.example", ["preferred"], request)


def test_create_writes_credentials_and_uses_put_response(tmp_path):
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

    cosi_admin.create(args_for_create(), output_dir=tmp_path, request_fn=request)

    assert (tmp_path / "cosi-user-id").read_text() == "account-asvc-cosi-smoke-os-1"
    assert json.loads((tmp_path / "cosi-bootstrap.json").read_text()) == {
        "user_id": "account-asvc-cosi-smoke-os-1",
        "access_key": "AKIA1",
        "secret_key": "secret1",
    }
    assert (tmp_path / "cosi-bootstrap.json").stat().st_mode & 0o777 == 0o600
    assert calls[-1][0:2] == ("PUT", "/admin/user")


def test_create_removes_user_when_key_response_is_invalid(tmp_path):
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
        cosi_admin.create(args_for_create(), output_dir=tmp_path, request_fn=request)
    assert calls[-1][0:2] == ("DELETE", "/admin/user")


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

import os
from dataclasses import replace

import pytest
from kubernetes import client, config as kube_config

import e2e_config

HERE = os.path.dirname(os.path.abspath(__file__))
DEFAULT_CONFIG = os.path.join(HERE, "config", "config.yaml")
REQUEST_TIMEOUT = 15  # seconds; keeps a dead API from hanging the run


def pytest_addoption(parser):
    parser.addoption("--config", default=DEFAULT_CONFIG,
                     help="e2e config file (default: config/config.yaml)")
    parser.addoption("--kubeconfig", default=None,
                     help="kubeconfig path (overrides cluster.kubeconfig in --config)")
    parser.addoption("--context", default=None,
                     help="Kubernetes context (overrides cluster.context in --config)")
    parser.addoption("--system-namespace", default=None,
                     help="generated Supervisor Service namespace (or set COSI_SYSTEM_NAMESPACE)")
    parser.addoption("--objectstore-name", default=None,
                     help="ObjectStore name for the COSI smoke tests")
    parser.addoption("--objectstore-namespace", default=None,
                     help="ObjectStore namespace for the COSI smoke tests")
    parser.addoption("--target-namespace", default=None,
                     help="BucketClaim and consumer namespace for the COSI smoke tests")


def _smoke_objectstore_configured(config):
    if config.getoption("--objectstore-name") or os.environ.get("COSI_OBJECTSTORE_NAME"):
        return True
    try:
        return bool(e2e_config.load(os.path.abspath(config.getoption("--config"))).smoke.objectstore_name)
    except (OSError, ValueError):
        return True


def pytest_collection_modifyitems(config, items):
    smoke_configured = _smoke_objectstore_configured(config)
    for item in items:
        path_parts = item.path.relative_to(config.rootpath).parts
        if "unit" in path_parts:
            item.add_marker(pytest.mark.unit)
        if "smoke" in path_parts:
            item.add_marker(pytest.mark.smoke)
            smoke_index = path_parts.index("smoke")
            if smoke_index + 1 < len(path_parts):
                suite = path_parts[smoke_index + 1]
                if suite in {"bucketaccess", "bucketclaim", "osap"}:
                    item.add_marker(getattr(pytest.mark, suite))
            if not smoke_configured:
                item.add_marker(pytest.mark.skip(
                    reason="set smoke.objectstore_name or --objectstore-name to enable smoke tests"))


@pytest.fixture(scope="session")
def cfg(request):
    path = os.path.abspath(request.config.getoption("--config"))
    try:
        loaded = e2e_config.load(path)
    except (OSError, ValueError) as e:
        pytest.fail(f"invalid e2e config {path}: {e}", pytrace=False)

    cluster = loaded.cluster
    kubeconfig = request.config.getoption("--kubeconfig")
    context = request.config.getoption("--context")
    if kubeconfig:
        cluster = replace(cluster, kubeconfig=kubeconfig)
    if context:
        cluster = replace(cluster, context=context)
    return replace(loaded, cluster=cluster)


def _namespace_override(request):
    return (request.config.getoption("--system-namespace")
            or os.environ.get("COSI_SYSTEM_NAMESPACE"))


@pytest.fixture(scope="session")
def driver_namespace(request, cfg):
    """Resolve the generated Supervisor Service namespace when one is supplied.

    Local kind keeps the static namespace from config. Supervisor packages are
    installed into an AppPlatform-generated ``svc-cosi-*`` namespace, so the
    E2E command must pass that namespace instead of using a source-manifest
    placeholder.
    """
    namespace = _namespace_override(request) or cfg.driver.namespace
    if not namespace:
        raise pytest.UsageError(
            "Supervisor E2E requires --system-namespace or COSI_SYSTEM_NAMESPACE "
            "for the generated svc-cosi-* namespace"
        )
    return namespace


@pytest.fixture(scope="session")
def controller_namespace(request, cfg):
    """The COSI controller shares the generated service namespace on Supervisor."""
    namespace = _namespace_override(request) or cfg.controller.namespace
    if not namespace:
        raise pytest.UsageError(
            "Supervisor E2E requires --system-namespace or COSI_SYSTEM_NAMESPACE "
            "for the generated svc-cosi-* namespace"
        )
    return namespace


@pytest.fixture(scope="session")
def api_client(cfg):
    """ApiClient bound to the configured kubeconfig and context.

    Checks the API is reachable before any test talks to the cluster.
    """
    ctx = cfg.cluster.context
    try:
        conf = client.Configuration()
        kube_config.load_kube_config(config_file=e2e_config.kubeconfig_path(cfg),
                                     context=ctx, client_configuration=conf)
        conf.retries = 0  # urllib3 default would multiply the timeout on a dead API
        api = client.ApiClient(conf)
    except (OSError, kube_config.ConfigException) as e:
        pytest.fail(f"cannot use context {ctx!r} from {e2e_config.kubeconfig_path(cfg)}: {e}",
                    pytrace=False)
    try:
        client.VersionApi(api).get_code(_request_timeout=REQUEST_TIMEOUT)
    except Exception as e:
        pytest.fail(f"API server for context {ctx!r} is unreachable ({type(e).__name__}). "
                    "Is the cluster up? For kind run `make local-dev`.", pytrace=False)
    return api


@pytest.fixture(scope="session")
def core_v1(api_client):
    return client.CoreV1Api(api_client)


@pytest.fixture(scope="session")
def apps_v1(api_client):
    return client.AppsV1Api(api_client)


@pytest.fixture(scope="session")
def coordination_v1(api_client):
    return client.CoordinationV1Api(api_client)

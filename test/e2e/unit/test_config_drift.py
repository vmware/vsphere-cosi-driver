"""Guards the names that are repeated across the Go code, the manifests, the deploy script and
the shipped config. No cluster needed."""
import os
import re

import yaml

import e2e_config

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
SHIPPED = os.path.join(ROOT, "test", "e2e", "config", "config.yaml")


def _read(*parts):
    with open(os.path.join(ROOT, *parts)) as f:
        return f.read()


def _script_var(name):
    match = re.search(rf'^{name}="([^"]+)"', _read("hack", "deploy-kind-cluster.sh"), re.M)
    assert match, f"{name} not found in hack/deploy-kind-cluster.sh"
    return match.group(1)


def _supervisor_deployment():
    docs = yaml.safe_load_all(_read("manifests", "supervisor", "cosi.yaml"))
    return next(d for d in docs if d and d.get("kind") == "Deployment")


def _minio(kind, name):
    docs = yaml.safe_load_all(_read("hack", "kind", "minio.yaml"))
    return next(d for d in docs if d and d.get("kind") == kind and d["metadata"]["name"] == name)


def _service_url(name, port_name):
    service = _minio("Service", name)
    port = next(p["port"] for p in service["spec"]["ports"] if p["name"] == port_name)
    return f"http://{name}.{service['metadata']['namespace']}.svc.cluster.local:{port}"


def _container_env(deployment):
    container = _minio("Deployment", deployment)["spec"]["template"]["spec"]["containers"][0]
    return {e["name"]: e["value"] for e in container.get("env", [])}


def _expand(value):
    return re.sub(r"\$\{(\w+)\}", lambda m: _script_var(m.group(1)), value)


def test_default_driver_name_matches_go_constant():
    go = re.search(r'Name\s*=\s*"([^"]+)"', _read("pkg", "cosi", "types", "constants.go"))
    assert go, "types.Name not found"
    assert e2e_config.Driver().name == go.group(1)


def test_shipped_config_driver_matches_supervisor_manifest():
    deploy = _supervisor_deployment()
    cfg = e2e_config.load(SHIPPED)
    assert cfg.driver.namespace == deploy["metadata"]["namespace"]
    assert cfg.driver.deployment == deploy["metadata"]["name"]


def test_shipped_config_matches_deploy_script():
    cfg = e2e_config.load(SHIPPED)
    assert cfg.driver.namespace == _script_var("DRIVER_NS")
    assert cfg.driver.deployment == _script_var("DRIVER_DEPLOY")
    assert cfg.controller.namespace == _script_var("CONTROLLER_NS")
    assert cfg.controller.deployment == _script_var("CONTROLLER_DEPLOY")


def test_kind_service_secret_matches_resolver_and_minio_services():
    script = _read("hack", "deploy-kind-cluster.sh")
    prefix = re.search(r'ServiceSecretPrefix\s*=\s*"([^"]+)"', _read("pkg", "cosi", "types", "constants.go"))
    assert prefix, "types.ServiceSecretPrefix not found"

    assert _script_var("SERVICE_SECRET") == prefix.group(1) + "-${OBJECTSTORE_NAMESPACE}-${OBJECTSTORE_NAME}"
    assert _expand(_script_var("MINIO_S3_ENDPOINT")) == _service_url("minio", "s3")
    assert _expand(_script_var("SHIM_ENDPOINT")) == _service_url(_script_var("SHIM_DEPLOY"), "iam")
    assert '--from-literal=s3Endpoint="${MINIO_S3_ENDPOINT}"' in script
    assert '--from-literal=iamEndpoint="${SHIM_ENDPOINT}"' in script


def test_kind_iam_shim_reaches_minio_as_its_root_user():
    minio = _container_env("minio")
    shim = _container_env(_script_var("SHIM_DEPLOY"))

    assert shim["MINIO_ENDPOINT"] == _service_url("minio", "s3")
    assert shim["MINIO_ROOT_USER"] == minio["MINIO_ROOT_USER"] == _script_var("MINIO_ROOT_USER")
    assert shim["MINIO_ROOT_PASSWORD"] == minio["MINIO_ROOT_PASSWORD"] == _script_var("MINIO_ROOT_PASSWORD")

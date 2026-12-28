"""Strict loader for the e2e test config."""
import hashlib
import os
from dataclasses import dataclass, fields

import yaml

@dataclass(frozen=True)
class Cluster:
    context: str
    kubeconfig: str = "~/.kube/config"


@dataclass(frozen=True)
class Driver:
    name: str = "cosi.vsphere.vmware.com"
    namespace: str = "vmware-system-cosi"
    deployment: str = "vsphere-cosi-controller"


@dataclass(frozen=True)
class Controller:
    namespace: str = "kube-system"
    deployment: str = "cosi-controller"


@dataclass(frozen=True)
class Smoke:
    objectstore_name: str = ""
    objectstore_namespace: str = ""
    target_namespace: str = "smoke-os-1-ns"


@dataclass(frozen=True)
class Config:
    cluster: Cluster
    driver: Driver
    controller: Controller
    smoke: Smoke


def service_secret_name(namespace, name):
    """Return the canonical ObjectStore-specific COSI service Secret name."""
    digest = hashlib.sha256(f"{namespace}/{name}".encode()).hexdigest()
    return f"svc-cosi-{namespace}-{name}-{digest[:12]}"


def _section(raw, name, cls):
    data = raw.get(name) or {}
    if not isinstance(data, dict):
        raise ValueError(f"{name}: expected a mapping")
    known = {f.name for f in fields(cls)}
    unknown = sorted(set(data) - known)
    if unknown:
        raise ValueError(f"{name}: unknown key(s) {unknown}; allowed: {sorted(known)}")
    return cls(**data)


def load(path):
    with open(path) as f:
        raw = yaml.safe_load(f) or {}
    if not isinstance(raw, dict):
        raise ValueError(f"{path}: expected a mapping at the top level")
    unknown = sorted(set(raw) - {"cluster", "driver", "controller", "smoke"})
    if unknown:
        raise ValueError(f"unknown top-level key(s) {unknown}")
    if not (raw.get("cluster") or {}).get("context"):
        raise ValueError("cluster.context is required (the suite never uses the current context)")
    cfg = Config(
        cluster=_section(raw, "cluster", Cluster),
        driver=_section(raw, "driver", Driver),
        controller=_section(raw, "controller", Controller),
        smoke=_section(raw, "smoke", Smoke),
    )
    return cfg


def kubeconfig_path(cfg):
    return os.path.expanduser(cfg.cluster.kubeconfig)

"""The handle every BucketAccess test receives."""

from dataclasses import dataclass
from typing import Any


@dataclass
class Env:
    """Clients and names a test needs to create, probe and clean up COSI objects."""

    custom_objects: Any
    core_v1: Any
    apps_v1: Any
    smoke: Any  # the smoke configuration (timeouts, ObjectStore ref, images)
    namespace: str  # namespace the claims, accesses and probe pods live in
    bucket_class: str
    access_class: str
    probe_pod: str = ""  # the long-lived runner pod, created on the first probe

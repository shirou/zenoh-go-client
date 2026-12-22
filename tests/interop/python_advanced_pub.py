"""Publish --count samples with an advanced publisher, then stay until stdin ends.

READY follows the last sample, so whoever subscribes after it depends on the
publisher's cache.
"""

import sys

# The advanced API needs a later zenoh-python than the other scripts use.
sys.path.insert(0, "/opt/zenoh-ext")

import argparse  # noqa: E402
import json  # noqa: E402
import os  # noqa: E402

import zenoh  # noqa: E402
from zenoh.ext import (  # noqa: E402
    CacheConfig,
    MissDetectionConfig,
    declare_advanced_publisher,
)

from python_common import DONE, READY, emit  # noqa: E402


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--count", type=int, required=True)
    p.add_argument("--cache", type=int, required=True)
    args = p.parse_args()

    cfg = zenoh.Config()
    cfg.insert_json5("connect/endpoints", json.dumps([os.environ["ZENOH_ENDPOINTS"]]))
    cfg.insert_json5("mode", '"client"')
    cfg.insert_json5("scouting/multicast/enabled", "false")
    # A publisher with a cache cannot be declared without it.
    cfg.insert_json5("timestamping/enabled", "true")
    with zenoh.open(cfg) as session:
        pub = declare_advanced_publisher(
            session,
            args.key,
            cache=CacheConfig(max_samples=args.cache),
            sample_miss_detection=MissDetectionConfig(heartbeat=0.2, sporadic_heartbeat=None),
            publisher_detection=True,
        )
        for i in range(args.count):
            pub.put(f"msg-{i}")
        emit(READY)
        sys.stdin.readline()
        pub.undeclare()
        emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

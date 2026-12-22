"""Print the samples an advanced subscriber gets, until --count were received.

--history and --recovery select how it gets the samples it did not see live.
"""

import sys

# The advanced API needs a later zenoh-python than the other scripts use.
sys.path.insert(0, "/opt/zenoh-ext")

import argparse  # noqa: E402

from zenoh.ext import (  # noqa: E402
    HistoryConfig,
    RecoveryConfig,
    declare_advanced_subscriber,
)

from python_common import DONE, READY, emit, open_session, sample_to_json  # noqa: E402


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--count", type=int, required=True)
    p.add_argument("--history", action="store_true")
    p.add_argument("--recovery", action="store_true")
    args = p.parse_args()

    with open_session() as session:
        sub = declare_advanced_subscriber(
            session,
            args.key,
            history=HistoryConfig(detect_late_publishers=True) if args.history else None,
            recovery=RecoveryConfig(periodic_queries=None, heartbeat=True) if args.recovery else None,
            subscriber_detection=True,
        )
        emit(READY)
        for _ in range(args.count):
            emit(sample_to_json(sub.recv()))
        sub.undeclare()
        emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

"""Issue one Get on --key and print each reply as JSON; finish with DONE."""

import argparse
import sys

from python_common import DONE, READY, emit, open_session, reply_to_json


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--attachment", default=None)
    p.add_argument("--payload", default=None)
    p.add_argument("--encoding", default=None)
    args = p.parse_args()

    with open_session() as session:
        emit(READY)
        options = {
            name: value
            for name in ("attachment", "payload", "encoding")
            if (value := getattr(args, name)) is not None
        }
        for reply in session.get(args.key, **options):
            emit(reply_to_json(reply))
        emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

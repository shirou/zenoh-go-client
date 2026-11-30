"""Issue one Get on --key and print each reply as JSON; finish with DONE."""

import argparse
import sys

from python_common import DONE, READY, emit, open_session, reply_to_json


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--attachment", default=None)
    args = p.parse_args()

    with open_session() as session:
        emit(READY)
        replies = (
            session.get(args.key)
            if args.attachment is None
            else session.get(args.key, attachment=args.attachment)
        )
        for reply in replies:
            emit(reply_to_json(reply))
        emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

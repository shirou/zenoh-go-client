"""Declare a queryable on --key. Each query receives one reply with --reply-payload.

With --echo-attachment, each query also emits {"query_attachment": <base64|null>}.
With --echo-value, each query also emits
{"query_payload": <base64|null>, "query_encoding": <string|null>}.
"""

import argparse
import json
import sys

from python_common import DONE, READY, emit, encode_attachment, open_session


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--reply-key", default=None, help="key to reply on (defaults to --key)")
    p.add_argument("--reply-payload", default="ok")
    p.add_argument("--reply-attachment", default=None)
    p.add_argument("--reply-delete", action="store_true", help="reply with a delete")
    p.add_argument("--echo-attachment", action="store_true")
    p.add_argument("--echo-value", action="store_true")
    args = p.parse_args()
    reply_key = args.reply_key or args.key

    def on_query(query):
        if args.echo_attachment:
            emit(json.dumps({"query_attachment": encode_attachment(query.attachment)}))
        if args.echo_value:
            value = {
                "query_payload": encode_attachment(query.payload),
                "query_encoding": None if query.encoding is None else str(query.encoding),
            }
            emit(json.dumps(value))
        if args.reply_delete:
            query.reply_del(reply_key, attachment=args.reply_attachment)
        elif args.reply_attachment is None:
            query.reply(reply_key, args.reply_payload)
        else:
            query.reply(reply_key, args.reply_payload, attachment=args.reply_attachment)

    with open_session() as session:
        qbl = session.declare_queryable(args.key, on_query)
        emit(READY)
        # Block until the test runner signals end-of-input on stdin.
        sys.stdin.readline()
        qbl.undeclare()
        emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

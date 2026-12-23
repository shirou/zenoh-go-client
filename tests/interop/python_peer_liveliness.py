"""In peer mode, declare --token, get --key's tokens, then leave abruptly.

Emits one record per token found, then {"seconds": <duration of the get>},
then READY
and, after GO on stdin, DONE.
"""

import argparse
import json
import os
import sys
import time

from python_common import DONE, GO, READY, emit
from python_peer_sub import open_peer_session


def main() -> None:
    p = argparse.ArgumentParser()
    p.add_argument("--key", required=True)
    p.add_argument("--token", required=True)
    args = p.parse_args()

    session = open_peer_session(scout=False)
    token = session.liveliness().declare_token(args.token)
    # Let the declarations of the other peer arrive.
    time.sleep(0.5)
    start = time.monotonic()
    for reply in session.liveliness().get(args.key, timeout=10.0):
        if reply.ok is not None:
            emit(json.dumps({"key": str(reply.ok.key_expr)}))
    emit(json.dumps({"seconds": time.monotonic() - start}))
    emit(READY)
    # Wait for the other side to have seen the token.
    while sys.stdin.readline().strip() != GO:
        pass
    emit(DONE)
    # Exit without undeclaring the token or closing the session. The variable
    # keeps the token declared until then.
    os._exit(0)


if __name__ == "__main__":
    main()

"""Check that --payload holds the values below, then emit them serialized here.

Both sides know the value: a tuple of a uint16, a float32, a string, and a
dict from strings to lists of int64.
"""

import argparse
import base64
import sys

import zenoh
from zenoh.ext import Float32, Int64, UInt16, z_deserialize, z_serialize

from python_common import DONE, emit, encode_payload

TYPE = tuple[UInt16, Float32, str, dict[str, list[Int64]]]
VALUE = (UInt16(500), Float32(1234.0), "tést", {"a": [Int64(-100), Int64(2**40)], "b": []})


def main() -> int:
    p = argparse.ArgumentParser()
    p.add_argument("--payload", required=True, help="base64")
    args = p.parse_args()

    got = z_deserialize(TYPE, zenoh.ZBytes(base64.b64decode(args.payload)))
    if got != VALUE:
        print(f"got {got!r}, want {VALUE!r}", file=sys.stderr)
        return 1
    emit(encode_payload(z_serialize(VALUE).to_bytes()))
    emit(DONE)
    return 0


if __name__ == "__main__":
    sys.exit(main())

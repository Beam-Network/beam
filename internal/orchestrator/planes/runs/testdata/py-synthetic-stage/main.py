"""@beam/py-synthetic-stage 1.0.0: one shard of a synthetic pipeline over a stream lane.

A member-run/v3 session program on a seat with the seat-socket feature: its shard from the
directory, frames in from the previous shard (shard 0 generates them from the seed), the
deterministic transform out to the next shard, and the pipeline checksum on the last shard. The
code is beam_stage.py and beam_seat.py (shared with @beam/py-synthetic-audit).
"""

import sys

sys.dont_write_bytecode = True

import beam_stage  # noqa: E402

if __name__ == "__main__":
    beam_stage.main("stage")

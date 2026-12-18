# SPDX-License-Identifier: GPL-3.0-or-later
"""What one conformance check found, in the form the test driver reads."""
from dataclasses import dataclass, field
from pathlib import Path


@dataclass(frozen=True)
class Verdict:
    """The result of one check. `failing` decides; `bits` decides only where the group asks for strict bits."""
    cases: int                                    # compared cases
    failing: tuple = ()                           # ids that differ or are unsupported
    bits: tuple = ()                              # ids with a paired binary64 bit difference
    evidence: Path | None = None                  # the check's task directory, below the output it was given
    summary: dict = field(default_factory=dict)   # counts and details a failure message shows

    @classmethod
    def from_report(cls, report, ids, bit_ids, **rest):
        """Build from a report with semantic_pass and bitwise_pass; refuse ids that do not explain them.

        Without the check, a report that failed without naming a case would become a passing verdict.
        """
        ids, bit_ids = tuple(dict.fromkeys(ids)), tuple(dict.fromkeys(bit_ids))
        if report["semantic_pass"] != (not ids) or report["bitwise_pass"] != (not ids and not bit_ids):
            raise ValueError(f"the report's verdict (semantic_pass={report['semantic_pass']}, "
                             f"bitwise_pass={report['bitwise_pass']}) disagrees with its {len(ids)} failing and "
                             f"{len(bit_ids)} bit-difference ids")
        return cls(failing=ids, bits=bit_ids, **rest)

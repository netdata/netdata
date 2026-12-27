# SPDX-License-Identifier: GPL-3.0-or-later
"""What one conformance check found, in the form the test driver reads."""
from dataclasses import dataclass, field
from pathlib import Path


@dataclass(frozen=True)
class Verdict:
    """The result of one check. `failing` decides; `bits` decides only where the group asks for strict bits."""
    cases: int                                    # compared cases; at least one, and at least the failing ids
    failing: tuple = ()                           # ids that differ or are unsupported
    bits: tuple = ()                              # ids with a paired binary64 bit difference
    evidence: Path | None = None                  # the check's task directory, below the output it was given
    summary: dict = field(default_factory=dict)   # counts and details a failure message shows
    bits_checked: bool = False                    # the check compared bit patterns (set by from_report)

    def __post_init__(self):
        for name in ("failing", "bits"):
            ids = tuple(getattr(self, name))
            if any(type(ident) is not str for ident in ids):
                raise TypeError(f"Verdict.{name}: every id must be a string")
            object.__setattr__(self, name, ids)
        # A check that read nothing must not pass; a group with legitimately no cases would have to say so.
        if type(self.cases) is not int or self.cases < max(1, len(self.failing)):
            raise ValueError(f"Verdict: {self.cases!r} cases cannot hold {len(self.failing)} failing ids; "
                             "a check compares at least one case")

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
        return cls(failing=ids, bits=bit_ids, bits_checked=True, **rest)

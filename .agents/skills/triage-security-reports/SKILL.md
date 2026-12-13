---
name: triage-security-reports
description: >-
  Assess a reported Netdata Agent vulnerability or proposed security fix. Weigh practical exploitability, privilege
  gain, evidence and user regressions. Use the analyzer-specific skill for scanner alert handling.
---

# Triage a security report

Give the maintainer two decisions. What risk does the report establish on a supported deployment? What action does
the evidence warrant?

For support scope, private reporting and disclosure, follow the
[Netdata security policy](https://github.com/netdata/netdata/security/policy).
Keep private report details in their authorized channel. Even after names are removed, an affected component paired
with a failure condition can reveal an unpublished vulnerability. Omit revealing combinations from external search
queries and from any sanitized notes saved under `<repo>/.local/audits/security-reports/`.
See `AGENTS.md#sensitive-data-in-durable-artifacts`. A triage request authorizes assessment only.

## Establish what the actor gains

- Identify the affected version, component, install method and configuration. Trace the shipped entry point with the
  relevant domain skill. For an installer report, check the package or installer hook and the account that runs it.
- Identify who controls the input, what access they already need, and which user, service or tenant normally owns
  the protected operation or data. State the new capability in concrete terms. If an administrator can already
  perform the operation, check whether the report shows any additional authority or effect on another principal.
- Check the prerequisites against defaults and supported alternatives. For a claimed race, determine whether ordinary
  pre-existing state suffices or a narrow timing window is required. Describe which deployments satisfy those
  conditions. Give a frequency estimate only when there is evidence for it.
- Mark consequential claims as observed, supported by source, or still hypothetical. Cite the evidence for each
  platform or route where the outcome differs. A test demonstrating a bad write establishes that write. Claiming
  privilege escalation also requires evidence of who can cause it and what privileged effect follows.
- Assess the consequence and its scope. Consider unauthorized reads or writes and loss of monitoring as well as
  elevated privileges. A well-supported source trace can establish impact without a working exploit or an incident
  report. If a link is missing, name the specific fact that would change the verdict.

## Choose the next step

### No concrete remedy yet

Identify the protection at stake and the legitimate operation users should retain. Give each established exposure
a disposition even while the fix is being chosen. For an unresolved claim, the recommendation can end with the
evidence check needed to settle that claim.

### A concrete remedy is available

Assess a fix or mitigation proposed by either the reporter or the maintainer.

- Check which trust boundary it enforces and whether it addresses the reachable cause across affected routes,
  including failure and fallback behavior.
- Describe one concrete workflow before and after the change. Who loses a capability, gains a manual step, or faces
  downtime? Distinguish affected platforms, fresh installs and upgrades where those differences matter.
- Compare the proposed fix with a feasible alternative that preserves the workflow, when one exists. Explain the
  remaining exposure and how to verify both the security property and ordinary user behavior. If a regression is
  unavoidable, state the trade-off for the maintainer.

## Give a disposition

Lead with the **finding and urgency**, then the **recommended next step**. Cite the decisive evidence and any
uncertainty that could change the decision. When assessing a concrete remedy, include its effect on users.

- Recommend prompt remediation of an established privilege escalation or comparably serious exposure. A costly
  remedy calls for a better fix or interim mitigation while the issue is addressed.
- For other established exposures, recommend a fix with urgency proportionate to impact and practical reachability.
  If accepting the residual risk is reasonable, explain why and leave that decision to the maintainer.
- For an unresolved claim, identify the smallest check that would settle it and any interim mitigation warranted.
  Investigate promptly when the available evidence makes serious harm credible.
- When the evidence establishes an ordinary failure, identify its reliability impact and assess a fix on those
  merits. Recommend optional hardening, or closure of the security claim, when the evidence warrants it. For closure,
  identify the failed prerequisite or the authority the actor already has.

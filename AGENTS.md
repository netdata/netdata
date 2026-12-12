# Netdata Agent

## Goals

You MUST establish the root cause before proposing a fix and trace callers and consequences before patching code.
Reuse existing mechanisms where appropriate. Prioritize correctness, performance, maintainability, portability,
security and consistency across the Netdata Agent.

Read scoped `AGENTS.md` files for affected paths. You MUST follow links here to the applicable rules before acting,
including when a skill cites this file. Paths are repo-relative unless marked otherwise.

## Working With The User

Investigate first. Be concise, lead with the result, challenge unsupported claims and explain risks. The user owns
scope, design forks, risk acceptance, destructive actions and final judgment. Follow the
[decision procedure](.agents/instructions/planning.md#working-with-the-user) before asking.

## Skill Selection

Use the [selection rules and index](.agents/skills/INDEX.md#skill-selection) and descriptions to select by task and
contract. Start collector work with `collectors-authoring`. Read prerequisites and relevant references. Verify claims
at their sources. Reviewers apply the same contracts. Reading a workflow grants no permission to execute it.

## SOW System

Project SOW status: initialized

### When A SOW Is Required

- Investigation, explanation and review alone are read-only. No SOW or branch unless tracking is requested.
  Do not change source, tracked docs, Git or remote state.
- Before changes, [classify the work](.agents/instructions/sow.md#when-a-sow-is-required). Only trivial changes
  are exempt. Treat unresolved risk as non-trivial. Never commit working SOWs or specs.

### Plan Before Non-Trivial Work

Before starting or resuming, apply [planning](.agents/instructions/planning.md#development-principles) and the
[local SOW rules](.agents/instructions/sow.md#sow-system). Complete the required first checks.
Record the target and plan. Stop for explicit approval on user-owned forks. A fixed goal needs no extra approval.
The Pre-Implementation Gate MUST be ready before implementation or equivalent actions.

### Clean End State Over Less Churn

Deliver the [complete target](.agents/instructions/planning.md#clean-end-state-over-less-churn) with coupled cleanup.
Stop for explicit approval on any unplanned shortfall.

### Scope Discipline At Every Step

[Separate independent work](.agents/instructions/planning.md#scope-discipline-at-every-step). Recheck scope each step.

### SOW Lifecycle

Follow the [lifecycle](.agents/instructions/sow.md#sow-lifecycle).
Never delete a SOW unless the user asks. Handle [regressions](.agents/instructions/sow.md#regressions) as new work.
For stages use [umbrella and step SOWs](.agents/instructions/sow.md#umbrella-and-step-sows).

### Followup Discipline

[Resolve or track each remainder](.agents/instructions/sow.md#followup-discipline) before closing.

### Validation Gate

Verify changed behavior. Report gaps and [record evidence](.agents/instructions/sow.md#validation-gate).

### Artifact Maintenance Gate

[Check every artifact class](.agents/instructions/sow.md#artifact-maintenance-gate) at close.

### Enforcement

See [audit and CI checks](.agents/instructions/sow.md#enforcement) when changing instructions or tooling.

## Git And PR Workflow

[Git rules](.agents/instructions/sow.md#git-and-pr-workflow) apply to all changes. Use a branch per SOW off local
`master`. Never commit directly to `master`. Preserve unrelated work. Stage only owned changes. Commit validated changes
before independent review. Creating worktrees, deleting files, destructive restores, rewriting history and pushing
require explicit approval.

## Review

Follow [review rules](.agents/instructions/review.md#review) for reviews, fixes and readiness. Verify findings with
evidence. Independent review is REQUIRED when material uncertainty or consequential interactions remain.

## Sensitive Data In Durable Artifacts

CRITICAL: Never write raw sensitive data to durable artifacts.

Default to public handling even for local notes. Before recording evidence, apply
[redaction rules](.agents/instructions/artifacts.md#sensitive-data-in-durable-artifacts).

## Durable AI-Facing Artifact Formatting

Apply [requirement language](.agents/instructions/artifacts.md#requirement-language) and
[formatting rules](.agents/instructions/artifacts.md#durable-ai-facing-artifact-formatting).
Follow [spec ownership](.agents/instructions/artifacts.md#specs).

### Open-Source Reference Evidence

[Cite the upstream revision](.agents/instructions/artifacts.md#open-source-reference-evidence) in SOWs and skills.

## Knowledge Capture

For reusable discoveries, follow [capture rules](.agents/instructions/artifacts.md#knowledge-capture). On read-only
tasks, record sanitized local notes and report gaps. During implementation update affected guides.

## Project Skills

For skill changes apply [authoring and audience rules](.agents/instructions/skills.md#project-skills) and
`repo-skill-authoring`.

### Local-Only Working Directory

Keep private evidence in ignored `.local/`. Never commit `.env` or secrets. Before using skill scripts, check
[output paths and secret setup](.agents/instructions/skills.md#local-only-working-directory).

## Repository Rules

Use [repository rules](.agents/instructions/code.md#repository-rules) for C, validation commands and terminology.

### Collector Consistency

For collector changes, apply [source and generated artifact rules](.agents/instructions/code.md#collector-consistency).

### Go Test Style

Apply the [Go test conventions](.agents/instructions/code.md#go-test-style) when writing or reviewing tests.

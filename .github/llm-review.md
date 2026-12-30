# Notes for the LLM reviewer

The reviewer ([biwbass/llm-reviewer](https://github.com/biwbass/llm-reviewer))
reads this file from the base branch.

## How this repo works

- A single-replica Go controller that powers the GPU worker VM, and then
  its Proxmox host, on and off on demand. It runs on the Pis, never on the
  GPU node.
- Its state lives on the Node: the `power.homelab.internal/state` label and
  timestamp annotations, so a restart resumes where it left off.
- This repo builds the image. CI opens a bump PR in `biwbass/homelab-infra`
  (`apps/gpu-power`), where it's deployed; there are no manifests here.
- The design is in bootstrap-device ADR 0001 (the VM) and ADR 0003 (the
  host).

## The reviewer's own workflow

- `.github/workflows/llm-review.yml` calls a reusable workflow in
  `biwbass/llm-reviewer`, which isn't in this repo.
- It needs no `secrets:` block: the router key is in the
  runner's environment, and the review App's key comes from OpenBao at run
  time, for which the caller grants `id-token: write`.
- It already skips drafts and PRs from forks.
- `main` requires its "LLM review" check, which fails only on a change
  request; admins can override.

## What's worth a comment

- Anything that could send Proxmox `stop`, `reset` or `forceStop`: only
  `start` and `shutdown` are allowed, by design.
- A sleep that could start while GPU work is pending, or a drain that
  ignores a pod going Pending.
- State kept in memory that a restart would lose.
- An IP address, hostname of the Proxmox host, or a credential in code or
  logs: this repo is public.

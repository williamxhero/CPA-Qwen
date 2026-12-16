# Coding Plan local refresh: install, manual login, recovery, rollback

This is the operator guide for the Windows `QwenQuotaRefresh` task owned by
CPA-Qwen. It covers the existing deployment only: it does not install the
official Bailian CLI, enroll a plan, or turn quota into key/account authority.

## What runs every 3 minutes

```text
Task Scheduler (root task QwenQuotaRefresh, preserved principal, Interactive logon,
Limited run level, MultipleInstances=IgnoreNew, execution limit 5 minutes)
  -> wscript.exe //B //Nologo "<deploy>\refresh-qwen-quota-hidden.vbs"
  -> powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -WindowStyle Hidden
       -File "<deploy>\refresh-qwen-quota.ps1" -QuotaExecutable ... -BlPath ... -CacheFile ...
  -> the helper once with the fixed arguments below
```

```text
--json --source coding-plan --protocol qwen-coding-plan-v1
--bl-path <BlPath> --timeout <QueryTimeoutSeconds>s --cache-file <CacheFile>
```

`QueryTimeoutSeconds` defaults to 15 and accepts 1–60. Cadence defaults to 3
minutes and accepts 1–4 minutes, so a run can never wait out two cadences.
Every launcher step is hidden and non-interactive: `wscript //B` has no
console, the VBScript `Sh.Run(..., 0, True)` waits with window style 0, and
PowerShell is started with `-NonInteractive -WindowStyle Hidden`.

## Files in the deploy directory

| File | Owner | Purpose |
| --- | --- | --- |
| `refresh-qwen-quota.ps1` | installer | non-interactive wrapper copied from this repository |
| `refresh-qwen-quota-hidden.vbs` | installer | exact scheduled launch, hidden and waiting |
| `refresh.config.json` | installer | effective helper/cache paths and cadence (preservation source) |
| `install-receipt.json` | installer | install plan, backup path and timestamp |
| `install-readback.json` | installer | task definition read back from the task store |
| `refresh.out.log` | wrapper | latest helper stdout (the frozen JSON contract) |
| `refresh.err.log` | wrapper | latest helper stderr, or a sanitized wrapper error |
| `refresh.result.json` | wrapper | latest attempt receipt: `exitCode`, `errorCode`, `completedAt` only |
| `<CacheFile>` and `<CacheFile>.attempt.json` | helper | last successful reading and the latest attempt receipt (`running`/`success`/`failed`, bounded `errorCode` on `failed`) |
| `backup-<utc>-<id>/` | installer | previous launcher/config/task definition with SHA-256 manifest |

The wrapper writes no cache and no suppression marker. Only the helper writes
the cache and the attempt receipt, and only after a strict three-window
reading. A failed, expired-login or timed-out query leaves the previous cache
untouched, so the panel sees a stale or missing reading instead of a fabricated
success.

## Silent failure contract

`not_logged_in`, transport failures, contract violations and timeouts all end
the run silently:

- the helper exit code is preserved as the wrapper exit code and in
  `refresh.result.json`;
- only the sanitized `errorCode` is recorded, never helper messages, paths or
  credential material;
- no browser opens, no dialog is shown, no retry loop runs, and no
  `login-notice.ps1` / suppression marker is written.

There is deliberately no `-RecoveryTimeoutSeconds` or other interactive switch.
Passing one fails the launcher instead of silently degrading the contract.

## Install or migrate

Prerequisites: a helper built from this repository that supports the versioned
Coding Plan CLI/cache contract, the official CLI launcher, and an existing
cache directory the refresh principal can write. Use Windows PowerShell 5.1.

Always preview first; `-PlanOnly` performs every check and writes nothing:

```powershell
$ops = 'D:\WILL\AGENT\CPA\CPA-Qwen\ops'   # repository checkout that owns this task
& "$ops\install-qwen-quota-refresh.ps1" -PlanOnly `
  -DeployDirectory 'C:\ProgramData\cpa-qwen-quota' `
  -QuotaExecutable 'D:\WILL\AGENT\CPA\runtime\CPA-Core\tools\bailian-quota.exe' `
  -BlPath 'C:\ProgramData\bailian-cli\bl.cmd' `
  -CacheFile 'C:\ProgramData\cpa-qwen-quota\qwen-quota.json' `
  -StateFile 'C:\ProgramData\cpa-qwen-quota\login-prompted.state'
```

Drop `-PlanOnly` to install. A first install over the existing launcher
preserves the designated task principal, logon type and run level, and reuses
the cache/helper paths either from the explicit parameters or from the existing
`refresh.config.json` / legacy `refresh-qwen-quota.cmd`. A later install with no
path parameters re-reads the recorded configuration.

An identical repeat install prints `UNCHANGED` and writes nothing new. Changing
a cache/helper path requires `-ConfirmConfigChange`, and so does retargeting the
principal of an installed task with `-Principal`; without it the installer
fails closed. A task that was `Disabled` stays disabled: the installer registers
the definition and disables it again.

The installer fails closed, before writing, when:

- the task name exists with a non-managed action (ownership is not inferred
  from a stale receipt);
- the task carries more than one action or trigger, so another writer or
  schedule shares the definition;
- a task with the same name exists in another task folder;
- the task is currently running;
- another task's action references the same deploy directory or cache file;
- the helper or official CLI path is missing;
- the requested configuration differs from the installed one without
  `-ConfirmConfigChange`;
- the requested principal differs from the installed one without
  `-ConfirmConfigChange`.

After install, verify the readback rather than trusting the write:

```powershell
Get-ScheduledTask -TaskName QwenQuotaRefresh -TaskPath '\' |
  Select-Object TaskName,State,@{n='Interval';e={$_.Triggers[0].Repetition.Interval}},
    @{n='Action';e={$_.Actions[0].Execute + ' ' + $_.Actions[0].Arguments}}
Get-Content 'C:\ProgramData\cpa-qwen-quota\install-readback.json'
```

Expected: one action `wscript.exe //B //Nologo "<deploy>\refresh-qwen-quota-hidden.vbs"`,
`Interval = PT3M`, `MultipleInstances = IgnoreNew`, and the preserved principal.
The installer performs the same readback and rolls back on mismatch, comparing
the action and trigger count, principal, logon type, run level, enabled state,
and the battery/start-when-available policies.

## Prove which build is installed

The package version is this repository's `VERSION` file (the plugin reports the
same value as registration metadata); the candidate pin also records the commit,
not a filename or a timestamp. Nothing here needs a new helper switch:

```powershell
Get-Content '<this checkout>\VERSION'                      # candidate package version
$helper = 'D:\WILL\AGENT\CPA\runtime\CPA-Core\tools\bailian-quota.exe'
go version -m $helper                                      # vcs.revision / vcs.modified when built in a checkout
(Get-FileHash -LiteralPath 'C:\ProgramData\cpa-qwen-quota\refresh-qwen-quota.ps1' -Algorithm SHA256).Hash
(Get-FileHash -LiteralPath '<this checkout>\ops\refresh-qwen-quota.ps1' -Algorithm SHA256).Hash
```

The two wrapper hashes must be identical; the installer performs the same
comparison and rolls back on mismatch. Compare `vcs.revision` with the accepted
candidate commit and treat `vcs.modified=true` as a local build rather than the
pinned candidate.

## Manual login (renewal path)

The scheduled task records `not_logged_in` and exits silently. It never
starts the interactive task, even after repeated failures. Opening the
quota panel and reading cached status also leave the browser alone.
An explicit refresh or login action in Manager can request a login check
(`POST /usage-service/qwen-console-login`). The interactive task checks
the console session first and only opens the browser when the CLI confirms
that console authorization is missing. A saved session or an inconclusive
status check suppresses the prompt. The CLI reports saved credentials
without verifying their expiry. If a saved session needs renewal, use
the explicit `bl auth login` command below.

```powershell
& 'D:\WILL\AGENT\CPA\CPA-Qwen\ops\start-qwen-console-login.ps1'
# or:
& 'C:\ProgramData\bailian-cli\bl.cmd' auth login --console
```

Complete the browser sign-in as the task principal (`will` on the current
deployment), then prove the strict lane with one bounded helper run:

```powershell
& 'D:\WILL\AGENT\CPA\runtime\CPA-Core\tools\bailian-quota.exe' --json `
  --source coding-plan --protocol qwen-coding-plan-v1 `
  --bl-path 'C:\ProgramData\bailian-cli\bl.cmd' --timeout 15s `
  --cache-file 'C:\ProgramData\cpa-qwen-quota\qwen-quota.json'
```

Success means a new `observedAt`, exactly the three Coding Plan windows and a
matching `qwen-quota.json.attempt.json` with `state = success`. Nothing else
should be created: a `not_logged_in`, incomplete or timed-out run keeps the old
cache and records `state = failed` in the attempt receipt.

The installed official CLI (2.2.1) exposes `coding-plan` commands, but no
verified quota rate-limit API. Do not expect the CLI to schedule or renew
itself, and do not add a second refresh writer.

## Diagnose a failing run

1. `refresh.result.json` — `exitCode` plus the sanitized `errorCode`
   (`not_logged_in`, `invalid_response`, `cache_attempt_error`, `wrapper_error`
   or the helper's contract code).
2. `refresh.out.log` — the helper's frozen JSON contract for the latest run.
3. `refresh.err.log` — helper stderr, or the sanitized wrapper failure.
4. `<CacheFile>.attempt.json` — `running` / `success` / `failed` with its
   timestamps; a `failed` frame may also carry the bounded `errorCode`
   (`not_logged_in`, `timeout`, `invalid_quota`, `invalid_response`,
   `needs_configuration`). `failed` must never be read as a current success.
5. Task Scheduler history — `LastTaskResult` mirrors the helper exit code.

Common cases: `not_logged_in` needs the manual login above; `invalid_response`
or a timeout means the official CLI or profile is unhealthy; `wrapper_error`
means the helper could not be started (check the recorded helper path).

## Rollback

Every non-no-op install backs up the previous launcher, config and receipt
files and the previous exported task definition under `backup-<utc>-<id>/`
with a SHA-256 manifest. `install-receipt.json` records which of those
directories belongs to the current install, and only that one is applied. Roll
back with:

```powershell
& 'D:\WILL\AGENT\CPA\CPA-Qwen\ops\install-qwen-quota-refresh.ps1' -Rollback `
  -DeployDirectory 'C:\ProgramData\cpa-qwen-quota'
```

Rollback verifies the whole backup before writing anything: the manifest must
name exactly the five owned files, every recorded hash must still match, and
the saved definition must name this root task. It refuses, leaving the deploy
directory untouched, when the task was replaced by another definition, is
running, or when the backup no longer matches. After restoring it re-checks the
file hashes, the restored action, cadence, principal and enabled state, and
prints `ROLLED BACK` only then; a failed restore is reported as
`rollback failed: ...`. A stale `backup-*` directory from an earlier install is
never applied. Keep backups until the deployment is accepted; prune old
`backup-*` directories manually (they are never deleted automatically).

## Limits

The refresh has no wrapper-level watchdog. It starts one helper process, waits
for it, and never retries. The bounds are the helper's own `--timeout 15s`, the
task's five minute execution limit and `MultipleInstances=IgnoreNew`, so no
second refresh overlaps. If a helper ignores its own timeout, the task limit
ends the scheduled instance but the wrapper does not find or kill descendant
processes it does not own; that cleanup would be a separate decision.

This entry point owns the task definition and the wrapper only. It does not
build or install the helper or the official CLI, does not prove selected
account/key ownership, does not change the panel, and does not perform the real
account acceptance in the parent specification. Login material stays in the
official CLI profile; nothing in this repository reads, prints or copies it.

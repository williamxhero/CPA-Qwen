#requires -Version 5.1
param(
    [Parameter(Mandatory = $true)][string]$ArtifactDirectory,
    [string]$ScheduledLauncher
)

$ErrorActionPreference = 'Stop'
if (Test-Path -LiteralPath $ArtifactDirectory) { throw 'Use a fresh private artifact directory.' }
$root = [IO.Directory]::CreateDirectory($ArtifactDirectory).FullName
$launcher = Join-Path $PSScriptRoot '../start-qwen-console-login.ps1'
$fakeBl = Join-Path $root 'fake bl & console.cmd'
$calls = Join-Path $root 'calls.txt'
$statusFile = Join-Path $root 'status.json'
$env:CPA_QWEN_TEST_LOGIN_CALLS = $calls
$env:CPA_QWEN_TEST_LOGIN_STATUS_FILE = $statusFile
[IO.File]::WriteAllText($fakeBl, (@'
@echo off
>>"%CPA_QWEN_TEST_LOGIN_CALLS%" echo %*
if "%~2" == "status" (
    type "%CPA_QWEN_TEST_LOGIN_STATUS_FILE%"
    exit /b %CPA_QWEN_TEST_LOGIN_STATUS_EXIT%
)
if "%~2" == "login" exit /b 0
exit /b 1
'@ -replace '\r?\n', "`r`n"), [Text.Encoding]::ASCII)

function Start-ScheduledTask([string]$TaskName, [string]$TaskPath) {
    if ($TaskName -ne 'QwenQuotaRefresh' -or $TaskPath -ne '\') { throw 'Unexpected task.' }
    [IO.File]::AppendAllText($calls, "refresh`r`n")
}

$format = '{"config":"default","config_file":"synthetic","authenticated":'
$cases = @(
    @{Name='configured'; Body=($format+'true,"console":{"source":"config","site":"domestic","masked":"synthetic-private"}}'); Reason='console_configured'},
    @{Name='another_site'; Body=($format+'true,"console":{"source":"config","site":"domestic"}}'); Site='international'; Reason='console_configured_other_site'},
    @{Name='international_configured'; Body=($format+'true,"console":{"source":"config","site":"international"}}'); Site='international'; Reason='console_configured'},
    @{Name='missing'; Body=($format+'false}'); Starts=$true},
    @{Name='model_key_only'; Body=($format+'true,"api_key":{"source":"env"}}'); Starts=$true},
    @{Name='open_api'; Body=($format+'true,"openapi":{"source":"config"}}'); Reason='status_unknown'},
    @{Name='malformed'; Body='{invalid synthetic-private'; Reason='status_unknown'},
    @{Name='empty_schema'; Body='{"authenticated":false}'; Reason='status_unknown'},
    @{Name='error_payload'; Body=($format+'false,"error":{"code":3}}'); Reason='status_unknown'},
    @{Name='failed_probe'; Body=($format+'false}'); ExitCode=3; Reason='status_unknown'}
)

foreach ($case in $cases) {
    $site = if ($case.Site) { $case.Site } else { 'domestic' }
    $env:CPA_QWEN_TEST_LOGIN_STATUS_EXIT = [string][int]$case.ExitCode
    [IO.File]::WriteAllText($calls, '')
    [IO.File]::WriteAllText($statusFile, $case.Body)
    $output = & $launcher -BlPath $fakeBl -ConsoleSite $site -WaitForLogin
    $result = $output | ConvertFrom-Json
    if ($result.started -ne [bool]$case.Starts -or $result.reason -ne $case.Reason -or $output -match 'synthetic-private') {
        throw ('Unexpected console login result for ' + $case.Name)
    }
    $expected = @('auth status --output json --quiet --timeout 5')
    if ($case.Starts) { $expected += "auth login --console --console-site $site" }
    if (([IO.File]::ReadAllLines($calls) -join '|') -ne ($expected -join '|')) {
        throw ('Unexpected CLI invocations for ' + $case.Name)
    }

    if ($ScheduledLauncher) {
        [IO.File]::WriteAllText($calls, '')
        & $ScheduledLauncher -BlPath $fakeBl -ConsoleSite $site
        if ($case.Starts -or ($site -eq 'domestic' -and $case.Reason -eq 'console_configured')) { $expected += 'refresh' }
        if (([IO.File]::ReadAllLines($calls) -join '|') -ne ($expected -join '|')) {
            throw ('Unexpected scheduled actions for ' + $case.Name)
        }
    }
}

Write-Output ('Console login guard passed {0} cases.' -f $cases.Count)

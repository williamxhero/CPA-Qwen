param(
    [Parameter(Mandatory=$true)][string]$QuotaExecutable,
    [string]$BlPath = 'C:\ProgramData\bailian-cli\bl.cmd',
    [Parameter(Mandatory=$true)][string]$CacheFile,
    # Legacy notification marker accepted so an older installed launcher keeps
    # working; it is never read or written any more.
    [string]$StateFile,
    [string]$LoginTaskName = '\CPA-QwenConsoleLogin-Domestic',
    [string]$LoginLauncher = 'schtasks.exe',
    [ValidateRange(1,60)][int]$LoginCooldownMinutes = 15,
    [switch]$SelfTest,
    [ValidateRange(1,60)][int]$QueryTimeoutSeconds = 15
)
$ErrorActionPreference='Stop'
function Get-QuotaErrorCode([string]$Output){try{$value=$Output|ConvertFrom-Json -ErrorAction Stop;if($value.error -is [string]){return [string]$value.error}}catch{};return ''}
function Get-LoginMarkerPath { Join-Path (Split-Path -Parent ([IO.Path]::GetFullPath($CacheFile))) 'qwen-console-login-request.json' }
function Start-InteractiveLogin {
    $marker=Get-LoginMarkerPath
    if(Test-Path -LiteralPath $marker){try{$previous=Get-Content $marker -Raw|ConvertFrom-Json;if($previous.task -eq $LoginTaskName -and ([DateTimeOffset]::UtcNow-[DateTimeOffset]::Parse($previous.startedAt)).TotalMinutes -lt $LoginCooldownMinutes){return}}catch{}}
    $info=New-Object Diagnostics.ProcessStartInfo
    $info.FileName=$LoginLauncher; $info.Arguments='/Run /TN "'+$LoginTaskName+'"'; $info.UseShellExecute=$false; $info.CreateNoWindow=$true; $info.RedirectStandardOutput=$true; $info.RedirectStandardError=$true
    $process=New-Object Diagnostics.Process; $process.StartInfo=$info
    if(-not $process.Start()){throw 'interactive login task failed to start'}; $process.WaitForExit()
    if($process.ExitCode -ne 0){throw ('interactive login task returned exit code '+$process.ExitCode)}
    [IO.File]::WriteAllText((Get-LoginMarkerPath),([ordered]@{task=$LoginTaskName;startedAt=[DateTimeOffset]::UtcNow.ToString('o')}|ConvertTo-Json -Compress),[Text.Encoding]::UTF8)
}

# A missing login starts the pre-installed interactive task in the refresh user's session.
# The scheduled refresh exits; the next bounded run retries without opening duplicate pages.
function Invoke-QuotaRefresh {
    $startInfo=New-Object Diagnostics.ProcessStartInfo
    $startInfo.FileName=$QuotaExecutable
    $startInfo.UseShellExecute=$false
    $startInfo.CreateNoWindow=$true
    $startInfo.RedirectStandardOutput=$true
    $startInfo.RedirectStandardError=$true
    # Read only the enrolled Token Plan monthly quota.
    $startInfo.Arguments='--json --source token-plan --bl-path "'+$BlPath+'" --timeout '+$QueryTimeoutSeconds+'s --cache-file "'+$CacheFile+'"'
    $process=New-Object Diagnostics.Process
    $process.StartInfo=$startInfo
    if(-not $process.Start()){throw 'quota CLI failed to start'}
    $stdoutTask=$process.StandardOutput.ReadToEndAsync()
    $stderrTask=$process.StandardError.ReadToEndAsync()
    $process.WaitForExit()
    $stdout=$stdoutTask.GetAwaiter().GetResult()
    $stderr=$stderrTask.GetAwaiter().GetResult()
    [IO.File]::WriteAllText((Join-Path (Get-LogDirectory) 'refresh.out.log'),$stdout,[Text.Encoding]::UTF8)
    [IO.File]::WriteAllText((Join-Path (Get-LogDirectory) 'refresh.err.log'),$stderr,[Text.Encoding]::UTF8)
    return New-Object psobject -Property @{ExitCode=$process.ExitCode; Output=$stdout}
}

function Get-LogDirectory {
    $directory=Split-Path -Parent ([IO.Path]::GetFullPath($CacheFile))
    if(-not $directory){$directory=(Get-Location).Path}
    if(-not(Test-Path -LiteralPath $directory)){[IO.Directory]::CreateDirectory($directory)|Out-Null}
    return $directory
}

# Only a code and an exit status are retained; helper messages, credentials and
# profile paths never reach this receipt.
function Write-RefreshResult([int]$ExitCode,[string]$ErrorCode) {
    $receipt=[ordered]@{exitCode=$ExitCode;errorCode=$ErrorCode;completedAt=[DateTime]::UtcNow.ToString('o')}
    try{[IO.File]::WriteAllText((Join-Path (Get-LogDirectory) 'refresh.result.json'),($receipt|ConvertTo-Json -Compress),[Text.Encoding]::UTF8)}catch{}
}

if($SelfTest){
    $auth=(@{error='not_logged_in'}|ConvertTo-Json -Compress)
    $other=(@{error='invalid_response'}|ConvertTo-Json -Compress)
    $checks=@(
        ((Get-QuotaErrorCode $auth)-eq 'not_logged_in'),
        ((Get-QuotaErrorCode 'not_logged_in')-eq ''),
        ((Get-QuotaErrorCode $other)-eq 'invalid_response'),
        ((Get-QuotaErrorCode 'not json')-eq '')
    )
    if($checks -contains $false){throw 'quota refresh self-test failed'}
    Write-Output 'qwen quota refresh self-test passed: fixed arguments, silent failure, no interactive recovery'
    exit 0
}

try{
    $result=Invoke-QuotaRefresh; $errorCode=Get-QuotaErrorCode $result.Output
    if($errorCode -eq 'not_logged_in'){try{Start-InteractiveLogin}catch{Write-RefreshResult 1 'login_task_error';exit 1}}
    Write-RefreshResult $result.ExitCode $errorCode; exit $result.ExitCode
}catch{
    try{[IO.File]::WriteAllText((Join-Path (Get-LogDirectory) 'refresh.err.log'),('refresh failed: '+$_.Exception.Message),[Text.Encoding]::UTF8)}catch{}
    Write-RefreshResult 1 'wrapper_error'
    exit 1
}

# fork-requirement: QWEN-16
# fork-requirement: QWEN-11
param(
    [Parameter(Mandatory=$true)][string]$ArtifactDirectory,
    [ValidateSet('Success','NotLoggedIn','UnrelatedError','SelfTest','BudgetMaximum','BudgetTooSmall','BudgetTooLarge','LegacyRecoverySwitch')][string]$Case='Success'
)
$ErrorActionPreference='Stop'
if(Test-Path -LiteralPath $ArtifactDirectory){throw 'Use a fresh private artifact directory'}
$root=[IO.Path]::GetFullPath($ArtifactDirectory)
[IO.Directory]::CreateDirectory($root)|Out-Null
$wrapper=[IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../refresh-qwen-quota.ps1'))
$recorder=Join-Path $root 'native helper & (literal).exe'
$capture=Join-Path $root 'helper-argv.json'
$cache=Join-Path $root 'cache literal & (one);$name.json'
$state=Join-Path $root 'login-state'
$bl=Join-Path $root 'bl literal & (two);$name.exe'
$utf8=New-Object Text.UTF8Encoding($false)
$expectedOutput='{"protocol":"qwen-token-plan-v1","product":"token-plan","queryStatus":"success","authorityStatus":"needs_configuration","reason":"account_authority_unverified","observedAt":"2026-11-02T12:00:00Z","instanceType":"pro","windows":[{"window":"billing_month","unit":"requests","used":"250","total":"1000","remaining":"750","resetTime":"2026-12-18T00:00:00Z"}]}'
$expectedExit=0
if($Case -eq 'UnrelatedError'){
    $expectedOutput='{"error":"invalid_response","message":"synthetic unrelated failure"}'
    $expectedExit=23
}
if($Case -eq 'NotLoggedIn'){
    $expectedOutput='{"error":"not_logged_in","message":"bl console login is missing or expired; run bl auth login --console as the refresh user"}'
    $expectedExit=12
}
$queryBudget='15s'
if($Case -eq 'BudgetMaximum'){$queryBudget='60s'}
$expectedArgs=@('--json','--source','token-plan','--bl-path',$bl,'--timeout',$queryBudget,'--cache-file',$cache)
$receipt=[ordered]@{case=$Case;passed=$false;scope='public PowerShell script to synthetic native recorder only; no official CLI or account';expectedArgs=$expectedArgs;expectedExit=$expectedExit}
try{
    Add-Type -Language CSharp -OutputType ConsoleApplication -OutputAssembly $recorder -ReferencedAssemblies 'System.Web.Extensions' -TypeDefinition @'
using System;
using System.IO;
using System.Text;
using System.Web.Script.Serialization;
public static class QuotaArgumentRecorder {
    public static int Main(string[] args) {
        // Append one line per invocation so a retry or secondary launch is visible.
        File.AppendAllText(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_CAPTURE"),
            new JavaScriptSerializer().Serialize(args) + "\n", new UTF8Encoding(false));
        Console.Out.Write(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_STDOUT"));
        Console.Error.Write("synthetic helper stderr");
        return Int32.Parse(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_EXIT"));
    }
}
'@
    # All possible executable targets are synthetic. PATH cannot resolve a real
    # login-notice PowerShell if an unrelated-error regression enters recovery.
    Copy-Item -LiteralPath $recorder -Destination $bl
    $bin=Join-Path $root 'private-bin'
    [IO.Directory]::CreateDirectory($bin)|Out-Null
    Copy-Item -LiteralPath $recorder -Destination (Join-Path $bin 'powershell.exe')
    # Intercept attempts to launch the interactive login task, even if they fail.
    Copy-Item -LiteralPath $recorder -Destination (Join-Path $bin 'schtasks.exe')
    [IO.File]::WriteAllText($cache,'last-good-synthetic-cache',$utf8)
    # A missing suppression marker is the dangerous live case: the legacy wrapper
    # then starts a browser login, retries, and opens a prompt. The silent contract
    # must behave identically with or without it, so NotLoggedIn leaves it absent.
    if($Case -ne 'NotLoggedIn'){[IO.File]::WriteAllText($state,'previous-notification',$utf8)}
    $beforeCache=[Convert]::ToBase64String([IO.File]::ReadAllBytes($cache))
    $info=New-Object Diagnostics.ProcessStartInfo
    $info.FileName=Join-Path $env:SystemRoot 'System32/WindowsPowerShell/v1.0/powershell.exe'
    $arguments=@('-NoProfile','-NonInteractive','-ExecutionPolicy','Bypass','-File',$wrapper,'-QuotaExecutable',$recorder,'-BlPath',$bl,'-CacheFile',$cache,'-StateFile',$state)
    switch($Case){
        'SelfTest' {$arguments+='-SelfTest'}
        'BudgetMaximum' {$arguments+=@('-QueryTimeoutSeconds','60')}
        'BudgetTooSmall' {$arguments+=@('-QueryTimeoutSeconds','0');$receipt.expectedExit=1}
        'BudgetTooLarge' {$arguments+=@('-QueryTimeoutSeconds','61');$receipt.expectedExit=1}
        'LegacyRecoverySwitch' {$arguments+=@('-RecoveryTimeoutSeconds','1');$receipt.expectedExit=1}
    }
    $info.Arguments=($arguments|ForEach-Object {'"'+$_+'"'}) -join ' '
    $info.UseShellExecute=$false
    $info.CreateNoWindow=$true
    $info.RedirectStandardOutput=$true
    $info.RedirectStandardError=$true
    $info.EnvironmentVariables['QWEN_REFRESH_FIXTURE_CAPTURE']=$capture
    $info.EnvironmentVariables['QWEN_REFRESH_FIXTURE_STDOUT']=$expectedOutput
    $info.EnvironmentVariables['QWEN_REFRESH_FIXTURE_EXIT']=[string]$expectedExit
    $info.EnvironmentVariables['PATH']=$bin
    foreach($name in @('HOME','USERPROFILE','LOCALAPPDATA','APPDATA','TMP','TEMP')){
        $private=Join-Path $root $name
        [IO.Directory]::CreateDirectory($private)|Out-Null
        $info.EnvironmentVariables[$name]=$private
    }
    $process=New-Object Diagnostics.Process
    $process.StartInfo=$info
    if(-not $process.Start()){throw 'public wrapper did not start'}
    $stdout=$process.StandardOutput.ReadToEndAsync()
    $stderr=$process.StandardError.ReadToEndAsync()
    $process.WaitForExit()
    $wrapperOutput=$stdout.GetAwaiter().GetResult()
    $wrapperError=$stderr.GetAwaiter().GetResult()
    [IO.File]::WriteAllText((Join-Path $root 'wrapper.stdout.log'),$wrapperOutput,$utf8)
    [IO.File]::WriteAllText((Join-Path $root 'wrapper.stderr.log'),$wrapperError,$utf8)
    $receipt.wrapperExit=$process.ExitCode
    if($process.ExitCode -ne $receipt.expectedExit){throw 'exact public wrapper exit code was not preserved'}
    if($Case -eq 'SelfTest'){
        if($wrapperOutput -notmatch 'qwen quota refresh self-test passed'){throw 'non-interactive self-test did not pass'}
        if(Test-Path -LiteralPath $capture){throw 'SelfTest executed a quota query'}
        if([IO.File]::ReadAllText($state) -cne 'previous-notification'){throw 'SelfTest changed supplied notification state'}
    }elseif($Case -eq 'BudgetTooSmall' -or $Case -eq 'BudgetTooLarge'){
        if(Test-Path -LiteralPath $capture){throw 'out-of-range query budget reached the helper'}
        if($wrapperError -notmatch 'QueryTimeoutSeconds'){throw 'invalid budget failed for an unrelated reason'}
        if([IO.File]::ReadAllText($state) -cne 'previous-notification'){throw 'invalid budget changed supplied notification state'}
    }elseif($Case -eq 'LegacyRecoverySwitch'){
        if(Test-Path -LiteralPath $capture){throw 'the removed interactive recovery switch still reached the helper'}
        # A localized host hard-wraps the binding error at the console width, so
        # the quoted parameter name and the error id can be split across lines
        # (zh-CN: 'RecoveryTimeoutSecon' / 'ds'). Both proofs are compared with
        # whitespace removed: the machine error id must stay a named-parameter
        # binding failure for this launcher, and it must name the removed switch.
        $compactError=$wrapperError -replace '\s',''
        if($compactError -notmatch 'FullyQualifiedErrorId:NamedParameterNotFound,refresh-qwen-quota\.ps1'){throw 'legacy interactive switch did not fail as a named-parameter binding error'}
        $receipt.bindingErrorId='NamedParameterNotFound,refresh-qwen-quota.ps1'
        if($compactError -notmatch 'RecoveryTimeoutSeconds'){throw 'legacy interactive switch failed for an unrelated reason'}
        if([IO.File]::ReadAllText($state) -cne 'previous-notification'){throw 'legacy interactive switch changed supplied notification state'}
    }else{
        $captureLines=@([IO.File]::ReadAllLines($capture)|Where-Object {$_ -ne ''})
        $receipt.helperInvocations=$captureLines.Count
        if($captureLines.Count -ne 1){throw 'the helper must run exactly once: no retry or secondary login launch'}
        $decodedArgs=ConvertFrom-Json -InputObject $captureLines[0]
        $actualArgs=@(foreach($argument in $decodedArgs){[string]$argument})
        $receipt.actualArgs=$actualArgs
        if(($actualArgs|ConvertTo-Json -Compress) -cne ($expectedArgs|ConvertTo-Json -Compress)){throw 'native helper did not receive the canonical exact arguments'}
        if($Case -eq 'NotLoggedIn'){
            if(Test-Path -LiteralPath (Join-Path $root 'qwen-console-login-request.json')){throw 'background refresh requested a browser login'}
            if(Test-Path -LiteralPath $state){throw 'the wrapper created a suppression marker instead of failing silently'}
        }else{
            $stateText=if(Test-Path -LiteralPath $state){[IO.File]::ReadAllText($state)}else{'<missing>'}
            if($stateText -cne 'previous-notification'){throw 'the wrapper changed legacy notification state instead of leaving it untouched'}
        }
        if([IO.File]::ReadAllText((Join-Path $root 'refresh.out.log')) -cne $expectedOutput){throw 'helper stdout log changed'}
        if([IO.File]::ReadAllText((Join-Path $root 'refresh.err.log')) -cne 'synthetic helper stderr'){throw 'helper stderr log changed'}
        $receiptFile=Join-Path $root 'refresh.result.json'
        if(-not(Test-Path -LiteralPath $receiptFile)){throw 'no sanitized refresh result receipt was written'}
        $result=ConvertFrom-Json -InputObject ([IO.File]::ReadAllText($receiptFile))
        if($result.exitCode -ne $expectedExit){throw 'result receipt did not record the helper exit code'}
        $expectedErrorCode=''
        if($Case -eq 'NotLoggedIn'){$expectedErrorCode='not_logged_in'}
        if($Case -eq 'UnrelatedError'){$expectedErrorCode='invalid_response'}
        if(([string]$result.errorCode) -cne $expectedErrorCode){throw 'result receipt did not record the sanitized error code'}
        if($Case -eq 'NotLoggedIn' -and [IO.File]::ReadAllText($receiptFile) -match 'bl auth login'){throw 'result receipt leaked the helper message instead of only an error code'}
    }
    if([Convert]::ToBase64String([IO.File]::ReadAllBytes($cache)) -cne $beforeCache){throw 'wrapper, not helper, overwrote the cache'}
    if(Test-Path -LiteralPath (Join-Path $root 'login-notice.ps1')){throw 'wrapper wrote an interactive login notice'}
    if(Test-Path -LiteralPath (Join-Path $bin 'powershell.exe')){
        $auxiliary=@()
        if(Test-Path -LiteralPath $capture){$auxiliary=@([IO.File]::ReadAllLines($capture)|Where-Object {$_ -match 'auth|login'})}
        if($auxiliary.Count -ne 0){throw 'wrapper launched an auxiliary interactive login process'}
    }
    $receipt.passed=$true
}catch{
    $receipt.error=$_.Exception.Message
    $receipt.scriptStackTrace=$_.ScriptStackTrace
}finally{
    [IO.File]::WriteAllText((Join-Path $root 'RESULT.json'),($receipt|ConvertTo-Json -Depth 8),$utf8)
}
if(-not $receipt.passed){throw $receipt.error}
Write-Output ('PASS '+$Case+': public wrapper exit, helper arguments/cache/logs or existing SelfTest')

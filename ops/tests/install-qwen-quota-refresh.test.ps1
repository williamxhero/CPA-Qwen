param(
    [Parameter(Mandatory=$true)][string]$ArtifactDirectory,
    [ValidateSet('PlanOnly','Install','Reinstall','ForeignTask','ActiveTask','ConflictingWriter','MissingHelper','ConfigChange','Rollback','LaunchChain')][string]$Case='Install'
)
$ErrorActionPreference='Stop'
if(Test-Path -LiteralPath $ArtifactDirectory){throw 'Use a fresh private artifact directory'}
$root=[IO.Path]::GetFullPath($ArtifactDirectory)
[IO.Directory]::CreateDirectory($root)|Out-Null
$ops=[IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..'))
$installer=Join-Path $ops 'install-qwen-quota-refresh.ps1'
$wrapperSource=Join-Path $ops 'refresh-qwen-quota.ps1'
$deploy=Join-Path $root 'deploy'
$store=Join-Path $root 'fake-task-store.json'
$adapter=Join-Path $root 'fake-task-adapter.ps1'
$capture=Join-Path $root 'helper-argv.json'
$cacheFile=Join-Path $deploy 'qwen-quota.json'
$helper=Join-Path $root 'synthetic helper & (literal).exe'
$utf8=New-Object Text.UTF8Encoding($false)
$receipt=[ordered]@{case=$Case;passed=$false;scope='installer plan/write/readback/rollback against an isolated file-backed task store and a synthetic native helper; no live task, official CLI or account'}
function Assert-That($Condition,[string]$Message){if(-not $Condition){throw $Message}}
function Assert-Match([string]$Text,[string]$Pattern,[string]$Message){if($Text -notmatch $Pattern){throw ($Message+'; output: '+$Text)}}

function New-ManagedRecord([int]$IntervalMinutes=10,[string]$State='Ready'){
    return [ordered]@{
        TaskName='QwenQuotaRefresh';TaskPath='\';Execute=(Join-Path $env:SystemRoot 'System32\wscript.exe')
        Arguments='//B //Nologo "'+(Join-Path $deploy 'refresh-qwen-quota-hidden.vbs')+'"';State=$State
        PrincipalUserId='will';LogonType='Interactive';RunLevel='Limited';Interval=('PT'+$IntervalMinutes+'M')
        MultipleInstances='IgnoreNew';ExecutionTimeLimit='PT72H';StartWhenAvailable=$false
        DisallowStartIfOnBatteries=$true;StopIfGoingOnBatteries=$true;Xml=''
    }
}
function Set-StoreRecords($Records){
    $list=@($Records)
    $text=if($list.Count -eq 0){'[]'}else{ConvertTo-Json -InputObject $list -Depth 8}
    [IO.File]::WriteAllText($store,$text,$utf8)
}
function Get-StoreRecords {
    if(-not(Test-Path -LiteralPath $store)){return @()}
    $text=[IO.File]::ReadAllText($store)
    if(-not $text){return @()}
    # Windows PowerShell 5.1 returns a JSON array as one nested object; unroll it.
    return @(ConvertFrom-Json -InputObject $text | ForEach-Object {$_})
}
function Set-SeededRecords($Records){
    $list=@($Records)
    foreach($record in $list){$record.Xml=(ConvertTo-Json -InputObject $record -Depth 5)}
    Set-StoreRecords $list
}
function Invoke-Process([string]$File,[string[]]$ArgumentList,[hashtable]$Environment,[int]$TimeoutSeconds=180){
    $info=New-Object Diagnostics.ProcessStartInfo
    $info.FileName=$File
    $info.UseShellExecute=$false
    $info.CreateNoWindow=$true
    $info.RedirectStandardOutput=$true
    $info.RedirectStandardError=$true
    $info.Arguments=($ArgumentList|ForEach-Object {'"'+$_+'"'}) -join ' '
    foreach($name in @('HOME','USERPROFILE','LOCALAPPDATA','APPDATA','TMP','TEMP')){
        $private=Join-Path $root ('env-'+$name)
        [IO.Directory]::CreateDirectory($private)|Out-Null
        $info.EnvironmentVariables[$name]=$private
    }
    $info.EnvironmentVariables['PSModuleAnalysisCachePath']=Join-Path $root 'env-PSModuleAnalysisCachePath\cache.bin'
    if($Environment){foreach($key in @($Environment.Keys)){$info.EnvironmentVariables[$key]=[string]$Environment[$key]}}
    $process=New-Object Diagnostics.Process
    $process.StartInfo=$info
    if(-not $process.Start()){throw 'process did not start'}
    $stdout=$process.StandardOutput.ReadToEndAsync()
    $stderr=$process.StandardError.ReadToEndAsync()
    if(-not $process.WaitForExit($TimeoutSeconds*1000)){$process.Kill();throw ('process timed out: '+$File)}
    return [pscustomobject]@{ExitCode=$process.ExitCode;Stdout=$stdout.GetAwaiter().GetResult();Stderr=$stderr.GetAwaiter().GetResult()}
}
$powerShell=(Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')
function Invoke-Install([string[]]$Extra,[hashtable]$Environment){
    $arguments=@('-NoProfile','-NonInteractive','-ExecutionPolicy','Bypass','-File',$installer,'-DeployDirectory',$deploy,'-TaskAdapterPath',$adapter)
    if($Extra){$arguments+=$Extra}
    $environment=@{QWEN_INSTALL_FAKE_STORE=$store}
    if($Environment){foreach($key in @($Environment.Keys)){$environment[$key]=$Environment[$key]}}
    return (Invoke-Process $powerShell $arguments $environment)
}
function Get-TaskRecord([string]$Name){
    return (@(Get-StoreRecords) | Where-Object {$_.TaskName -eq $Name} | Select-Object -First 1)
}
try{
    Add-Type -Language CSharp -OutputType ConsoleApplication -OutputAssembly $helper -ReferencedAssemblies 'System.Web.Extensions' -TypeDefinition @'
using System;
using System.IO;
using System.Text;
using System.Web.Script.Serialization;
public static class QuotaArgumentRecorder {
    public static int Main(string[] args) {
        File.AppendAllText(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_CAPTURE"),
            new JavaScriptSerializer().Serialize(args) + "\n", new UTF8Encoding(false));
        Console.Out.Write(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_STDOUT"));
        Console.Error.Write("synthetic helper stderr");
        return Int32.Parse(Environment.GetEnvironmentVariable("QWEN_REFRESH_FIXTURE_EXIT"));
    }
}
'@
    # The isolated task store is a file-backed adapter behind the same seam as
    # the Windows Task Scheduler implementation. No live task is touched.
    [IO.File]::WriteAllText($adapter,@'
function Get-FakeStorePath { return $env:QWEN_INSTALL_FAKE_STORE }
function Read-FakeRecords {
    $path=Get-FakeStorePath
    if(-not(Test-Path -LiteralPath $path)){return @()}
    $text=[IO.File]::ReadAllText($path)
    if(-not $text){return @()}
    return @(ConvertFrom-Json -InputObject $text|ForEach-Object {$_})
}
function Write-FakeRecords($records){
    $list=@($records)
    $text=if($list.Count -eq 0){'[]'}else{ConvertTo-Json -InputObject $list -Depth 8}
    [IO.File]::WriteAllText((Get-FakeStorePath),$text,(New-Object Text.UTF8Encoding($false)))
}
function Get-QwenTaskRecord([string]$Name){ return (@(Read-FakeRecords)|Where-Object {$_.TaskName -eq $Name}|Select-Object -First 1) }
function Get-QwenTaskRecords { return @(Read-FakeRecords) }
function Save-QwenTaskRecord($Record){
    $records=@(Read-FakeRecords)
    if($Record.Restore){
        if(-not([string]$Record.Xml)){throw 'fake restore has no definition'}
        $previous=($Record.Xml|ConvertFrom-Json)
        $records=@(@($records|Where-Object {$_.TaskName -ne $Record.TaskName})+$previous)
    } else {
        $entry=[ordered]@{
            TaskName=$Record.TaskName;TaskPath='\';Execute=$Record.Execute;Arguments=$Record.Arguments;State='Ready'
            PrincipalUserId=$Record.PrincipalUserId;LogonType=$Record.LogonType;RunLevel=$Record.RunLevel
            Interval=('PT'+$Record.IntervalMinutes+'M');MultipleInstances='IgnoreNew';ExecutionTimeLimit='PT5M'
            StartWhenAvailable=[bool]$Record.StartWhenAvailable;DisallowStartIfOnBatteries=[bool]$Record.DisallowStartIfOnBatteries
            StopIfGoingOnBatteries=[bool]$Record.StopIfGoingOnBatteries
        }
        $entry.Xml=(ConvertTo-Json -InputObject $entry -Depth 5)
        $records=@(@($records|Where-Object {$_.TaskName -ne $Record.TaskName})+$entry)
    }
    Write-FakeRecords $records
}
function Remove-QwenTaskRecord([string]$Name){ Write-FakeRecords (@(Read-FakeRecords)|Where-Object {$_.TaskName -ne $Name}) }
'@,$utf8)

    switch($Case){
        'PlanOnly' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $result=Invoke-Install @('-PlanOnly','-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -eq 0) ('plan exit '+$result.ExitCode+': '+$result.Stderr)
            $plan=$result.Stdout|ConvertFrom-Json
            Assert-That ($plan.cadenceMinutes -eq 3) 'plan did not propose the 3 minute cadence'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Interval -eq 'PT10M') 'plan changed the task cadence'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh-qwen-quota.ps1'))) 'plan wrote the wrapper'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh.config.json'))) 'plan wrote the config'
            $receipt.planCadence=$plan.cadenceMinutes
        }
        'Install' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -eq 0) ('install exit '+$result.ExitCode+': '+$result.Stderr)
            $records=@(Get-StoreRecords)
            Assert-That ($records.Count -eq 1) ('install produced '+$records.Count+' task records')
            $task=$records[0]
            Assert-Match ([string]$task.Execute) '\\System32\\wscript\.exe$' 'task launcher is not the System32 wscript.exe'
            Assert-That ([string]$task.Arguments -ceq ('//B //Nologo "'+(Join-Path $deploy 'refresh-qwen-quota-hidden.vbs')+'"')) 'task arguments are not the exact stable managed launch'
            Assert-That ($task.Interval -ceq 'PT3M') ('task cadence is '+$task.Interval)
            Assert-That ($task.MultipleInstances -ceq 'IgnoreNew') 'task allows overlapping instances'
            Assert-That ($task.PrincipalUserId -ceq 'will') 'task did not preserve the designated principal'
            Assert-That ($task.LogonType -ceq 'Interactive') 'task logon type changed'
            Assert-That ($task.RunLevel -ceq 'Limited') 'task run level changed'
            Assert-That ($task.TaskPath -eq '\') 'task was installed outside the root folder'
            foreach($name in @('refresh-qwen-quota.ps1','refresh-qwen-quota-hidden.vbs','refresh.config.json','install-receipt.json','install-readback.json')){
                Assert-That (Test-Path -LiteralPath (Join-Path $deploy $name)) ('missing installed artifact: '+$name)
            }
            $launcher=[IO.File]::ReadAllText((Join-Path $deploy 'refresh-qwen-quota-hidden.vbs'))
            Assert-Match $launcher '-NonInteractive' 'launcher runs an interactive PowerShell'
            Assert-Match $launcher '-WindowStyle Hidden' 'launcher can show a console'
            Assert-Match $launcher ', 0, True\)' 'launcher does not wait hidden (window style 0)'
            Assert-That ($launcher -notmatch 'auth login|RecoveryTimeout|MessageBox|login-notice|Start-Process') 'launcher carries interactive recovery'
            $installedWrapper=[IO.File]::ReadAllText((Join-Path $deploy 'refresh-qwen-quota.ps1'))
            Assert-That ($installedWrapper -notmatch 'Start-Process|MessageBox|auth login|RecoveryTimeout|login-notice') 'installed wrapper carries interactive recovery'
            Assert-That ($installedWrapper -ceq [IO.File]::ReadAllText($wrapperSource)) 'installed wrapper differs from the repository source'
            $config=Get-Content -LiteralPath (Join-Path $deploy 'refresh.config.json') -Raw|ConvertFrom-Json
            Assert-That ($config.cacheFile -ceq $cacheFile) 'config did not record the supplied cache path'
            Assert-That ($config.intervalMinutes -eq 3) 'config did not record the 3 minute cadence'
            $backups=@(Get-ChildItem -LiteralPath $deploy -Directory -Filter 'backup-*')
            Assert-That ($backups.Count -eq 1) 'install did not create exactly one backup'
            Assert-That (Test-Path -LiteralPath (Join-Path $backups[0].FullName 'manifest.json')) 'backup has no manifest'
            Assert-That (Test-Path -LiteralPath (Join-Path $backups[0].FullName 'before-task.json')) 'backup has no task snapshot'
            $readback=Get-Content -LiteralPath (Join-Path $deploy 'install-readback.json') -Raw|ConvertFrom-Json
            Assert-That ($readback.Arguments -ceq [string]$task.Arguments) 'readback arguments differ from the installed task'
            Assert-That ($readback.Interval -ceq 'PT3M') 'readback cadence differs from the installed task'
        }
        'Reinstall' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $first=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($first.ExitCode -eq 0) ('first install failed: '+$first.Stderr)
            $second=Invoke-Install @()
            Assert-That ($second.ExitCode -eq 0) ('repeat install without parameters did not preserve the configuration: '+$second.Stderr)
            Assert-Match $second.Stdout 'UNCHANGED' 'an identical repeat install was not a no-op'
            $records=@(Get-StoreRecords)
            Assert-That ($records.Count -eq 1) 'repeat install created a second task record'
            Assert-That ($records[0].Interval -ceq 'PT3M') 'repeat install changed the cadence'
            Assert-That ($records[0].PrincipalUserId -ceq 'will') 'repeat install changed the principal'
            $config=Get-Content -LiteralPath (Join-Path $deploy 'refresh.config.json') -Raw|ConvertFrom-Json
            Assert-That ($config.cacheFile -ceq $cacheFile) 'repeat install changed the cache path'
            Assert-That (@(Get-ChildItem -LiteralPath $deploy -Directory -Filter 'backup-*').Count -eq 1) 'an identical repeat install wrote another backup'
            $receipt.taskCount=$records.Count
        }
        'ForeignTask' {
            $foreign=New-ManagedRecord 10
            $foreign.Execute=(Join-Path $env:SystemRoot 'System32\cmd.exe')
            $foreign.Arguments='/c "C:\other\refresh-qwen-quota.cmd"'
            Set-SeededRecords @($foreign)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer overwrote an unexpected task definition'
            Assert-Match $result.Stderr 'unexpected task definition' 'foreign task failed for an unrelated reason'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Execute -match 'cmd\.exe$') 'foreign task definition was modified'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh.config.json'))) 'foreign task case wrote installed files'
        }
        'ActiveTask' {
            Set-SeededRecords @(New-ManagedRecord 10 'Running')
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer replaced a running task'
            Assert-Match $result.Stderr 'currently running' 'active task failed for an unrelated reason'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Interval -eq 'PT10M') 'active task cadence was changed'
        }
        'ConflictingWriter' {
            $conflict=New-ManagedRecord 10
            $conflict.TaskName='QwenQuotaRefreshLegacy'
            $conflict.Execute=(Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')
            $conflict.Arguments='-File "C:\other\refresh.ps1" -CacheFile "'+$cacheFile+'"'
            Set-SeededRecords @((New-ManagedRecord 10),$conflict)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer added a duplicate writer'
            Assert-Match $result.Stderr 'another task already owns' 'duplicate writer failed for an unrelated reason'
            Assert-That (@(Get-StoreRecords).Count -eq 2) 'installer changed the task store while failing closed'
        }
        'MissingHelper' {
            Set-StoreRecords @()
            $result=Invoke-Install @('-QuotaExecutable',(Join-Path $root 'missing-helper.exe'),'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer accepted a missing helper path'
            Assert-Match $result.Stderr 'quota helper not found' 'missing helper failed for an unrelated reason'
            Assert-That (@(Get-StoreRecords).Count -eq 0) 'missing helper case wrote a task'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh-qwen-quota.ps1'))) 'missing helper case wrote the wrapper'
        }
        'ConfigChange' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $first=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($first.ExitCode -eq 0) ('first install failed: '+$first.Stderr)
            $otherCache=Join-Path $deploy 'other-cache.json'
            $rejected=Invoke-Install @('-CacheFile',$otherCache)
            Assert-That ($rejected.ExitCode -ne 0) 'installer accepted an unconfirmed cache change'
            Assert-Match $rejected.Stderr 'would change' 'unconfirmed cache change failed for an unrelated reason'
            $config=Get-Content -LiteralPath (Join-Path $deploy 'refresh.config.json') -Raw|ConvertFrom-Json
            Assert-That ($config.cacheFile -ceq $cacheFile) 'rejected cache change still rewrote the config'
            $accepted=Invoke-Install @('-CacheFile',$otherCache,'-ConfirmConfigChange')
            Assert-That ($accepted.ExitCode -eq 0) ('confirmed cache change failed: '+$accepted.Stderr)
            $config=Get-Content -LiteralPath (Join-Path $deploy 'refresh.config.json') -Raw|ConvertFrom-Json
            Assert-That ($config.cacheFile -ceq $otherCache) 'confirmed cache change was not recorded'
        }
        'Rollback' {
            Set-SeededRecords @(New-ManagedRecord 10)
            [IO.Directory]::CreateDirectory($deploy)|Out-Null
            $legacyWrapper=Join-Path $deploy 'refresh-qwen-quota.ps1'
            [IO.File]::WriteAllText($legacyWrapper,'legacy-wrapper-before-install',$utf8)
            $beforeHash=(Get-FileHash -LiteralPath $legacyWrapper -Algorithm SHA256).Hash
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install before rollback failed: '+$install.Stderr)
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Interval -ceq 'PT3M') 'install did not change the cadence before rollback'
            $rollback=Invoke-Install @('-Rollback')
            Assert-That ($rollback.ExitCode -eq 0) ('rollback failed: '+$rollback.Stderr)
            $task=Get-TaskRecord 'QwenQuotaRefresh'
            Assert-That ($task.Interval -ceq 'PT10M') ('rollback cadence is '+$task.Interval)
            Assert-That ((Get-FileHash -LiteralPath $legacyWrapper -Algorithm SHA256).Hash -ceq $beforeHash) 'rollback did not restore the previous wrapper bytes'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh.config.json'))) 'rollback left a config that did not exist before'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'install-receipt.json'))) 'rollback left a receipt that did not exist before'
            $receipt.restoredInterval=$task.Interval
        }
        'LaunchChain' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install for launch failed: '+$install.Stderr)
            [IO.File]::WriteAllText($cacheFile,'last-good-synthetic-cache',$utf8)
            $launcher=Join-Path $deploy 'refresh-qwen-quota-hidden.vbs'
            $success='{"protocol":"qwen-coding-plan-v1","product":"coding-plan","queryStatus":"success","authorityStatus":"needs_configuration","reason":"account_authority_unverified","observedAt":"2026-11-30T12:00:00Z","instanceType":"pro","windows":[{"window":"5h","unit":"requests","used":"38","total":"100","remaining":"62","resetTime":"2026-08-06T07:06:40Z"},{"window":"week","unit":"requests","used":"500","total":"1000","remaining":"500","resetTime":"2026-08-07T10:53:20Z"},{"window":"billing_month","unit":"requests","used":"950","total":"1000","remaining":"50","resetTime":"2026-08-08T14:40:00Z"}]}'
            $first=Invoke-Process (Join-Path $env:SystemRoot 'System32\wscript.exe') @('//B','//Nologo',$launcher) @{QWEN_REFRESH_FIXTURE_CAPTURE=$capture;QWEN_REFRESH_FIXTURE_STDOUT=$success;QWEN_REFRESH_FIXTURE_EXIT='0'}
            Assert-That ($first.ExitCode -eq 0) ('hidden launch did not report helper success: '+$first.ExitCode+': '+$first.Stderr)
            $notLoggedIn='{"error":"not_logged_in","message":"bl console login is missing or expired; run bl auth login --console as the refresh user"}'
            $second=Invoke-Process (Join-Path $env:SystemRoot 'System32\wscript.exe') @('//B','//Nologo',$launcher) @{QWEN_REFRESH_FIXTURE_CAPTURE=$capture;QWEN_REFRESH_FIXTURE_STDOUT=$notLoggedIn;QWEN_REFRESH_FIXTURE_EXIT='12'}
            Assert-That ($second.ExitCode -eq 12) ('hidden launch did not preserve the helper exit code: '+$second.ExitCode+': '+$second.Stderr)
            $lines=@([IO.File]::ReadAllLines($capture)|Where-Object {$_ -ne ''})
            Assert-That ($lines.Count -eq 2) ('hidden launch invoked the helper '+$lines.Count+' times')
            foreach($line in $lines){
                $arguments=@(($line|ConvertFrom-Json)|ForEach-Object {[string]$_})
                $expected=@('--json','--source','coding-plan','--protocol','qwen-coding-plan-v1','--bl-path',$helper,'--timeout','15s','--cache-file',$cacheFile)
                Assert-That (($arguments|ConvertTo-Json -Compress) -ceq ($expected|ConvertTo-Json -Compress)) 'scheduled launch did not use the fixed canonical helper arguments'
            }
            Assert-That ([IO.File]::ReadAllText((Join-Path $deploy 'refresh.out.log')) -ceq $notLoggedIn) 'latest helper output was not logged'
            $result=Get-Content -LiteralPath (Join-Path $deploy 'refresh.result.json') -Raw|ConvertFrom-Json
            Assert-That ($result.exitCode -eq 12) 'latest attempt receipt did not record the failure exit code'
            Assert-That ($result.errorCode -ceq 'not_logged_in') 'latest attempt receipt did not record the sanitized error'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'login-notice.ps1'))) 'scheduled launch opened an interactive login notice'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'login-prompted.state'))) 'scheduled launch wrote an interactive suppression marker'
            Assert-That ([IO.File]::ReadAllText($cacheFile) -ceq 'last-good-synthetic-cache') 'scheduled launch replaced the cache on failure'
            $receipt.launchExitCodes=@($first.ExitCode,$second.ExitCode)
        }
    }
    $receipt.passed=$true
}catch{
    $receipt.error=$_.Exception.Message
    $receipt.scriptStackTrace=$_.ScriptStackTrace
}finally{
    [IO.File]::WriteAllText((Join-Path $root 'RESULT.json'),($receipt|ConvertTo-Json -Depth 8),$utf8)
}
if(-not $receipt.passed){throw $receipt.error}
Write-Output ('PASS '+$Case+': installer plan, fail-closed ownership, readback, rollback or hidden launch chain')

param(
    [Parameter(Mandatory=$true)][string]$ArtifactDirectory,
    [ValidateSet('PlanOnly','Install','Reinstall','ForeignTask','SecondAction','SameNameElsewhere','ActiveTask','ConflictingWriter','UnrelatedComAction','PrincipalCanonical','MissingHelper','ConfigChange','DisabledPreserved','PrincipalChange','ReadbackMismatch','Rollback','ForeignRollback','DamagedBackup','TraversalBackup','StaleBackup','WriteFailure','LaunchChain')][string]$Case='Install'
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
    $childEnvironment=@{QWEN_INSTALL_FAKE_STORE=$store}
    # PowerShell variables are case-insensitive: a local called $environment
    # would silently shadow the $Environment parameter.
    if($Environment){foreach($key in @($Environment.Keys)){$childEnvironment[$key]=[string]$Environment[$key]}}
    return (Invoke-Process $powerShell $arguments $childEnvironment)
}
function Get-TaskRecord([string]$Name){
    return (@(Get-StoreRecords) | Where-Object {$_.TaskName -eq $Name -and $_.TaskPath -eq '\'} | Select-Object -First 1)
}
# Every installed file with its bytes, so a rejected install/rollback can prove
# that nothing was written.
function Get-DeployState {
    if(-not(Test-Path -LiteralPath $deploy)){return ''}
    return (@(Get-ChildItem -LiteralPath $deploy -File|Sort-Object Name|ForEach-Object {$_.Name+':'+(Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash}) -join '|')
}
function Get-OnlyBackup { return (@(Get-ChildItem -LiteralPath $deploy -Directory -Filter 'backup-*')|Sort-Object Name)[0].FullName }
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
function Get-QwenTaskRecord([string]$Name){ return (@(Read-FakeRecords)|Where-Object {$_.TaskName -eq $Name -and $_.TaskPath -eq '\'}|Select-Object -First 1) }
function Get-QwenTaskRecords { return @(Read-FakeRecords) }
function Save-QwenTaskRecord($Record){
    $records=@(Read-FakeRecords)
    if($Record.Restore){
        if(-not([string]$Record.Xml)){throw 'fake restore has no definition'}
        $previous=($Record.Xml|ConvertFrom-Json)
        # A restored record keeps the definition it was registered from, so the
        # store behaves like Export-ScheduledTask across repeated cycles.
        if(-not([string]$previous.Xml)){
            if($null -eq $previous.PSObject.Properties['Xml']){$previous|Add-Member -NotePropertyName 'Xml' -NotePropertyValue ([string]$Record.Xml)}
            else{$previous.Xml=[string]$Record.Xml}
        }
        $records=@(@($records|Where-Object {$_.TaskName -ne $Record.TaskName})+$previous)
    } else {
        $entry=[ordered]@{
            TaskName=$Record.TaskName;TaskPath='\';Execute=$Record.Execute;Arguments=$Record.Arguments;State=if($Record.Disabled){'Disabled'}else{'Ready'}
            PrincipalUserId=$Record.PrincipalUserId;LogonType=$Record.LogonType;RunLevel=$Record.RunLevel
            Interval=('PT'+$Record.IntervalMinutes+'M');MultipleInstances='IgnoreNew';ExecutionTimeLimit='PT5M'
            StartWhenAvailable=[bool]$Record.StartWhenAvailable;DisallowStartIfOnBatteries=[bool]$Record.DisallowStartIfOnBatteries
            StopIfGoingOnBatteries=[bool]$Record.StopIfGoingOnBatteries
        }
        # A real scheduler returns its own canonical spelling of the account;
        # the isolated store does the same through this variable.
        if($env:QWEN_INSTALL_FAKE_CANONICAL_PRINCIPAL){$entry.PrincipalUserId=[string]$env:QWEN_INSTALL_FAKE_CANONICAL_PRINCIPAL}
        $entry.Xml=(ConvertTo-Json -InputObject $entry -Depth 5)
        # An isolated store can report one field back wrong, so the installer's
        # readback comparison is exercised field by field.
        switch([string]$env:QWEN_INSTALL_FAKE_MANGLE){
            'LogonType'{$entry.LogonType='Password'}
            'RunLevel'{$entry.RunLevel='Highest'}
            'DisallowStartIfOnBatteries'{$entry.DisallowStartIfOnBatteries=$false}
            'StopIfGoingOnBatteries'{$entry.StopIfGoingOnBatteries=$false}
            'StartWhenAvailable'{$entry.StartWhenAvailable=$true}
            'ActionCount'{$entry.ActionCount=2}
        }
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
        'UnrelatedComAction' {
            # A real unrelated task can carry a clean executable action followed
            # by a COM handler action that has no Execute at all. Scanning that
            # task must not replace the action this installer resolved for its
            # own definition.
            $unrelated=New-ManagedRecord 10
            $unrelated.TaskName='UnrelatedCleanAndComHandler'
            $unrelated.Execute=(Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe')
            $unrelated.Arguments='-NoProfile -Command "exit 0"'
            $unrelated.Actions=@(
                [ordered]@{Execute=$unrelated.Execute;Arguments=$unrelated.Arguments},
                [ordered]@{Execute='';Arguments=''}
            )
            Set-SeededRecords @((New-ManagedRecord 10),$unrelated)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -eq 0) ('install failed after scanning an unrelated COM handler: '+$result.Stderr)
            $task=Get-TaskRecord 'QwenQuotaRefresh'
            Assert-Match ([string]$task.Execute) '\\System32\\wscript\.exe$' ('an unrelated COM handler replaced the desired launcher: '+[string]$task.Execute)
            Assert-That ([string]$task.Arguments -ceq ('//B //Nologo "'+(Join-Path $deploy 'refresh-qwen-quota-hidden.vbs')+'"')) ('an unrelated COM handler replaced the desired arguments: '+[string]$task.Arguments)
            Assert-That (@(Get-StoreRecords).Count -eq 2) 'the install did not keep the unrelated task record'
            $readback=Get-Content -LiteralPath (Join-Path $deploy 'install-readback.json') -Raw|ConvertFrom-Json
            Assert-That ([string]$readback.Arguments -ceq [string]$task.Arguments) 'readback did not record the desired arguments'
        }
        'PrincipalCanonical' {
            # Windows returns its own spelling of an account: a SID-form name
            # reads back as BUILTIN\Administrators. Identity must be compared by
            # SID, while an unresolvable name never matches.
            $record=New-ManagedRecord 10
            $record.PrincipalUserId='BUILTIN\Administrators'
            Set-SeededRecords @($record)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile,'-Principal','S-1-5-32-544') @{QWEN_INSTALL_FAKE_CANONICAL_PRINCIPAL='BUILTIN\Administrators'}
            Assert-That ($result.ExitCode -eq 0) ('install rejected the same principal in another Windows spelling: '+$result.Stderr)
            $task=Get-TaskRecord 'QwenQuotaRefresh'
            Assert-That ([string]$task.PrincipalUserId -ceq 'BUILTIN\Administrators') ('install readback principal is '+[string]$task.PrincipalUserId)
            $readback=Get-Content -LiteralPath (Join-Path $deploy 'install-readback.json') -Raw|ConvertFrom-Json
            Assert-That ([string]$readback.PrincipalUserId -ceq 'BUILTIN\Administrators') 'install readback did not record the canonical principal'
            $unresolved=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile,'-Principal','NoSuchMachine\will')
            Assert-That ($unresolved.ExitCode -ne 0) 'installer treated an unresolvable principal as the installed account'
            Assert-Match $unresolved.Stderr 'principal would change' 'an unresolvable principal failed for an unrelated reason'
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
        'SecondAction' {
            $record=New-ManagedRecord 10
            $record.Actions=@(
                [ordered]@{Execute=$record.Execute;Arguments=$record.Arguments},
                [ordered]@{Execute=(Join-Path $env:SystemRoot 'System32\cmd.exe');Arguments='/c "C:\other\refresh-qwen-quota.cmd"'}
            )
            Set-SeededRecords @($record)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer overwrote a task that carries a second action'
            Assert-Match $result.Stderr 'unexpected task definition' 'the second action failed for an unrelated reason'
            Assert-That (@((Get-TaskRecord 'QwenQuotaRefresh').Actions).Count -eq 2) 'installer rewrote the task definition with a second action'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh.config.json'))) 'the second action case wrote installed files'
        }
        'SameNameElsewhere' {
            $elsewhere=New-ManagedRecord 10
            $elsewhere.TaskPath='\Other\'
            $elsewhere.Execute=(Join-Path $env:SystemRoot 'System32\cmd.exe')
            $elsewhere.Arguments='/c "C:\other\refresh-qwen-quota.cmd"'
            Set-SeededRecords @((New-ManagedRecord 10),$elsewhere)
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -ne 0) 'installer ignored a same-name task in another folder'
            Assert-Match $result.Stderr 'another task already owns' 'the same-name task failed for an unrelated reason'
            Assert-That (@(Get-StoreRecords).Count -eq 2) 'installer changed the task store while failing closed'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $deploy 'refresh.config.json'))) 'the same-name case wrote installed files'
        }
        'DisabledPreserved' {
            Set-SeededRecords @(New-ManagedRecord 10 'Disabled')
            $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($result.ExitCode -eq 0) ('install over a disabled task failed: '+$result.Stderr)
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').State -ceq 'Disabled') 'install re-enabled a disabled task'
            $second=Invoke-Install @()
            Assert-Match $second.Stdout 'UNCHANGED' 'an identical repeat install of a disabled task was not a no-op'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').State -ceq 'Disabled') 'repeat install re-enabled a disabled task'
        }
        'PrincipalChange' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $first=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($first.ExitCode -eq 0) ('first install failed: '+$first.Stderr)
            $rejected=Invoke-Install @('-Principal','someone-else')
            Assert-That ($rejected.ExitCode -ne 0) 'installer retargeted the task principal without confirmation'
            Assert-Match $rejected.Stderr 'principal would change' 'the unconfirmed principal change failed for an unrelated reason'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').PrincipalUserId -ceq 'will') 'rejected principal change rewrote the task'
            $accepted=Invoke-Install @('-Principal','someone-else','-ConfirmConfigChange')
            Assert-That ($accepted.ExitCode -eq 0) ('confirmed principal change failed: '+$accepted.Stderr)
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').PrincipalUserId -ceq 'someone-else') 'confirmed principal change was not installed'
        }
        'ForeignRollback' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install before rollback failed: '+$install.Stderr)
            $foreign=New-ManagedRecord 10
            $foreign.Execute=(Join-Path $env:SystemRoot 'System32\cmd.exe')
            $foreign.Arguments='/c "C:\other\refresh-qwen-quota.cmd"'
            Set-SeededRecords @($foreign)
            $before=Get-DeployState
            $rollback=Invoke-Install @('-Rollback')
            Assert-That ($rollback.ExitCode -ne 0) 'rollback replaced a task it no longer owned'
            Assert-Match $rollback.Stderr 'was replaced' 'foreign rollback was rejected for an unrelated reason'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Execute -match 'cmd\.exe$') 'rollback modified the replaced task'
            Assert-That ((Get-DeployState) -ceq $before) 'the rejected rollback wrote installed files'
        }
        'DamagedBackup' {
            Set-SeededRecords @(New-ManagedRecord 10)
            [IO.Directory]::CreateDirectory($deploy)|Out-Null
            [IO.File]::WriteAllText((Join-Path $deploy 'refresh-qwen-quota.ps1'),'legacy-wrapper-before-install',$utf8)
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install before rollback failed: '+$install.Stderr)
            [IO.File]::AppendAllText((Join-Path (Get-OnlyBackup) 'refresh-qwen-quota.ps1'),'tampered',$utf8)
            $before=Get-DeployState
            $rollback=Invoke-Install @('-Rollback')
            Assert-That ($rollback.ExitCode -ne 0) 'rollback applied a backup whose bytes no longer match the manifest'
            Assert-Match $rollback.Stderr 'hash mismatch' 'the damaged backup was rejected for an unrelated reason'
            Assert-That ((Get-DeployState) -ceq $before) 'the rejected rollback wrote installed files'
        }
        'TraversalBackup' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install before rollback failed: '+$install.Stderr)
            $source=Join-Path $deploy 'escape-source.txt'
            [IO.File]::WriteAllText($source,'escaped',$utf8)
            $backup=Get-OnlyBackup
            $manifest=Get-Content -LiteralPath (Join-Path $backup 'manifest.json') -Raw|ConvertFrom-Json
            $manifest.files=@($manifest.files)+[pscustomobject]@{name='..\escape.txt';present=$true;sha256=(Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash}
            [IO.File]::WriteAllText((Join-Path $backup 'manifest.json'),($manifest|ConvertTo-Json -Depth 6),$utf8)
            $before=Get-DeployState
            $rollback=Invoke-Install @('-Rollback')
            Assert-That ($rollback.ExitCode -ne 0) 'rollback accepted a manifest path outside the deploy directory'
            Assert-Match $rollback.Stderr 'owned files' 'the traversal manifest was rejected for an unrelated reason'
            Assert-That (-not(Test-Path -LiteralPath (Join-Path $root 'escape.txt'))) 'rollback wrote a file outside the deploy directory'
            Assert-That ((Get-DeployState) -ceq $before) 'the rejected rollback wrote installed files'
        }
        'StaleBackup' {
            Set-SeededRecords @(New-ManagedRecord 10)
            [IO.Directory]::CreateDirectory($deploy)|Out-Null
            [IO.File]::WriteAllText((Join-Path $deploy 'refresh-qwen-quota.ps1'),'legacy-wrapper-before-install',$utf8)
            $install=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($install.ExitCode -eq 0) ('install before rollback failed: '+$install.Stderr)
            $stale=Join-Path $deploy 'backup-29991231-deadbeef'
            [IO.Directory]::CreateDirectory($stale)|Out-Null
            [IO.File]::WriteAllText((Join-Path $stale 'refresh-qwen-quota.ps1'),'stale-backup-marker',$utf8)
            $files=@([ordered]@{name='refresh-qwen-quota.ps1';present=$true;sha256=(Get-FileHash -LiteralPath (Join-Path $stale 'refresh-qwen-quota.ps1') -Algorithm SHA256).Hash})
            [IO.File]::WriteAllText((Join-Path $stale 'manifest.json'),([ordered]@{createdAt='2999-12-31T00:00:00Z';files=$files}|ConvertTo-Json -Depth 5),$utf8)
            [IO.File]::WriteAllText((Join-Path $stale 'before-task.json'),([ordered]@{present=$false}|ConvertTo-Json),$utf8)
            $rollback=Invoke-Install @('-Rollback')
            Assert-That ($rollback.ExitCode -eq 0) ('rollback did not use the backup the receipt recorded: '+$rollback.Stderr)
            Assert-That ([IO.File]::ReadAllText((Join-Path $deploy 'refresh-qwen-quota.ps1')) -ceq 'legacy-wrapper-before-install') 'rollback applied a stale backup that the receipt never recorded'
            Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Interval -ceq 'PT10M') 'rollback did not restore the recorded task cadence'
        }
        'WriteFailure' {
            Set-SeededRecords @(New-ManagedRecord 10)
            $first=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile)
            Assert-That ($first.ExitCode -eq 0) ('first install failed: '+$first.Stderr)
            $receiptPath=Join-Path $deploy 'install-receipt.json'
            (Get-Item -LiteralPath $receiptPath).IsReadOnly=$true
            $otherCache=Join-Path $deploy 'other-cache.json'
            $result=Invoke-Install @('-CacheFile',$otherCache,'-ConfirmConfigChange')
            Assert-That ($result.ExitCode -ne 0) 'installer reported success although the receipt could not be written'
            Assert-Match $result.Stderr 'rolled back' 'a failed receipt write was not rolled back'
            Assert-That ($result.Stderr -notmatch 'rollback also failed') ('the rollback after the failed receipt write did not complete: '+$result.Stderr)
            Assert-That ($result.Stdout -notmatch 'INSTALLED') 'installer claimed an install it did not complete'
            $config=Get-Content -LiteralPath (Join-Path $deploy 'refresh.config.json') -Raw|ConvertFrom-Json
            Assert-That ($config.cacheFile -ceq $cacheFile) 'the failed install left the new cache path cut over'
            $restored=Get-Content -LiteralPath $receiptPath -Raw|ConvertFrom-Json
            Assert-That ($restored.plan.cacheFile -ceq $cacheFile) 'the failed install left a receipt for the new configuration'
        }
        'ReadbackMismatch' {
            Set-SeededRecords @(New-ManagedRecord 10)
            foreach($field in @('LogonType','RunLevel','DisallowStartIfOnBatteries','StopIfGoingOnBatteries','StartWhenAvailable','ActionCount')){
                $result=Invoke-Install @('-QuotaExecutable',$helper,'-BlPath',$helper,'-CacheFile',$cacheFile) @{QWEN_INSTALL_FAKE_MANGLE=$field}
                Assert-That ($result.ExitCode -ne 0) ('installer accepted a readback with the wrong '+$field)
                Assert-Match $result.Stderr 'readback mismatch' ('the wrong '+$field+' was not rejected by the readback comparison')
                Assert-That ((Get-TaskRecord 'QwenQuotaRefresh').Interval -ceq 'PT10M') ('the rejected '+$field+' left the new cadence installed: '+$result.Stderr)
            }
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

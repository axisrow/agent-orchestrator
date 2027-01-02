#Requires -Version 5.1
<#
.SYNOPSIS
  Tests scripts/install.ps1 against a real host package, in a throwaway profile:
  install.test.ps1 frontend\dist-host\ao-host-windows-x64.zip
  Fresh install, ao.cmd launcher, re-run as an upgrade, refusal of a wrong
  checksum, and recovery from a failed junction swap. Never touches the real
  %USERPROFILE%\.ao. Requires pwsh (PowerShell 7) on PATH.

  Build the bundle first on any machine: cd frontend; npm run build:host
#>
[CmdletBinding()]
param(
	[Parameter(Mandatory = $true, Position = 0)]
	[string]$Bundle
)

$ErrorActionPreference = "Stop"
$installer = Join-Path $PSScriptRoot "install.ps1"
$bundlePath = (Resolve-Path -LiteralPath $Bundle).Path
$Marker = "rem Orchestrator CLI (written by install.ps1; safe to delete)"
$root = Join-Path ([System.IO.Path]::GetTempPath()) ("ao-install-test-" + [Guid]::NewGuid().ToString("N"))
$homeDir = Join-Path $root "home"
New-Item -ItemType Directory -Force -Path $homeDir | Out-Null

function Fail([string]$Message) { Write-Host "FAIL: $Message" -ForegroundColor Red; exit 1 }
# PowerShell 7 renamed the link target property; read whichever this host has.
function LinkTargetOf([string]$Path) {
	$item = Get-Item -LiteralPath $Path -Force
	if ($item.PSObject.Properties["LinkTarget"] -and $item.LinkTarget) { return [string]$item.LinkTarget }
	return [string]$item.Target
}
# install.ps1 calls exit on failure, so it runs in a child process like install.sh does in install.test.sh.
function Invoke-Installer([string[]]$InstallerArgs) {
	# Out-Host keeps the installer's output out of this function's return value.
	& pwsh -NoProfile -File $installer @InstallerArgs | Out-Host
	$exit = $LASTEXITCODE
	return $exit
}
function Pass([string]$Message) { Write-Host "ok: $Message" }
function ReleaseNames {
	@(Get-ChildItem -LiteralPath (Join-Path $homeDir ".ao\host\releases") -Directory -Force | Select-Object -ExpandProperty Name | Sort-Object)
}
function RawUserPath {
	$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $false)
	if (-not $key) { return "absent" }
	try {
		if ("Path" -notin $key.GetValueNames()) { return "absent" }
		return [ordered]@{ kind = [string]$key.GetValueKind("Path"); value = [string]$key.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames) } | ConvertTo-Json -Compress
	}
	finally { $key.Close() }
}
$pathBefore = RawUserPath

try {
	$saved = @{
		USERPROFILE = $env:USERPROFILE
		HOME = $env:HOME
		AO_INSTALL_BIN_DIR = $env:AO_INSTALL_BIN_DIR
		AO_PORT = $env:AO_PORT
		AO_DATA_DIR = $env:AO_DATA_DIR
		AO_RUN_FILE = $env:AO_RUN_FILE
		AO_TELEMETRY_EVENTS = $env:AO_TELEMETRY_EVENTS
		AO_TELEMETRY_METRICS = $env:AO_TELEMETRY_METRICS
		AO_TELEMETRY_REMOTE = $env:AO_TELEMETRY_REMOTE
	}
	$env:USERPROFILE = $homeDir
	$env:HOME = $homeDir
	$env:AO_INSTALL_BIN_DIR = Join-Path $homeDir "bin"
	$env:AO_PORT = [string](20000 + (Get-Random -Maximum 20000))
	$env:AO_DATA_DIR = Join-Path $homeDir ".ao\data"
	$env:AO_RUN_FILE = Join-Path $homeDir ".ao\running.json"
	$env:AO_TELEMETRY_EVENTS = "off"
	$env:AO_TELEMETRY_METRICS = "off"
	$env:AO_TELEMETRY_REMOTE = "off"

	$digest = (Get-FileHash -LiteralPath $bundlePath -Algorithm SHA256).Hash.ToLowerInvariant()

	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
	if ($code -ne 0) { Fail "fresh install exited $code" }

	$launcher = Join-Path $env:AO_INSTALL_BIN_DIR "ao.cmd"
	if (-not (Test-Path -LiteralPath $launcher)) { Fail "$launcher was not written" }
	$content = Get-Content -LiteralPath $launcher -Raw
	if ($content -notmatch "current\\resources\\daemon\\ao\.exe") { Fail "ao.cmd does not run the installed daemon: $content" }
	if ($content -notmatch [regex]::Escape($Marker)) { Fail "ao.cmd carries no install.ps1 marker: $content" }

	$current = Join-Path $homeDir ".ao\host\current"
	if (-not (Test-Path -LiteralPath $current)) { Fail "$current was not created" }
	$first = LinkTargetOf $current
	if (-not $first) { Fail "$current is not a link" }

	$version = (& (Join-Path $current "resources\daemon\ao.exe") version) -split "\s+"
	if (-not $version[0]) { Fail "ao version printed nothing" }
	Pass "fresh install ($($version[0]))"

	# AppData is the profile's own folder: Windows processes create it on their own.
	$elsewhere = Get-ChildItem -LiteralPath $homeDir -Force | Where-Object { $_.Name -notin @(".ao", "bin", "AppData") }
	if ($elsewhere) { Fail "installer wrote outside ~\.ao and the bin folder: $($elsewhere.Name -join ', ')" }
	Pass "state only under ~\.ao (+ ao.cmd)"

	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
	if ($code -ne 0) { Fail "re-run exited $code" }
	$second = LinkTargetOf $current
	if (-not $second) { Fail "re-run left current without a target" }
	if (-not (Test-Path -LiteralPath (Join-Path $current "resources\daemon\ao.exe"))) { Fail "re-run left current pointing at $second, which has no daemon" }
	$again = (& (Join-Path $current "resources\daemon\ao.exe") version) -split "\s+"
	if ($again[0] -ne $version[0]) { Fail "re-run reports $($again[0]), want $($version[0])" }
	Pass "re-run installs a fresh release ($second)"

	$bad = "0" * 64
	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $bad, "-NoPath")
	if ($code -eq 0) { Fail "installer accepted a wrong checksum" }
	if ((LinkTargetOf $current) -ne $second) { Fail "a refused install changed current from $second" }
	Pass "a wrong checksum is refused and changes nothing"

	$short = "abc"
	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $short, "-NoPath")
	if ($code -eq 0) { Fail "installer accepted a malformed checksum" }
	Pass "a malformed checksum is refused"

	# A failed junction swap must leave the working installation in place.
	$releasesBeforeFailure = @(ReleaseNames)
	$env:AO_INSTALL_TEST_FAIL_ACTIVATION = "1"
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { Remove-Item Env:AO_INSTALL_TEST_FAIL_ACTIVATION -ErrorAction SilentlyContinue }
	if ($code -eq 0) { Fail "installer reported success after a forced activation failure" }
	if (-not (Test-Path -LiteralPath $current)) { Fail "a failed activation left $current missing" }
	$restored = LinkTargetOf $current
	if (-not $restored) { Fail "a failed activation left current without a target" }
	if ($restored -ne $second) { Fail "a failed activation left current at $restored, want $second" }
	if (-not (Test-Path -LiteralPath (Join-Path $current "resources\daemon\ao.exe"))) { Fail "a failed activation left current without a daemon" }
	if (Compare-Object $releasesBeforeFailure @(ReleaseNames)) { Fail "failed activation leaked a release or removed a prior release" }
	Pass "a failed activation restores the previous current and removes only its own release ($second)"

	# Fail after the full release is moved, before current or launcher
	# publication. The old activation and exact launcher bytes still own
	# the slot, so only this invocation's release may be removed.
	$preparationLauncherHash = (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash
	$preparationReleases = @(ReleaseNames)
	$env:AO_INSTALL_TEST_FAIL_ACTIVATION = "prepare-launcher"
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { Remove-Item Env:AO_INSTALL_TEST_FAIL_ACTIVATION -ErrorAction SilentlyContinue }
	if ($code -eq 0 -or (LinkTargetOf $current) -ne $second -or
		(Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash -ne $preparationLauncherHash -or
		(Compare-Object $preparationReleases @(ReleaseNames))) {
		Fail "launcher preparation failure leaked a release or changed previous activation"
	}
	Pass "pre-activation launcher preparation failure removes only its owned release"

	# Actual launcher replacement failure must restore the prior junction and bytes.
	$launcherBefore = (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash
	$launcherLock = [IO.File]::Open($launcher, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { $launcherLock.Dispose() }
	if ($code -eq 0 -or (LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash -ne $launcherBefore) {
		Fail "locked launcher did not preserve the previous activation and launcher"
	}
	if (Compare-Object $releasesBeforeFailure @(ReleaseNames)) { Fail "launcher publication rollback leaked a release or removed a prior release" }
	Pass "locked launcher publication preserves prior activation and removes only its own release"

	# The shared installer lock rejects another install before staging.
	$installLock = [IO.File]::Open((Join-Path $homeDir ".ao\host\.install.lock"), [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { $installLock.Dispose() }
	if ($code -eq 0 -or (LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash -ne $launcherBefore) {
		Fail "concurrent installation changed the previous activation"
	}
	Pass "concurrent installation is refused"

	# Neither an ordinary directory nor a foreign junction is an owned current path.
	$held = Join-Path $homeDir ".ao\host\current.fixture-held"
	$foreign = Join-Path $root "foreign"
	New-Item -ItemType Directory -Path $foreign | Out-Null
	$sentinel = Join-Path $foreign "sentinel.txt"
	Set-Content -LiteralPath $sentinel -Value "unchanged"
	[IO.Directory]::Move($current, $held)
	try {
		New-Item -ItemType Directory -Path $current | Out-Null
		try {
			$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
			if ($code -eq 0 -or (Get-Item -LiteralPath $current -Force).LinkType) { Fail "foreign current directory was replaced" }
		}
		finally { [IO.Directory]::Delete($current) }
		New-Item -ItemType Junction -Path $current -Target $foreign | Out-Null
		try {
			$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
			if ($code -eq 0 -or (LinkTargetOf $current) -ne $foreign -or (Get-Content -LiteralPath $sentinel) -ne "unchanged") {
				Fail "foreign current junction or its target was changed"
			}
		}
		finally { [IO.Directory]::Delete($current) }
	}
	finally { [IO.Directory]::Move($held, $current) }
	if ((LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash -ne $launcherBefore) { Fail "foreign-path tests changed the prior activation" }
	Pass "foreign directories and junctions are refused without changing prior state"

	# The final bin directory does not exist: both default and explicit override
	# must reject the existing ancestor junction before creating anything there.
	$fixtureBin = $env:AO_INSTALL_BIN_DIR
	foreach ($parentName in @(".local", "override-linked")) {
		$linkedParent = Join-Path $homeDir $parentName
		New-Item -ItemType Junction -Path $linkedParent -Target $foreign | Out-Null
		try {
			if ($parentName -eq ".local") { Remove-Item Env:AO_INSTALL_BIN_DIR -ErrorAction SilentlyContinue }
			else { $env:AO_INSTALL_BIN_DIR = Join-Path $linkedParent "bin" }
			$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
			if ($code -eq 0 -or (Test-Path -LiteralPath (Join-Path $foreign "bin")) -or (Get-Content -LiteralPath $sentinel) -ne "unchanged" -or (LinkTargetOf $linkedParent) -ne $foreign) {
				Fail "installer followed the $parentName ancestor junction"
			}
			if ((LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash -ne $launcherBefore) {
				Fail "ancestor refusal changed prior activation"
			}
		}
		finally {
			$env:AO_INSTALL_BIN_DIR = $fixtureBin
			[IO.Directory]::Delete($linkedParent)
		}
	}
	Pass "default and override ancestor junctions are refused"

	# The generated launcher promises it is safe to delete. Reinstall must
	# recreate it using the already validated current; changing override is
	# the same case, and the previous launcher remains untouched.
	Remove-Item -LiteralPath $launcher -Force
	$missingLauncherReleases = @(ReleaseNames)
	$env:AO_INSTALL_TEST_FAIL_ACTIVATION = "1"
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { Remove-Item Env:AO_INSTALL_TEST_FAIL_ACTIVATION -ErrorAction SilentlyContinue }
	if ($code -eq 0 -or (Test-Path -LiteralPath $launcher) -or (LinkTargetOf $current) -ne $second -or (Compare-Object $missingLauncherReleases @(ReleaseNames))) { Fail "missing-launcher rollback changed prior state" }
	$messages = (& pwsh -NoProfile -File $installer -Bundle $bundlePath -Sha256 $digest -NoPath | Out-String)
	$code = $LASTEXITCODE
	if ($code -ne 0 -or -not (Test-Path -LiteralPath $launcher) -or $messages -notmatch "User PATH unchanged") {
		Fail "missing launcher was not recreated or -NoPath hint missing"
	}
	$second = LinkTargetOf $current
	if (-not (Test-Path -LiteralPath (Join-Path $current "resources\daemon\ao.exe"))) { Fail "reinstall lost current" }
	$launcherBefore = (Get-FileHash -LiteralPath $launcher -Algorithm SHA256).Hash
	Pass "missing managed launcher recreated; -NoPath gives manual hint"

	$originalLauncher = $launcher
	$env:AO_INSTALL_BIN_DIR = Join-Path $homeDir "bin-alternate"
	$altLauncher = Join-Path $env:AO_INSTALL_BIN_DIR "ao.cmd"
	$overrideReleases = @(ReleaseNames)
	$env:AO_INSTALL_TEST_FAIL_ACTIVATION = "1"
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { Remove-Item Env:AO_INSTALL_TEST_FAIL_ACTIVATION -ErrorAction SilentlyContinue }
	if ($code -eq 0 -or (Test-Path -LiteralPath $altLauncher) -or (LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $originalLauncher -Algorithm SHA256).Hash -ne $launcherBefore -or (Compare-Object $overrideReleases @(ReleaseNames))) { Fail "changed-override rollback changed prior state" }
	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
	if ($code -ne 0 -or -not (Test-Path -LiteralPath $altLauncher) -or (Get-FileHash -LiteralPath $originalLauncher -Algorithm SHA256).Hash -ne $launcherBefore) {
		Fail "changed override failed or overwrote prior launcher"
	}
	$second = LinkTargetOf $current
	$altHash = (Get-FileHash -LiteralPath $altLauncher -Algorithm SHA256).Hash
	Pass "ordinary changed override gets its own managed launcher"

	$env:AO_INSTALL_BIN_DIR = Join-Path $homeDir "bin-foreign"
	New-Item -ItemType Directory -Path $env:AO_INSTALL_BIN_DIR | Out-Null
	$foreignLauncher = Join-Path $env:AO_INSTALL_BIN_DIR "ao.cmd"
	Set-Content -LiteralPath $foreignLauncher -Value "foreign sentinel"
	$releasesBeforeForeign = @(ReleaseNames)
	$code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath")
	if ($code -eq 0 -or (Get-Content -LiteralPath $foreignLauncher) -ne "foreign sentinel" -or (LinkTargetOf $current) -ne $second -or (Compare-Object $releasesBeforeForeign @(ReleaseNames))) {
		Fail "foreign launcher was overwritten or changed activation"
	}
	Pass "foreign launcher refused even with managed current"
	$env:AO_INSTALL_BIN_DIR = Split-Path -Parent $altLauncher

	# Force the existing fixture's rollback boundary to be unresolved. Keep
	# both old junction and only this run's new release for manual recovery.
	$releasesBeforeUncertain = @(ReleaseNames)
	$hostRoot = Join-Path $homeDir ".ao\host"
	$stagesBefore = @(Get-ChildItem -LiteralPath $hostRoot -Directory -Force | Where-Object Name -like ".install.*" | Select-Object -ExpandProperty FullName)
	$env:AO_INSTALL_TEST_FAIL_ACTIVATION = "rollback"
	try { $code = Invoke-Installer @("-Bundle", $bundlePath, "-Sha256", $digest, "-NoPath") }
	finally { Remove-Item Env:AO_INSTALL_TEST_FAIL_ACTIVATION -ErrorAction SilentlyContinue }
	$newReleases = @(ReleaseNames | Where-Object { $_ -notin $releasesBeforeUncertain })
	$newStages = @(Get-ChildItem -LiteralPath $hostRoot -Directory -Force | Where-Object { $_.Name -like ".install.*" -and $_.FullName -notin $stagesBefore })
	if ($code -eq 0 -or (Test-Path -LiteralPath $current) -or $newReleases.Count -ne 1 -or $newStages.Count -ne 1 -or
		(Get-FileHash -LiteralPath $altLauncher -Algorithm SHA256).Hash -ne $altHash) { Fail "uncertain rollback did not preserve recovery state" }
	$recovery = Join-Path $newStages[0].FullName "current.previous"
	$retainedRelease = Join-Path (Join-Path $hostRoot "releases") $newReleases[0]
	if ((LinkTargetOf $recovery) -ne $second -or -not (Test-Path -LiteralPath (Join-Path $retainedRelease ".ao-install-owner")) -or -not (Test-Path -LiteralPath (Join-Path $retainedRelease "resources\daemon\ao.exe"))) {
		Fail "old junction or owned new release lost despite uncertain rollback"
	}
	# Restore only our disposable fixture's old junction for final checks.
	[IO.Directory]::Move($recovery, $current)
	if ((LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $altLauncher -Algorithm SHA256).Hash -ne $altHash) { Fail "fixture recovery failed" }
	Pass "uncertain rollback retained owned release and recovery junction"

	# Brackets are ordinary Windows filename characters, not wildcard
	# classes. A decoy matching the wildcard pattern must never be copied.
	$bracketHome = Join-Path $root "home[qa]"
	$bracketBundle = Join-Path $root "package[qa].zip"
	$bracketDecoy = Join-Path $root "packageq.zip"
	[IO.Directory]::CreateDirectory($bracketHome) | Out-Null
	[IO.File]::Copy($bundlePath, $bracketBundle, $false)
	[IO.File]::WriteAllText($bracketDecoy, "unrelated sentinel")
	$bracketEnv = @{
		USERPROFILE = $env:USERPROFILE
		HOME = $env:HOME
		AO_INSTALL_BIN_DIR = $env:AO_INSTALL_BIN_DIR
		AO_DATA_DIR = $env:AO_DATA_DIR
		AO_RUN_FILE = $env:AO_RUN_FILE
	}
	try {
		$env:USERPROFILE = $bracketHome
		$env:HOME = $bracketHome
		$env:AO_INSTALL_BIN_DIR = Join-Path $bracketHome "bin[qa]"
		$env:AO_DATA_DIR = Join-Path $bracketHome ".ao\data"
		$env:AO_RUN_FILE = Join-Path $bracketHome ".ao\running.json"
		$code = Invoke-Installer @("-Bundle", $bracketBundle, "-Sha256", $digest, "-NoPath")
		$bracketCurrent = Join-Path $bracketHome ".ao\host\current"
		$bracketLauncher = Join-Path $env:AO_INSTALL_BIN_DIR "ao.cmd"
		$bracketTarget = if (Test-Path -LiteralPath $bracketCurrent) { LinkTargetOf $bracketCurrent } else { $null }
		if ($code -ne 0 -or -not (Test-Path -LiteralPath $bracketLauncher) -or
			-not (Test-Path -LiteralPath (Join-Path $bracketCurrent "resources\daemon\ao.exe")) -or
			-not $bracketTarget -or [IO.Path]::GetDirectoryName($bracketTarget) -ine (Join-Path $bracketHome ".ao\host\releases") -or
			[IO.File]::ReadAllText($bracketDecoy) -cne "unrelated sentinel" -or
			(Get-FileHash -LiteralPath $bracketBundle -Algorithm SHA256).Hash.ToLowerInvariant() -ne $digest) {
			Fail "literal bracket profile/bundle install failed or touched wildcard decoy"
		}
	}
	finally {
		foreach ($name in $bracketEnv.Keys) {
			[Environment]::SetEnvironmentVariable($name, $bracketEnv[$name], "Process")
		}
	}
	if ((LinkTargetOf $current) -ne $second -or (Get-FileHash -LiteralPath $altLauncher -Algorithm SHA256).Hash -ne $altHash) { Fail "bracket fixture changed the prior profile" }
	Pass "literal bracket profile, bin and bundle install leaves wildcard decoy unchanged"

	if ((RawUserPath) -cne $pathBefore) { Fail "-NoPath changed the raw user PATH or its registry type" }
	Pass "-NoPath preserves the raw user PATH and registry type"
}
finally {
	foreach ($key in $saved.Keys) {
		if ($null -eq $saved[$key]) { Remove-Item -Path "env:$key" -ErrorAction SilentlyContinue }
		else { Set-Item -Path "env:$key" -Value $saved[$key] }
	}
	Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
}

#Requires -Version 5.1
<#
.SYNOPSIS
  Orchestrator CLI installer for Windows: the `ao` command and its daemon, no
  desktop app.

.DESCRIPTION
  Installs a local headless host package zip under %USERPROFILE%\.ao\host after
  checking its SHA-256, and writes ao.cmd into %USERPROFILE%\.local\bin. No
  administrator rights, nothing outside those two folders.

  Safe to re-run: each run installs the bundle next to the old one and points
  ~\.ao\host\current at it.

  Build the bundle on any machine with: cd frontend; npm run build:host
  (with frontend\dist-host holding a Windows daemon build).

.EXAMPLE
  .\install.ps1 -Bundle .\ao-host-windows-x64.zip -Sha256 <hex>

.EXAMPLE
  .\install.ps1 -Bundle .\ao-host-windows-x64.zip -Sha256 <hex> -NoPath
#>
[CmdletBinding()]
param(
	[Parameter(Mandatory = $true)]
	[string]$Bundle,
	[Parameter(Mandatory = $true)]
	[string]$Sha256,
	[switch]$NoPath,
	[switch]$Help
)

$ErrorActionPreference = "Stop"

if ($Help) {
	@"
Usage: install.ps1 -Bundle FILE -Sha256 HEX [-NoPath]
Installs a local Orchestrator CLI host package (ao) under %USERPROFILE%\.ao\host and writes ao.cmd to %USERPROFILE%\.local\bin.
For a headless local QA boot, use an isolated AO_DATA_DIR and AO_RUN_FILE and run ao daemon. This installer does not register a service.

  -Bundle FILE     a local ao-host-windows-<arch>.zip built with frontend `npm run build:host`
  -Sha256 HEX      refuse the bundle unless its SHA-256 matches
  -NoPath          leave the user PATH alone

Environment (optional):
  AO_INSTALL_BIN_DIR   where ao.cmd goes (default: %USERPROFILE%\.local\bin)
"@ | Write-Host
	exit 0
}

$HomeDir = if ($env:USERPROFILE) { $env:USERPROFILE } else { $HOME }
if (-not $HomeDir) { throw "USERPROFILE is not set, so there is nowhere to install ao." }
$HomeDir = [IO.Path]::GetFullPath($HomeDir)
$HostRoot = Join-Path $HomeDir ".ao\host"
$BinDir = if ($env:AO_INSTALL_BIN_DIR) { $env:AO_INSTALL_BIN_DIR } else { Join-Path $HomeDir ".local\bin" }
$binProvider = $null
$binDrive = $null
$BinDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BinDir, [ref]$binProvider, [ref]$binDrive)
if ($binProvider.Name -ne "FileSystem") { throw "AO_INSTALL_BIN_DIR must name a filesystem directory" }
$BinDir = [IO.Path]::GetFullPath($BinDir)
$Current = Join-Path $HostRoot "current"
$Marker = "rem Orchestrator CLI (written by install.ps1; safe to delete)"

function Say([string]$Message) { Write-Host "==> $Message" }
function Die([string]$Message) { Write-Host "error: $Message" -ForegroundColor Red; exit 1 }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
	"AMD64" { "x64" }
	"ARM64" { "arm64" }
	default {
		if ($env:PROCESSOR_ARCHITEW6432 -eq "AMD64") { "x64" }
		elseif ($env:PROCESSOR_ARCHITEW6432 -eq "ARM64") { "arm64" }
		else { Die "unsupported CPU: $($env:PROCESSOR_ARCHITECTURE) (supported: x64 and arm64)" }
	}
}
$asset = "ao-host-windows-$arch.zip"

function Get-Sha256([string]$Path) {
	(Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

# Never follow an existing reparse point when preparing installer-owned state.
function Assert-PlainDirectory([string]$Path) {
	# GetAttributes observes the reparse object itself, including a dangling
	# junction, rather than resolving its target. Access failures fail closed.
	try { $attributes = [IO.File]::GetAttributes($Path) }
	catch [System.IO.FileNotFoundException] { return }
	catch [System.IO.DirectoryNotFoundException] { return }
	if (-not ($attributes -band [IO.FileAttributes]::Directory) -or ($attributes -band [IO.FileAttributes]::ReparsePoint)) {
		throw "refusing non-directory or reparse point: $Path"
	}
}
function Assert-PlainDirectoryChain([string]$Path) {
	# Check root-first, even when the final directory is absent. Otherwise an
	# existing ancestor junction can redirect the first directory creation.
	$chain = @()
	$full = [IO.Path]::GetFullPath($Path)
	while ($full) {
		$chain = @($full) + $chain
		$parent = [IO.Directory]::GetParent($full)
		if (-not $parent) { break }
		$full = $parent.FullName
	}
	foreach ($directory in $chain) { Assert-PlainDirectory $directory }
}
function Get-OwnedCurrentTarget {
	$item = Get-Item -LiteralPath $Current -Force -ErrorAction SilentlyContinue
	if (-not $item) {
		# An inaccessible or dangling existing path is not a confirmed absence.
		try { [void][IO.File]::GetAttributes($Current) }
		catch [System.IO.FileNotFoundException] { return }
		catch [System.IO.DirectoryNotFoundException] { return }
		throw "current metadata is unavailable"
	}
	if (-not $item.PSIsContainer -or $item.LinkType -ne "Junction") {
		throw "refusing a current path that is not an installer junction: $Current"
	}
	$target = if ($item.PSObject.Properties["LinkTarget"]) { $item.LinkTarget } else { $item.Target }
	if (@($target).Count -ne 1 -or -not [IO.Path]::IsPathRooted([string]$target)) { throw "invalid current junction target" }
	$full = [IO.Path]::GetFullPath([string]$target).TrimEnd("\")
	$releases = [IO.Path]::GetFullPath((Join-Path $HostRoot "releases")).TrimEnd("\")
	if ([IO.Path]::GetDirectoryName($full) -ine $releases) { throw "current junction points outside installer releases" }
	Assert-PlainDirectoryChain (Join-Path $full "resources\daemon")
	$binary = Get-Item -LiteralPath (Join-Path $full "resources\daemon\ao.exe") -Force -ErrorAction SilentlyContinue
	if (-not $binary -or $binary.PSIsContainer -or ($binary.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw "current junction target is not an installed release" }
	return $full
}

# Prove the prior launcher bytes (or real absence) without following a
# reparse point. Reuse this check before cleanup and immediately before deletion.
function Assert-RestoredLauncher([string]$Launcher, [string]$PreviousLauncherHash) {
	Assert-PlainDirectoryChain ([IO.Path]::GetDirectoryName($Launcher))
	$launcherItem = Get-Item -LiteralPath $Launcher -Force -ErrorAction SilentlyContinue
	if ($PreviousLauncherHash) {
		if (-not $launcherItem -or $launcherItem.PSIsContainer -or ($launcherItem.Attributes -band [IO.FileAttributes]::ReparsePoint) -or -not (Select-String -LiteralPath $Launcher -SimpleMatch $Marker -Quiet) -or (Get-Sha256 $Launcher) -ne $PreviousLauncherHash) {
			throw "previous launcher was not restored"
		}
	} else {
		# GetAttributes distinguishes a dangling reparse point from absence.
		$launcherAbsent = $false
		try { [void][IO.File]::GetAttributes($Launcher) }
		catch [System.IO.FileNotFoundException] { $launcherAbsent = $true }
		catch [System.IO.DirectoryNotFoundException] { $launcherAbsent = $true }
		if (-not $launcherAbsent) { throw "launcher was not restored to absence" }
	}
}

# Remove only this invocation's new release, and only after both previous
# activation paths are verified restored. A unique marker is created with the
# directory; old releases are never candidates for this cleanup.
function Remove-OwnedFailedRelease([string]$Release, [string]$Owner, [string]$PreviousTarget, [string]$Launcher, [string]$PreviousLauncherHash) {
	try {
		$full = [IO.Path]::GetFullPath($Release).TrimEnd("\")
		$releases = [IO.Path]::GetFullPath((Join-Path $HostRoot "releases")).TrimEnd("\")
		if ([IO.Path]::GetDirectoryName($full) -ine $releases) { throw "release is outside installer storage" }
		Assert-PlainDirectoryChain $full
		$currentTarget = Get-OwnedCurrentTarget
		if (([string]$currentTarget) -ine $PreviousTarget -or $currentTarget -ieq $full) { throw "current was not restored" }
		Assert-RestoredLauncher $Launcher $PreviousLauncherHash
		$markerPath = Join-Path $full ".ao-install-owner"
		$markerAttrs = [IO.File]::GetAttributes($markerPath)
		if (($markerAttrs -band ([IO.FileAttributes]::Directory -bor [IO.FileAttributes]::ReparsePoint)) -or [IO.File]::ReadAllText($markerPath) -cne $Owner) {
			throw "release ownership marker is missing or different"
		}
		# Walk one level at a time; never recursively enumerate through a
		# reparse point. This protects foreign targets even inside our release.
		$pending = [System.Collections.Generic.Stack[string]]::new()
		$pending.Push($full)
		while ($pending.Count -gt 0) {
			$directory = $pending.Pop()
			Assert-PlainDirectoryChain $directory
			foreach ($entry in [IO.Directory]::EnumerateFileSystemEntries($directory)) {
				$attrs = [IO.File]::GetAttributes($entry)
				if ($attrs -band [IO.FileAttributes]::ReparsePoint) { throw "release contains a reparse point" }
				if ($attrs -band [IO.FileAttributes]::Directory) { $pending.Push($entry) }
			}
		}
		Assert-PlainDirectoryChain $full
		$markerAttrs = [IO.File]::GetAttributes($markerPath)
		if (($markerAttrs -band ([IO.FileAttributes]::Directory -bor [IO.FileAttributes]::ReparsePoint)) -or [IO.File]::ReadAllText($markerPath) -cne $Owner -or ([string](Get-OwnedCurrentTarget)) -ine $PreviousTarget) {
			throw "release ownership or current changed during cleanup"
		}
		Assert-RestoredLauncher $Launcher $PreviousLauncherHash
		[IO.Directory]::Delete($full, $true)
		return $true
	}
	catch {
		Write-Warning "failed installation release retained for inspection: $Release. $_"
		return $false
	}
}

# Validate both installer destinations before creating either one.
Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
Assert-PlainDirectoryChain $BinDir
New-Item -ItemType Directory -Force -Path $HostRoot | Out-Null
# Keep the lock file: removing it after release could race another installer.
$lockPath = Join-Path $HostRoot ".install.lock"
$lockItem = Get-Item -LiteralPath $lockPath -Force -ErrorAction SilentlyContinue
if ($lockItem -and ($lockItem.PSIsContainer -or ($lockItem.Attributes -band [IO.FileAttributes]::ReparsePoint))) { throw "invalid installer lock path" }
$lock = [IO.File]::Open($lockPath, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
$stage = Join-Path $HostRoot (".install." + [Guid]::NewGuid().ToString("N"))
$launcherStage = $null
$launcherBackup = $null
$keepStage = $false
$keepLauncherBackup = $false

try {
	$previousTarget = Get-OwnedCurrentTarget
	New-Item -ItemType Directory -Path $stage | Out-Null
	$archive = Join-Path $stage $asset
	if (-not (Test-Path -LiteralPath $Bundle)) { Die "bundle not found: $Bundle" }
	if ($Sha256 -notmatch "^[0-9a-fA-F]{64}$") { Die "-Sha256 must be a 64-character hex digest" }
	Copy-Item -LiteralPath $Bundle -Destination $archive
	Say "Installing local bundle $Bundle for windows-$arch"

	$actual = Get-Sha256 $archive
	if ($actual -ne $Sha256.ToLowerInvariant()) {
		Die "SHA-256 mismatch for $asset (expected $($Sha256.ToLowerInvariant()), got $actual)"
	}
	Say "Checksum OK ($actual)"

	$unpacked = Join-Path $stage "unpacked"
	Expand-Archive -LiteralPath $archive -DestinationPath $unpacked -Force
	$resources = Join-Path $unpacked "resources"
	foreach ($required in @("daemon\ao.exe", "acp-runtime\node\node.exe", "acp-runtime\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js")) {
		if (-not (Test-Path -LiteralPath (Join-Path $resources $required))) { Die "the package is incomplete: resources\$required is missing" }
	}
	$daemon = Join-Path $resources "daemon\ao.exe"
	# "ao version" emits best-effort CLI telemetry on the discovered daemon.
	# Never let package validation reach an existing installation or real profile.
	$probeEnv = @{
		AO_RUN_FILE = (Join-Path $stage "probe-running.json")
		AO_DATA_DIR = (Join-Path $stage "probe-data")
		AO_TELEMETRY_EVENTS = "off"
		AO_TELEMETRY_METRICS = "off"
		AO_TELEMETRY_REMOTE = "off"
	}
	$oldProbeEnv = @{}
	try {
		foreach ($name in $probeEnv.Keys) {
			$oldProbeEnv[$name] = [Environment]::GetEnvironmentVariable($name, "Process")
			[Environment]::SetEnvironmentVariable($name, $probeEnv[$name], "Process")
		}
		$reported = (& $daemon version) -split "\s+"
		$versionExit = $LASTEXITCODE
	}
	finally {
		foreach ($name in $oldProbeEnv.Keys) {
			[Environment]::SetEnvironmentVariable($name, $oldProbeEnv[$name], "Process")
		}
	}
	if ($versionExit -ne 0 -or -not $reported -or -not $reported[0] -or $reported[0] -notmatch "^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$") {
		Die "the bundled ao.exe did not report a valid version"
	}
	$newVersion = $reported[0]
	& (Join-Path $resources "acp-runtime\node\node.exe") --version | Out-Null
	if ($LASTEXITCODE -ne 0) { Die "the packaged Node runtime did not start (exit $LASTEXITCODE)" }

	# A foreign launcher is refused before anything active changes.
	$launcher = Join-Path $BinDir "ao.cmd"
	$oldLauncher = Get-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue
	if ($oldLauncher -and ($oldLauncher.PSIsContainer -or ($oldLauncher.Attributes -band [IO.FileAttributes]::ReparsePoint) -or -not (Select-String -LiteralPath $launcher -SimpleMatch $Marker -Quiet))) {
		Die "$launcher exists and was not written by install.ps1; move it away first"
	}

	# A validated managed current can be reinstalled even if its launcher
	# was deleted or the operator selected a different bin directory.

	# Record the exact prior launcher before publishing any release. A
	# failed hash or inaccessible prior file must leave active state untouched.
	$oldLauncherHash = if ($oldLauncher) { Get-Sha256 $launcher } else { $null }
	Assert-RestoredLauncher $launcher $oldLauncherHash
	$release = $null
	$releaseOwner = $null
	$releaseCreated = $false

	# Both junctions are in this install's unique stage, never a shared path.
	$next = Join-Path $stage "current.new"
	$old = Join-Path $stage "current.previous"
	$previousMoved = $false
	$newMoved = $false
	$launcherAttempted = $false
	$rollbackRestored = $false
	try {
		Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
		# Every install gets its own release folder, so a same-version reinstall keeps
		# the running installation until its replacement is complete.
		$release = Join-Path $HostRoot "releases\$newVersion"
		$copy = 1
		while (Get-Item -LiteralPath $release -Force -ErrorAction SilentlyContinue) {
			$copy++
			$release = Join-Path $HostRoot "releases\$newVersion-$copy"
		}
		New-Item -ItemType Directory -Path $release | Out-Null
		$releaseCreated = $true
		$releaseOwner = [Guid]::NewGuid().ToString("N")
		$ownerPath = Join-Path $release ".ao-install-owner"
		$ownerBytes = [Text.Encoding]::ASCII.GetBytes($releaseOwner)
		$ownerStream = [IO.File]::Open($ownerPath, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::None)
		try { $ownerStream.Write($ownerBytes, 0, $ownerBytes.Length) }
		finally { $ownerStream.Dispose() }
		Move-Item -LiteralPath $resources -Destination (Join-Path $release "resources")
		# Deterministic fixture at the former unguarded preparation boundary.
		if ($env:AO_INSTALL_TEST_FAIL_ACTIVATION -eq "prepare-launcher") { throw "forced launcher preparation failure (fixture)" }

		# Prepare a unique same-volume launcher file before touching current.
		Assert-PlainDirectoryChain $BinDir
		New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
		$launcherStage = Join-Path $BinDir (".ao.cmd." + [Guid]::NewGuid().ToString("N") + ".new")
		# cmd expands %NAME% inside the launcher, and the OEM code page is what it reads.
		$exe = (Join-Path $Current "resources\daemon\ao.exe").Replace("%", "%%")
		$encoding = [System.Text.Encoding]::GetEncoding([System.Globalization.CultureInfo]::CurrentCulture.TextInfo.OEMCodePage)
		[System.IO.File]::WriteAllLines($launcherStage, @("@echo off", $Marker, "`"$exe`" %*"), $encoding)
		$launcherHash = Get-Sha256 $launcherStage
		if ($oldLauncher) {
			$launcherBackup = Join-Path $BinDir (".ao.cmd." + [Guid]::NewGuid().ToString("N") + ".backup")
			[IO.File]::Copy($launcher, $launcherBackup, $false)
			if ((Get-Sha256 $launcherBackup) -ne $oldLauncherHash) { throw "launcher changed during backup" }
		}

		Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
		Assert-PlainDirectoryChain $BinDir
		New-Item -ItemType Junction -Path $next -Target $release | Out-Null
		if ((Get-OwnedCurrentTarget) -ine $previousTarget) { throw "current changed during installation" }
		Assert-RestoredLauncher $launcher $oldLauncherHash
		if ($previousTarget) {
			[IO.Directory]::Move($Current, $old)
			$previousMoved = $true
		}
		# Test seam for the actual activation boundary.
		if ($env:AO_INSTALL_TEST_FAIL_ACTIVATION) { throw "forced activation failure (AO_INSTALL_TEST_FAIL_ACTIVATION)" }
		[IO.Directory]::Move($next, $Current)
		$newMoved = $true
		# Publish the complete launcher atomically, on the same volume.
		$launcherAttempted = $true
		if ($oldLauncher) {
			if ((Get-Sha256 $launcher) -ne $oldLauncherHash) { throw "launcher changed during installation" }
			[IO.File]::Replace($launcherStage, $launcher, [NullString]::Value)
		} else {
			[IO.File]::Move($launcherStage, $launcher)
		}
	}
	catch {
		try {
			if ($newMoved) {
				if ((Get-OwnedCurrentTarget) -ine ([IO.Path]::GetFullPath($release))) { throw "current changed before rollback" }
				[IO.Directory]::Delete($Current)
			}
			if ($previousMoved) {
				# Exercise the conservative retention branch with the existing
				# explicit activation-failure fixture, never on a normal install.
				if ($env:AO_INSTALL_TEST_FAIL_ACTIVATION -eq "rollback") { throw "forced rollback failure (fixture)" }
				[IO.Directory]::Move($old, $Current)
			}
		}
		catch {
			$keepStage = $true
			$keepLauncherBackup = $true
			throw "installation failed and could not restore current; prior state preserved in $stage (launcher backup: $launcherBackup), release retained: $release : $_"
		}
		if ($launcherAttempted) {
			try {
				$actualLauncher = Get-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue
				if ($actualLauncher -and ($actualLauncher.PSIsContainer -or ($actualLauncher.Attributes -band [IO.FileAttributes]::ReparsePoint))) { throw "launcher is no longer an ordinary file" }
				$actualHash = if ($actualLauncher) { Get-Sha256 $launcher } else { $null }
				if ($oldLauncher -and $actualHash -ne $oldLauncherHash) {
					if (-not $actualLauncher) { [IO.File]::Move($launcherBackup, $launcher) }
					elseif ($actualHash -eq $launcherHash) { [IO.File]::Replace($launcherBackup, $launcher, [NullString]::Value) }
					else { throw "launcher changed outside installer" }
				}
				elseif (-not $oldLauncher -and $actualLauncher) {
					if ($actualHash -ne $launcherHash) { throw "foreign launcher appeared" }
					[IO.File]::Delete($launcher)
				}
			}
			catch {
				$keepLauncherBackup = $true
				throw "installation failed; current restored, launcher recovery requires attention (backup: $launcherBackup), release retained: $release : $_"
			}
		}
		# Both rollback paths completed. The finally block first unlinks
		# our staged junctions, then verifies old identities before cleanup.
		$rollbackRestored = $true
		throw
	}
	finally {
		# Directory.Delete without recursion unlinks only our own junctions.
		# Never recursively remove a stage still containing a recovery junction.
		foreach ($link in @($next, $old)) {
			$item = Get-Item -LiteralPath $link -Force -ErrorAction SilentlyContinue
			if (-not $item -and -not $keepStage) {
				try {
					[void][IO.File]::GetAttributes($link)
					$keepStage = $true
				}
				catch [System.IO.FileNotFoundException] { }
				catch [System.IO.DirectoryNotFoundException] { }
				catch { $keepStage = $true }
			}
			if ($item -and -not $keepStage) {
				if ($item.LinkType -ne "Junction") { $keepStage = $true }
				else {
					try {
						$target = if ($item.PSObject.Properties["LinkTarget"]) { $item.LinkTarget } else { $item.Target }
						$expected = if ($link -eq $next) { [IO.Path]::GetFullPath($release) } else { $previousTarget }
						if (@($target).Count -ne 1 -or [IO.Path]::GetFullPath([string]$target).TrimEnd("\") -ine $expected) {
							throw "staged junction ownership changed"
						}
						[IO.Directory]::Delete($link)
					}
					catch { $keepStage = $true; Write-Warning "installer cleanup deferred: $stage" }
				}
			}
		}
		if ($rollbackRestored -and $releaseCreated) {
			if ($keepStage) {
				$keepLauncherBackup = $true
				Write-Warning "failed installation release retained because staged junction cleanup was uncertain: $release"
			} else {
				if (-not (Remove-OwnedFailedRelease -Release $release -Owner $releaseOwner -PreviousTarget $previousTarget -Launcher $launcher -PreviousLauncherHash $oldLauncherHash)) {
					$keepLauncherBackup = $true
				}
			}
		}
	}

	# Read the raw user PATH: GetEnvironmentVariable expands %VAR% entries, and
	# writing them back would freeze them.
	$onPath = $false
	if (-not $NoPath) {
		try {
			$userPath = ""
			$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $false)
			if ($key) {
				$userPath = [string]$key.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
				$key.Close()
			}
			$onPath = $false
			if ($userPath) { $onPath = ($userPath.Split(";") | Where-Object { $_.TrimEnd("\") -ieq $BinDir.TrimEnd("\") }).Count -gt 0 }
			if (-not $onPath) {
				$joined = if ($userPath) { $userPath.TrimEnd(";") + ";" + $BinDir } else { $BinDir }
				$write = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey("Environment", $true)
				# ExpandString keeps entries such as %JAVA_HOME%\bin expandable.
				$write.SetValue("Path", $joined, [Microsoft.Win32.RegistryValueKind]::ExpandString)
				$write.Close()
				$env:Path = $env:Path + ";" + $BinDir
				Say "Added $BinDir to your user PATH (open a new terminal to use it)"
			}
		}
		catch {
			Write-Warning "Orchestrator was installed but updating the user PATH failed. Use the launcher directly: $launcher. $_"
			$onPath = $false
		}
	}

	if ($NoPath) {
		Say "User PATH unchanged (-NoPath). Ensure $BinDir is on your PATH to run ao from anywhere."
	} elseif (-not $onPath) {
		Say "$BinDir is not on your PATH; add it to run ao from anywhere"
	}

	Say "Installed Orchestrator $newVersion in $release"
	if ($onPath) { Say "Next: ao daemon (foreground; no service registration)" } else { Say "Next: `"$launcher`" daemon (foreground; no service registration)" }
}
finally {
	try {
		if ($launcherStage -and (Test-Path -LiteralPath $launcherStage)) { Remove-Item -LiteralPath $launcherStage -Force -ErrorAction SilentlyContinue }
		if (-not $keepLauncherBackup -and $launcherBackup -and (Test-Path -LiteralPath $launcherBackup)) { Remove-Item -LiteralPath $launcherBackup -Force -ErrorAction SilentlyContinue }
		if (-not $keepStage -and (Test-Path -LiteralPath $stage)) { Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue }
	}
	finally { $lock.Dispose() }
}

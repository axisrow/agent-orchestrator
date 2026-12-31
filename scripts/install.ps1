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
$HostRoot = Join-Path $HomeDir ".ao\host"
$BinDir = if ($env:AO_INSTALL_BIN_DIR) { $env:AO_INSTALL_BIN_DIR } else { Join-Path $HomeDir ".local\bin" }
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
	(Get-FileHash -Path $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

New-Item -ItemType Directory -Force -Path $HostRoot | Out-Null
$stage = Join-Path $HostRoot (".install." + [Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $stage | Out-Null

try {
	$archive = Join-Path $stage $asset
	if (-not (Test-Path $Bundle)) { Die "bundle not found: $Bundle" }
	if ($Sha256 -notmatch "^[0-9a-fA-F]{64}$") { Die "-Sha256 must be a 64-character hex digest" }
	Copy-Item $Bundle $archive
	Say "Installing local bundle $Bundle for windows-$arch"

	$actual = Get-Sha256 $archive
	if ($actual -ne $Sha256.ToLowerInvariant()) {
		Die "SHA-256 mismatch for $asset (expected $($Sha256.ToLowerInvariant()), got $actual)"
	}
	Say "Checksum OK ($actual)"

	$unpacked = Join-Path $stage "unpacked"
	Expand-Archive -Path $archive -DestinationPath $unpacked -Force
	$resources = Join-Path $unpacked "resources"
	foreach ($required in @("daemon\ao.exe", "acp-runtime\node\node.exe", "acp-runtime\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js")) {
		if (-not (Test-Path (Join-Path $resources $required))) { Die "the package is incomplete: resources\$required is missing" }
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
	if ((Test-Path $launcher) -and -not (Select-String -Path $launcher -SimpleMatch $Marker -Quiet)) {
		Die "$launcher exists and was not written by install.ps1; move it away first"
	}

	# Every install gets its own release folder, so a same-version reinstall keeps
	# the running installation until its replacement is complete.
	$release = Join-Path $HostRoot "releases\$newVersion"
	$copy = 1
	while (Test-Path $release) {
		$copy++
		$release = Join-Path $HostRoot "releases\$newVersion-$copy"
	}
	New-Item -ItemType Directory -Force -Path $release | Out-Null
	Move-Item $resources (Join-Path $release "resources")

	# Build the new junction first, then swap it in: a failure leaves current working.
	$next = Join-Path $HostRoot ".current.new"
	if (Get-Item -LiteralPath $next -Force -ErrorAction SilentlyContinue) { [System.IO.Directory]::Delete($next) }
	New-Item -ItemType Junction -Path $next -Target $release | Out-Null
	$previous = Get-Item -LiteralPath $Current -Force -ErrorAction SilentlyContinue
	$previousTarget = if ($previous) { if ($previous.PSObject.Properties["LinkTarget"]) { $previous.LinkTarget } else { $previous.Target } } else { $null }
	if ($previous) { [System.IO.Directory]::Delete($Current) }
	try {
		# Test seam: install.test.ps1 sets this to prove a failed swap puts the
		# previous junction back instead of leaving current missing.
		if ($env:AO_INSTALL_TEST_FAIL_ACTIVATION) { throw "forced activation failure (AO_INSTALL_TEST_FAIL_ACTIVATION)" }
		Move-Item -LiteralPath $next -Destination $Current
	}
	catch {
		if ($previousTarget -and -not (Get-Item -LiteralPath $Current -Force -ErrorAction SilentlyContinue)) {
			New-Item -ItemType Junction -Path $Current -Target $previousTarget | Out-Null
		}
		throw
	}

	New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
	# cmd expands %NAME% inside the launcher, and the OEM code page is what it reads.
	$exe = (Join-Path $Current "resources\daemon\ao.exe").Replace("%", "%%")
	$encoding = [System.Text.Encoding]::GetEncoding([System.Globalization.CultureInfo]::CurrentCulture.TextInfo.OEMCodePage)
	[System.IO.File]::WriteAllLines($launcher, @("@echo off", $Marker, "`"$exe`" %*"), $encoding)

	# Read the raw user PATH: GetEnvironmentVariable expands %VAR% entries, and
	# writing them back would freeze them.
	$userPath = ""
	$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $false)
	if ($key) {
		$userPath = [string]$key.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
		$key.Close()
	}
	$onPath = $false
	if ($userPath) { $onPath = ($userPath.Split(";") | Where-Object { $_.TrimEnd("\") -ieq $BinDir.TrimEnd("\") }).Count -gt 0 }
	if (-not $onPath -and -not $NoPath) {
		$joined = if ($userPath) { $userPath.TrimEnd(";") + ";" + $BinDir } else { $BinDir }
		$write = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey("Environment", $true)
		# ExpandString keeps entries such as %JAVA_HOME%\bin expandable.
		$write.SetValue("Path", $joined, [Microsoft.Win32.RegistryValueKind]::ExpandString)
		$write.Close()
		$env:Path = $env:Path + ";" + $BinDir
		Say "Added $BinDir to your user PATH (open a new terminal to use it)"
	}
	elseif (-not $onPath) {
		Say "$BinDir is not on your PATH; add it to run ao from anywhere"
	}

	Say "Installed Orchestrator $newVersion in $release"
	if ($onPath) { Say "Next: ao daemon (foreground; no service registration)" } else { Say "Next: `"$launcher`" daemon (foreground; no service registration)" }
}
finally {
	if (Test-Path $stage) { Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue }
}

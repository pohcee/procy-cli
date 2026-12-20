# Installs procy.exe for the person who runs it, and WinFsp, the driver that drives need on Windows:
#
#   irm https://procy.sh/install-cli.ps1 | iex
#
# Only WinFsp needs an administrator. PROCY_INSTALL_FROM names a folder with the files of a release, to install without
# GitHub.

& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # the progress bar makes Windows PowerShell download very slowly
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $version = '@VERSION@'
    $winfspUrl = 'https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi'
    $winfspHash = '36CE01F9EEDBBE6842B7FB4BEDC79D7D4F71983E8ACEB6877B46A07B331C7E19'

    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    $file = switch ($arch) {
        'AMD64' { 'procy-windows-amd64.exe' }
        'ARM64' { 'procy-windows-arm64.exe' }
        default { throw "There is no procy.exe for this computer ($arch)." }
    }
    $temp = Join-Path ([IO.Path]::GetTempPath()) ('procy-' + [Guid]::NewGuid())
    New-Item -ItemType Directory $temp | Out-Null
    try {
        # The program.
        foreach ($name in $file, 'checksums.txt') {
            $to = Join-Path $temp $name
            if ($env:PROCY_INSTALL_FROM) {
                Copy-Item -LiteralPath (Join-Path $env:PROCY_INSTALL_FROM $name) $to
            } else {
                Invoke-WebRequest -UseBasicParsing "https://github.com/pohcee/procy-cli/releases/download/$version/$name" -OutFile $to
            }
        }
        $want = Get-Content -LiteralPath (Join-Path $temp 'checksums.txt') |
            ForEach-Object { $hash, $name = $_ -split '\s+\*?', 2; if ($name -eq $file) { $hash } }
        $got = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $temp $file)).Hash
        if (-not $want -or $got -ne $want) {
            throw "The download of procy.exe is damaged: its checksum isn't that of the release. Nothing was installed."
        }
        $folder = Join-Path $env:LOCALAPPDATA 'Programs\Procy'
        New-Item -ItemType Directory -Force $folder | Out-Null
        $program = Join-Path $folder 'procy.exe'
        Get-ChildItem -LiteralPath $folder -Filter 'procy-old-*.exe' | Remove-Item -Force -ErrorAction SilentlyContinue
        if (Test-Path -LiteralPath $program) {
            # It may be running, and then it can be renamed but not replaced.
            Move-Item -LiteralPath $program (Join-Path $folder ('procy-old-' + [Guid]::NewGuid() + '.exe'))
        }
        Copy-Item -LiteralPath (Join-Path $temp $file) $program
        Get-ChildItem -LiteralPath $folder -Filter 'procy-old-*.exe' | Remove-Item -Force -ErrorAction SilentlyContinue
        Write-Host "Installed $program ($(& $program version))"

        # The Path keeps its variables, such as %USERPROFILE%.
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        try {
            $path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
            if (($path -split ';') -notcontains $folder) {
                $key.SetValue('Path', ((@($path.TrimEnd(';'), $folder) | Where-Object { $_ }) -join ';'), 'ExpandString')
                # This tells other programs about it.
                [Environment]::SetEnvironmentVariable('PROCY_INSTALLED', '1', 'User')
                [Environment]::SetEnvironmentVariable('PROCY_INSTALLED', $null, 'User')
            }
        } finally { $key.Dispose() }
        if (($env:Path -split ';') -notcontains $folder) { $env:Path += ";$folder" }
        $first = (Get-Command procy.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
        if ($first -and $first -ne $program) {
            Write-Host "This computer has another procy, $first, which Windows finds first. If it is that of the Procy client, it is updated with the client."
        }

        # The driver. Versions before 2.2 have a known security hole (CVE-2026-7162).
        $installed = $null
        $key = [Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine', 'Registry32').OpenSubKey('SOFTWARE\WinFsp')
        if ($key) {
            $dll = Get-ChildItem -Path (Join-Path $key.GetValue('InstallDir') 'bin\winfsp-*.dll') -ErrorAction SilentlyContinue | Select-Object -First 1
            if ($dll) { $installed = [Version]::new($dll.VersionInfo.FileMajorPart, $dll.VersionInfo.FileMinorPart) }
            $key.Dispose()
        }
        if ($installed -ge [Version]'2.2') {
            Write-Host "WinFsp $installed is there."
        } else {
            Write-Host 'Installing the driver for drives, for which Windows asks for an administrator:'
            Write-Host 'WinFsp 2.2 - Windows File System Proxy, Copyright (C) Bill Zissimopoulos, https://github.com/winfsp/winfsp'
            $msi = Join-Path $temp 'winfsp.msi'
            try {
                Invoke-WebRequest -UseBasicParsing $winfspUrl -OutFile $msi
            } catch {
                throw "procy.exe is installed, but WinFsp couldn't be downloaded: $($_.Exception.Message) Run this again later, or install WinFsp 2.2 from https://winfsp.dev/rel/"
            }
            $signature = Get-AuthenticodeSignature -LiteralPath $msi
            if ((Get-FileHash -Algorithm SHA256 -LiteralPath $msi).Hash -ne $winfspHash -or $signature.Status -ne 'Valid' -or
                $signature.SignerCertificate.Subject -notlike 'CN=NAVIMATICS LLC,*') {
                throw 'The download of WinFsp is damaged. Install WinFsp 2.2 from https://winfsp.dev/rel/'
            }
            $process = Start-Process msiexec.exe -Verb RunAs -Wait -PassThru -ArgumentList '/i', "`"$msi`"", '/passive', '/norestart'
            switch ($process.ExitCode) {
                0 { Write-Host 'Installed WinFsp.' }
                3010 { Write-Host 'Installed WinFsp. Restart Windows before you map a drive.' }
                default { throw "WinFsp wasn't installed (msiexec: $_). Install WinFsp 2.2 from https://winfsp.dev/rel/ as an administrator." }
            }
        }
        Write-Host ''
        Write-Host 'Now sign in, and map a drive:'
        Write-Host '  procy login --host procy.example.com'
        Write-Host '  procy mount web-01:/var/www P:'
    } finally {
        Remove-Item -Recurse -Force -LiteralPath $temp -ErrorAction SilentlyContinue
    }
}

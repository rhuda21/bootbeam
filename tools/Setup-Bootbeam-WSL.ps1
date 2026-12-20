#requires -RunAsAdministrator
<#
.SYNOPSIS
  Lets QEMU/libvirt virtual machines inside WSL2 reach Bootbeam on Windows.

.DESCRIPTION
  Configures the Windows route and WSL Linux networking. Everything is
  detected by default: the WSL distribution (your default one), the Windows
  WSL adapter and its address (where Bootbeam listens), the WSL uplink
  interface and the libvirt network. Pass a parameter only to override a
  guess. Checks the WSL networking mode and offers to start or create the
  libvirt default network if its bridge is missing. Run it again after
  "wsl --shutdown" or a reboot, since the settings are runtime only.

.EXAMPLE
  .\Setup-Bootbeam-WSL.ps1

.EXAMPLE
  .\Setup-Bootbeam-WSL.ps1 -Distro Ubuntu-24.04 -BootbeamPort 8080

.EXAMPLE
  .\Setup-Bootbeam-WSL.ps1 -GuestIP 172.21.32.2
#>

[CmdletBinding()]
param(
    [string]$Distro = "",
    [string]$WslAdapterAlias = "",
    [string]$BootbeamHost = "",
    [int]$BootbeamPort = 8080,
    [string]$GuestIP = "",
    [string]$LibvirtNetwork = "",
    [string]$WslUplink = "",
    [string]$LibvirtBridge = "virbr0"
)

$ErrorActionPreference = "Stop"

function Invoke-Wsl {
    param(
        [string[]]$Arguments
    )

    & wsl.exe @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "WSL command failed: wsl.exe $($Arguments -join ' ')"
    }
}

function Invoke-WslRoot {
    param([string]$LinuxScript)

    $LinuxScript | & wsl.exe -d $Distro -u root -- bash -s

    if ($LASTEXITCODE -ne 0) {
        throw "WSL configuration failed (exit code $LASTEXITCODE)."
    }
}

function Get-WslValue {
    param([string]$Command)

    $result = & wsl.exe -d $Distro -u root -- bash -lc $Command

    if ($LASTEXITCODE -ne 0) {
        return $null
    }

    return ($result -join "`n").Trim()
}

Write-Host "== Bootbeam / WSL / libvirt network setup ==" -ForegroundColor Cyan

# ------------------------------------------------------------
# 1. Verify WSL distribution
# ------------------------------------------------------------

$distros = @(
    & wsl.exe --list --quiet 2>$null |
        ForEach-Object { ($_ -replace "`0", "").Trim() } |
        Where-Object { $_ }
)

if (-not $Distro -and $distros.Count -gt 0) {
    # The first entry of "wsl --list" is the default distribution.
    $Distro = $distros[0]
    Write-Host "Using the default WSL distribution: $Distro"
}

if ($LASTEXITCODE -ne 0 -or $distros -notcontains $Distro) {
    Write-Host "Available WSL distributions:" -ForegroundColor Yellow
    $distros | ForEach-Object { Write-Host "  $_" }
    throw "WSL distribution '$Distro' was not found."
}

# ------------------------------------------------------------
# 2. Check WSL networking mode
# ------------------------------------------------------------

Write-Host ""
Write-Host "[1/7] Checking WSL networking mode..." -ForegroundColor Cyan

$wslConfig = Join-Path $env:USERPROFILE ".wslconfig"
$networkingMode = $null

if (Test-Path $wslConfig) {
    $configLines = Get-Content $wslConfig

    $insideWslSection = $false

    foreach ($line in $configLines) {
        $trimmed = $line.Trim()

        if ($trimmed -match '^\[(.+)\]$') {
            $insideWslSection = ($Matches[1] -ieq "wsl2")
            continue
        }

        if ($insideWslSection -and
            $trimmed -match '^\s*networkingMode\s*=\s*([^\s#;]+)') {
            $networkingMode = $Matches[1].ToLowerInvariant()
        }
    }
}

if (-not $networkingMode) {
    $networkingMode = "nat"
    Write-Host "networkingMode is not explicitly configured; assuming WSL's default NAT mode." -ForegroundColor Yellow
} else {
    Write-Host "Configured WSL networking mode: $networkingMode"
}

if ($networkingMode -ne "nat") {
    throw @"
This setup requires WSL NAT networking.

Your .wslconfig specifies networkingMode=$networkingMode.

Change it to:
[wsl2]
networkingMode=nat

Then run 'wsl --shutdown' and rerun this script.
"@
}

Write-Host "WSL NAT mode check passed." -ForegroundColor Green

# ------------------------------------------------------------
# 3. Find Windows WSL adapter
# ------------------------------------------------------------

Write-Host ""
Write-Host "[2/7] Checking Windows WSL adapter..." -ForegroundColor Cyan

$adapter = $null

if ($WslAdapterAlias) {
    $adapter = Get-NetAdapter -Name $WslAdapterAlias -ErrorAction SilentlyContinue
}

if (-not $adapter) {
    $adapter = Get-NetAdapter |
        Where-Object {
            $_.Name -like "*WSL*" -and $_.Status -ne "Disabled"
        } |
        Select-Object -First 1
}

if (-not $adapter) {
    throw "Could not find the WSL virtual network adapter."
}

Write-Host "Using adapter: $($adapter.Name) (ifIndex $($adapter.ifIndex))"

if (-not $BootbeamHost) {
    $hostAddress = Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue |
        Select-Object -First 1

    if (-not $hostAddress) {
        throw "The WSL adapter has no IPv4 address. Start WSL once, or pass -BootbeamHost."
    }

    $BootbeamHost = $hostAddress.IPAddress
    Write-Host "Bootbeam host address (the adapter's address): $BootbeamHost"
}

if (-not $WslUplink) {
    $WslUplink = Get-WslValue "ip -4 route show default | awk '{print `$5; exit}'"

    if (-not $WslUplink) {
        $WslUplink = "eth0"
    }

    Write-Host "WSL uplink interface: $WslUplink"
}

if (-not $GuestIP) {
    # Same subnet as Bootbeam, the next address up (host .1 -> guest .2).
    $octets = $BootbeamHost.Split('.')
    $octets[3] = [string]([int]$octets[3] + 1)
    $GuestIP = $octets -join '.'
    Write-Host "Guest return address: $GuestIP (pass -GuestIP to change it)"
}

# ------------------------------------------------------------
# 4. Restore libvirt default network if necessary
# ------------------------------------------------------------

Write-Host ""
Write-Host "[3/7] Checking libvirt bridge..." -ForegroundColor Cyan

$bridgeCheck = Get-WslValue "ip link show '$LibvirtBridge' >/dev/null 2>&1 && echo EXISTS || echo MISSING"

if ($bridgeCheck -ne "EXISTS") {
    Write-Host "Bridge '$LibvirtBridge' does not exist." -ForegroundColor Yellow

    $virshAvailable = Get-WslValue "command -v virsh >/dev/null 2>&1 && echo YES || echo NO"

    if ($virshAvailable -ne "YES") {
        throw "virsh is unavailable in WSL. Install/configure libvirt before continuing."
    }

    $networkExists = Get-WslValue "virsh net-info default >/dev/null 2>&1 && echo YES || echo NO"

    if ($networkExists -eq "YES") {
        $answer = Read-Host "The libvirt default network exists but its bridge is missing. Start it now? (Y/N)"

        if ($answer -notmatch '^(Y|YES)$') {
            throw "Libvirt network startup cancelled."
        }

        Write-Host "Starting libvirt default network..."

        Invoke-Wsl -Arguments @(
            "-d", $Distro, "-u", "root", "--",
            "virsh", "net-start", "default"
        )
    }
    else {
        $answer = Read-Host "The libvirt default network does not exist. Create it now? (Y/N)"

        if ($answer -notmatch '^(Y|YES)$') {
            throw "Libvirt network creation cancelled."
        }

        $createNetwork = @'
set -Eeuo pipefail

if ! command -v virsh >/dev/null 2>&1; then
    echo "virsh is not installed." >&2
    exit 1
fi

xml="$(mktemp)"
trap 'rm -f "$xml"' EXIT

cat > "$xml" <<'XML'
<network>
  <name>default</name>
  <forward mode="nat"/>
  <bridge name="virbr0" stp="on" delay="0"/>
  <ip address="192.168.122.1" netmask="255.255.255.0"/>
</network>
XML

virsh net-define "$xml"
virsh net-autostart default
virsh net-start default

echo "Libvirt default network created and started."
'@

        $createNetwork | & wsl.exe -d $Distro -u root -- bash -s

        if ($LASTEXITCODE -ne 0) {
            throw "Could not create/start the libvirt default network."
        }
    }
}

# Libvirt network range, read from the bridge unless given.
if (-not $LibvirtNetwork) {
    $LibvirtNetwork = Get-WslValue "ip -4 route show dev '$LibvirtBridge' proto kernel scope link | awk '{print `$1; exit}'"

    if (-not $LibvirtNetwork) {
        $LibvirtNetwork = "192.168.122.0/24"
    }

    Write-Host "Libvirt network: $LibvirtNetwork"
}

# Verify bridge now exists.
$bridgeCheck = Get-WslValue "ip link show '$LibvirtBridge' >/dev/null 2>&1 && echo EXISTS || echo MISSING"

if ($bridgeCheck -ne "EXISTS") {
    throw "Libvirt bridge '$LibvirtBridge' is still missing."
}

Write-Host "Libvirt bridge '$LibvirtBridge' exists." -ForegroundColor Green

# ------------------------------------------------------------
# 5. Install Windows route
# ------------------------------------------------------------

Write-Host ""
Write-Host "[4/7] Checking Windows route..." -ForegroundColor Cyan

$route = Get-NetRoute `
    -DestinationPrefix $LibvirtNetwork `
    -InterfaceIndex $adapter.ifIndex `
    -ErrorAction SilentlyContinue |
    Where-Object { $_.PolicyStore -eq "ActiveStore" } |
    Select-Object -First 1

if (-not $route) {
    New-NetRoute `
        -DestinationPrefix $LibvirtNetwork `
        -InterfaceIndex $adapter.ifIndex `
        -NextHop "0.0.0.0" `
        -PolicyStore ActiveStore | Out-Null

    Write-Host "Added Windows route: $LibvirtNetwork"
}
else {
    Write-Host "Windows route already exists."
}

# ------------------------------------------------------------
# 6. Linux-side networking
# ------------------------------------------------------------

$linux = @'
set -Eeuo pipefail

BOOTBEAM_HOST="__BOOTBEAM_HOST__"
BOOTBEAM_PORT="__BOOTBEAM_PORT__"
GUEST_IP="__GUEST_IP__"
LIBVIRT_NET="__LIBVIRT_NET__"
WAN_IF="__WAN_IF__"
VM_IF="__VM_IF__"

for cmd in ip sysctl iptables; do
    command -v "$cmd" >/dev/null ||
        { echo "Missing Linux command: $cmd" >&2; exit 1; }
done

ip link show "$WAN_IF" >/dev/null 2>&1 ||
    { echo "Missing WSL interface: $WAN_IF" >&2; exit 1; }

ip link show "$VM_IF" >/dev/null 2>&1 ||
    { echo "Missing libvirt bridge: $VM_IF" >&2; exit 1; }

echo "[5/7] Enabling IPv4 forwarding and proxy ARP..."

sysctl -w net.ipv4.ip_forward=1 >/dev/null
sysctl -w "net.ipv4.conf.${VM_IF}.proxy_arp=1" >/dev/null

echo "Restoring guest return route..."

ip route replace "${GUEST_IP}/32" dev "$VM_IF"

echo "Restoring NAT to Bootbeam..."

iptables -t nat -C POSTROUTING \
    -s "$LIBVIRT_NET" \
    -o "$WAN_IF" \
    -d "$BOOTBEAM_HOST" \
    -j MASQUERADE 2>/dev/null ||
iptables -t nat -A POSTROUTING \
    -s "$LIBVIRT_NET" \
    -o "$WAN_IF" \
    -d "$BOOTBEAM_HOST" \
    -j MASQUERADE

echo "[6/7] Restoring unrestricted forwarding rules..."

# All protocols and ports from libvirt guests to Bootbeam.
iptables -C FORWARD \
    -i "$VM_IF" -o "$WAN_IF" \
    -s "$LIBVIRT_NET" -d "$BOOTBEAM_HOST" \
    -j ACCEPT 2>/dev/null ||
iptables -I FORWARD 1 \
    -i "$VM_IF" -o "$WAN_IF" \
    -s "$LIBVIRT_NET" -d "$BOOTBEAM_HOST" \
    -j ACCEPT

# All protocols and ports from Bootbeam back to libvirt guests.
iptables -C FORWARD \
    -i "$WAN_IF" -o "$VM_IF" \
    -s "$BOOTBEAM_HOST" -d "$LIBVIRT_NET" \
    -j ACCEPT 2>/dev/null ||
iptables -I FORWARD 1 \
    -i "$WAN_IF" -o "$VM_IF" \
    -s "$BOOTBEAM_HOST" -d "$LIBVIRT_NET" \
    -j ACCEPT

echo "Unrestricted Bootbeam forwarding configured."

echo "Configuring DHCP relay if installed..."

if command -v dhcrelay >/dev/null 2>&1 ||
   systemctl list-unit-files isc-dhcp-relay.service 2>/dev/null |
       grep -q isc-dhcp-relay; then

    cat > /etc/default/isc-dhcp-relay <<EOF
SERVERS="$BOOTBEAM_HOST"
INTERFACES=""
OPTIONS="-iu $WAN_IF -id $VM_IF"
EOF

    systemctl restart isc-dhcp-relay 2>/dev/null ||
        systemctl start isc-dhcp-relay

    echo "DHCP relay configured."
else
    echo "isc-dhcp-relay not installed; skipping."
fi

echo "[7/7] Verifying networking..."

echo
echo "Bridge:"
ip -brief address show "$VM_IF"

echo
echo "Guest route:"
ip route get "$GUEST_IP"

echo
echo "Forwarding rules:"
iptables -vnL FORWARD

echo
echo "Bootbeam HTTP check:"

if command -v curl >/dev/null 2>&1; then
    curl --connect-timeout 4 -sS -o /dev/null \
        -w "HTTP %{http_code}\n" \
        "http://${BOOTBEAM_HOST}:${BOOTBEAM_PORT}/boot.ipxe"
else
    echo "curl not installed; skipped."
fi
'@

$replacements = @{
    "__BOOTBEAM_HOST__" = $BootbeamHost
    "__BOOTBEAM_PORT__" = [string]$BootbeamPort
    "__GUEST_IP__" = $GuestIP
    "__LIBVIRT_NET__" = $LibvirtNetwork
    "__WAN_IF__" = $WslUplink
    "__VM_IF__" = $LibvirtBridge
}

foreach ($key in $replacements.Keys) {
    $linux = $linux.Replace($key, $replacements[$key])
}

Write-Host ""
Write-Host "Applying Linux-side configuration in WSL '$Distro'..." -ForegroundColor Cyan

Invoke-WslRoot -LinuxScript $linux

Write-Host ""
Write-Host "Bootbeam networking setup completed." -ForegroundColor Green
Write-Host "WSL mode: NAT"
Write-Host "Libvirt bridge: $LibvirtBridge"
Write-Host "Bootbeam host: $BootbeamHost"
Write-Host "Forwarding: all protocols and ports between guest subnet and Bootbeam host."
Write-Host ""
Write-Host "Runtime networking settings may need to be reapplied after WSL restarts."

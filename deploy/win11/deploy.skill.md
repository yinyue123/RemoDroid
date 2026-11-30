---
name: win11-unattended-deploy
description: 将 Windows 11 主机部署为完整的无托管主机（Tailscale + SSH 免密 + RDP + 开机免密进桌面 + RemoDroid 未登录自启 + 16code-agent / 16code-agent-sz 系统服务），并提供全量验收与排障步骤。
---

# Windows 11 无托管主机部署指南

本 Skill 用于将一台 Windows 11 Pro 实体机配置为**真正可无人值守重启的无托管主机**：即使重启后无人登录桌面，所有核心远控与代理服务均作为 Windows 系统服务在开机阶段自动拉起，并在崩溃时自动重启。

## 目标架构（6 大核心服务）

| 服务名 | 启动方式 | 运行账号 | 职责 |
|---|---|---|---|
| `Tailscale` | `Auto` | `LocalSystem` | 内网穿透 / 组网 |
| `sshd` | `Auto` | `LocalSystem` | OpenSSH 远程命令行（TCP 22，公钥免密，默认 PowerShell） |
| `TermService` | `Auto` | `NetworkService` | 原生 RDP 远程桌面（TCP/UDP 3389） |
| `RemoDroidInput` | `Auto` | `LocalSystem` | 未登录安全桌面抓屏与输入，开机未登录自动拉起 `remodroid-desktopd.exe`；登录后由托盘无缝接管 |
| `16code-agent` | `Auto` | `.\<USER>` | 16code HK 代理服务（开机未登录即在线，崩溃自动重启） |
| `16code-agent-sz` | `Auto` | `.\<USER>` | 16code SZ 代理服务（开机未登录即在线，崩溃自动重启） |

---

## 前置条件

1. **系统版本**：Windows 11 Pro / Enterprise（Home 版不含原生 RDP 服务端）。
2. **本地管理员账号**：例如 `yinyue`，需处于 `Administrators` 和 `Remote Desktop Users` 组。
3. **本地密码**：必须为该账号设置非空本地密码（RDP 与 Windows Service 均不允许空密码，也不接受 Windows Hello PIN）。
4. **Tailscale 已安装并加入网络**（记录该机 Tailscale IP，如 `<WIN_IP>`）。

---

## 步骤一：部署 OpenSSH Server 与免密登录

> [!TIP]
> 避免使用 `Add-WindowsCapability`（经常卡死在 Windows Update），直接用微软官方 Win32-OpenSSH MSI 静默安装。

在 Win11 **管理员 PowerShell** 中执行：

```powershell
# 1. 如未安装 sshd，从 GitHub 下载 Win32-OpenSSH MSI 静默安装
if (-not (Get-Service sshd -ErrorAction SilentlyContinue)) {
    $msi = Join-Path $env:TEMP 'OpenSSH.msi'
    Invoke-WebRequest -UseBasicParsing `
        -Uri 'https://github.com/PowerShell/Win32-OpenSSH/releases/download/v9.8.1.0p1-Preview/OpenSSH-Win64-v9.8.1.0.msi' `
        -OutFile $msi
    Start-Process msiexec -Wait -ArgumentList '/i', "`"$msi`"", 'ADDLOCAL=Server', '/qn'
}

# 2. 启动并设为开机自启，默认 Shell 设为 PowerShell
Set-Service -Name sshd -StartupType Automatic
Start-Service sshd
New-Item -Path 'HKLM:\SOFTWARE\OpenSSH' -Force | Out-Null
New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell `
    -Value 'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' `
    -PropertyType String -Force | Out-Null

# 3. 放行 TCP 22 防火墙
if (-not (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -DisplayName 'OpenSSH Server (sshd)' `
        -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 -Profile Any | Out-Null
}
```

### 配置管理员账号公钥免密

Windows OpenSSH 对**管理员组成员**只读取 `C:\ProgramData\ssh\administrators_authorized_keys`（不读 `~/.ssh/authorized_keys`），且要求严格 ACL：

```powershell
$pubKey = '<你的公钥内容 ssh-ed25519 / ssh-rsa ...>'
$authFile = 'C:\ProgramData\ssh\administrators_authorized_keys'
New-Item -ItemType Directory -Path 'C:\ProgramData\ssh' -Force | Out-Null
Set-Content -Path $authFile -Value $pubKey -Encoding ascii
icacls.exe $authFile /inheritance:r /grant "Administrators:F" /grant "SYSTEM:F"
```

### Mac / 控制端 SSH 别名（`~/.ssh/config`）

如果控制端未直连 Tailscale，可通过网关（如 `f50`）跳板：

```sshconfig
Host win11
  HostName <WIN_TAILSCALE_IP>
  User <WIN_USER>
  ProxyJump root@<JUMP_HOST_IP>
```

验证：`ssh win11 "whoami; hostname"`。后续所有步骤均可通过 `ssh win11` 远程执行，无需再碰 Win11 实体屏。

---

## 步骤二：开启 RDP 远程桌面与开机免密进桌面

### 2.1 开启 RDP 与防火墙

> [!NOTE]
> 不要依赖 `Enable-NetFirewallRule -DisplayGroup "Remote Desktop"`，中文版 Windows 规则组名不同；直接按端口新建规则最稳妥。

```powershell
Set-ItemProperty -Path 'HKLM:\System\CurrentControlSet\Control\Terminal Server' -Name 'fDenyTSConnections' -Value 0
Set-ItemProperty -Path 'HKLM:\System\CurrentControlSet\Control\Terminal Server\WinStations\RDP-Tcp' -Name 'UserAuthentication' -Value 1 -ErrorAction SilentlyContinue
Set-Service -Name TermService -StartupType Automatic
Start-Service TermService

if (-not (Get-NetFirewallRule -Name 'RD-Allow-RDP-TCP' -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -Name 'RD-Allow-RDP-TCP' -DisplayName 'Remote Desktop (TCP-In)' `
        -Direction Inbound -Protocol TCP -Action Allow -LocalPort 3389 -Profile Any | Out-Null
}
if (-not (Get-NetFirewallRule -Name 'RD-Allow-RDP-UDP' -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -Name 'RD-Allow-RDP-UDP' -DisplayName 'Remote Desktop (UDP-In)' `
        -Direction Inbound -Protocol UDP -Action Allow -LocalPort 3389 -Profile Any | Out-Null
}
```

### 2.2 设置本地密码 + 开机免密自动进桌面（密码仅用于远程）

```powershell
$user = '<WIN_USER>'
$pass = '<WIN_PASSWORD>'

# 1. 设置本地账号密码（用单引号防特殊字符被转义）
Set-LocalUser -Name $user -Password (ConvertTo-SecureString $pass -AsPlainText -Force)

# 2. 开启 AutoAdminLogon：重启直接自动登录进桌面，不弹密码框
$wl = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon'
Set-ItemProperty -Path $wl -Name AutoAdminLogon    -Value '1'               -Type String
Set-ItemProperty -Path $wl -Name DefaultUserName   -Value $user             -Type String
Set-ItemProperty -Path $wl -Name DefaultPassword   -Value $pass             -Type String
Set-ItemProperty -Path $wl -Name DefaultDomainName -Value $env:COMPUTERNAME -Type String

# 3. 关闭 Windows Hello-only 拦截，防止系统忽略 AutoAdminLogon
$pl = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\PasswordLess\Device'
if (Test-Path $pl) {
    Set-ItemProperty -Path $pl -Name DevicePasswordLessBuildVersion -Value 0 -Type DWord
}
```

### 2.3 Mac 侧 RDP 连接方式

- 若 Mac 在 Tailscale 网内：Windows App 直接连 `<WIN_TAILSCALE_IP>:3389`，用户名 `<WIN_USER>`，密码 `<WIN_PASSWORD>`。
- 若 Mac 需经跳板机转发：
  ```bash
  ssh -o ServerAliveInterval=30 -o ExitOnForwardFailure=yes -L 127.0.0.1:13389:<WIN_TAILSCALE_IP>:3389 root@<JUMP_HOST_IP> -N
  ```
  然后 Windows App 连 `127.0.0.1:13389`（注意不要误连跳板机 IP）。

---

## 步骤三：部署 RemoDroid 未登录开机自启

1. 使用最新 Windows 安装包（包含 `RemoDroidInput` 登录前服务支持，参考 `deploy/update_windows.bat`）安装并更新 `RemoDroid.exe`、`remodroid-desktopd.exe` 与 `remodroid-input.exe`。
2. 以管理员权限启动一次 `RemoDroid.exe`，完成配对并在托盘菜单开启 **开机自启**：
   - 自动写入 `HKLM\Software\RemoDroid`：`AgentExe` 与 `AgentConf`；
   - 自动注册登录计划任务 `\RemoDroid`（`RunLevel: Highest`，参数 `--background`）。
3. 运行机制：
   - **开机未登录时**：`RemoDroidInput`（`LocalSystem` / `Auto`）检测到控制台会话未登录，在 `winsta0\winlogon` 自动拉起 `remodroid-desktopd.exe` 与输入/抓屏辅助进程；
   - **用户登录后**：计划任务拉起托盘 `RemoDroid.exe` 并持有 `Global\RemoDroidTray` 互斥锁，服务自动退出登录前进程，完成无缝交接。

---

## 步骤四：将 `code-agent` 与 `code-agent-sz` 安装为 Windows 系统服务

> [!IMPORTANT]
> 1. 两个 `code-agent` 必须先通过托盘登录过，各自 `state\device.json` 存在且已绑定服务器；
> 2. 二进制必须是支持 `service` 子命令的版本（2026-11-26 之后构建）。老版本不支持 `service` 子命令，启动服务时会卡 30s 报 Event 7009 超时。`code-agent` 与 `code-agent-sz` 使用同一套可执行文件，仅通过各自目录的 `config_path.ini` 和 `state\agent.ini` 区分实例。

通过 `ssh win11` 执行以下 PowerShell 脚本（自动授予 `SeServiceLogonRight`、校验凭据、创建/更新两个服务、配置崩溃重启与非提权启停 ACL，并接管连接）：

```powershell
$ErrorActionPreference = 'Stop'

Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Security.Principal;
namespace Code16 {
  public static class Lsa {
    [StructLayout(LayoutKind.Sequential)]
    struct LSA_UNICODE_STRING { public ushort Length; public ushort MaximumLength; public IntPtr Buffer; }
    [StructLayout(LayoutKind.Sequential)]
    struct LSA_OBJECT_ATTRIBUTES { public int Length; public IntPtr RootDirectory; public IntPtr ObjectName; public uint Attributes; public IntPtr SecurityDescriptor; public IntPtr SecurityQualityOfService; }
    [DllImport("advapi32.dll")] static extern uint LsaOpenPolicy(IntPtr systemName, ref LSA_OBJECT_ATTRIBUTES attrs, uint access, out IntPtr policy);
    [DllImport("advapi32.dll")] static extern uint LsaAddAccountRights(IntPtr policy, byte[] sid, LSA_UNICODE_STRING[] rights, uint count);
    [DllImport("advapi32.dll")] static extern uint LsaClose(IntPtr policy);
    [DllImport("advapi32.dll")] static extern int LsaNtStatusToWinError(uint status);
    [DllImport("advapi32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
    static extern bool LogonUser(string user, string domain, string password, int type, int provider, out IntPtr token);
    [DllImport("kernel32.dll")] static extern bool CloseHandle(IntPtr h);

    public static void GrantServiceLogon(string sidString) {
      var sid = new SecurityIdentifier(sidString);
      var raw = new byte[sid.BinaryLength];
      sid.GetBinaryForm(raw, 0);
      var attrs = new LSA_OBJECT_ATTRIBUTES();
      IntPtr policy;
      uint st = LsaOpenPolicy(IntPtr.Zero, ref attrs, 0x10 | 0x800, out policy);
      if (st != 0) throw new Win32Exception(LsaNtStatusToWinError(st));
      const string right = "SeServiceLogonRight";
      var us = new LSA_UNICODE_STRING();
      us.Buffer = Marshal.StringToHGlobalUni(right);
      us.Length = (ushort)(right.Length * 2);
      us.MaximumLength = (ushort)((right.Length + 1) * 2);
      try {
        st = LsaAddAccountRights(policy, raw, new LSA_UNICODE_STRING[] { us }, 1);
        if (st != 0) throw new Win32Exception(LsaNtStatusToWinError(st));
      } finally {
        Marshal.FreeHGlobal(us.Buffer);
        LsaClose(policy);
      }
    }

    public static int CheckServiceLogon(string user, string domain, string password) {
      IntPtr token;
      if (LogonUser(user, string.IsNullOrEmpty(domain) ? "." : domain, password, 5, 0, out token)) {
        CloseHandle(token);
        return 0;
      }
      return Marshal.GetLastWin32Error();
    }
  }
}
'@

$me = [Security.Principal.WindowsIdentity]::GetCurrent()
$account = $me.Name
$sid = $me.User.Value
$passPlain = '<WIN_PASSWORD>'
$secPass = ConvertTo-SecureString $passPlain -AsPlainText -Force
$cred = New-Object System.Management.Automation.PSCredential($account, $secPass)

[Code16.Lsa]::GrantServiceLogon($sid)
$rc = [Code16.Lsa]::CheckServiceLogon($env:USERNAME, $env:COMPUTERNAME, $passPlain)
if ($rc -ne 0) { throw "CheckServiceLogon failed with Win32 error $rc" }

function Install-OneSvc($svcName, $displayName, $exe, $procName, $stateDir) {
  $bin = "`"$exe`" service"
  $existing = Get-CimInstance Win32_Service -Filter "Name='$svcName'" -ErrorAction SilentlyContinue
  if ($existing) {
    Stop-Service -Name $svcName -Force -ErrorAction SilentlyContinue
    $r = Invoke-CimMethod -InputObject $existing -MethodName Change -Arguments @{
      PathName = $bin; StartName = $account; StartPassword = $passPlain; StartMode = 'Automatic'
    }
    if ($r.ReturnValue -ne 0) { throw "Change $svcName failed: $($r.ReturnValue)" }
  } else {
    New-Service -Name $svcName -BinaryPathName $bin -DisplayName $displayName `
      -Description "Keeps this computer connected to $displayName before anyone signs in." `
      -StartupType Automatic -Credential $cred | Out-Null
  }

  # 崩溃 / 自升级退出后自动重启
  sc.exe failure $svcName reset= 86400 actions= restart/5000/restart/10000/restart/60000 | Out-Null
  sc.exe failureflag $svcName 1 | Out-Null

  # 允许当前用户非提权启停自身服务（供自动升级使用）
  $sddl = (sc.exe sdshow $svcName | Where-Object { $_ -match '^D:' }) -join ''
  $ace = "(A;;RPWPLCLORC;;;$sid)"
  if ($sddl -and -not $sddl.Contains($ace)) {
    $i = $sddl.IndexOf('S:')
    $new = if ($i -ge 0) { $sddl.Insert($i, $ace) } else { $sddl + $ace }
    sc.exe sdset $svcName $new | Out-Null
  }

  Start-Service -Name $svcName
  $svcPid = (Get-CimInstance Win32_Service -Filter "Name='$svcName'").ProcessId
  # 停掉旧的用户态托盘进程，让服务立即接管 link lock
  Get-Process -Name $procName -ErrorAction SilentlyContinue | Where-Object { $_.Id -ne $svcPid } | Stop-Process -Force -ErrorAction SilentlyContinue

  $statePath = Join-Path $stateDir 'agent-state.json'
  $ok = $false; $st = $null
  for ($i = 0; $i -lt 15 -and -not $ok; $i++) {
    Start-Sleep -Seconds 2
    try { $st = Get-Content -Raw -LiteralPath $statePath | ConvertFrom-Json } catch { $st = $null }
    $ok = $st -and $st.mode -eq 'service' -and $st.pid -eq $svcPid -and $st.status -eq 2
  }
  Write-Host "$svcName -> PID=$svcPid connected=$ok state=$($st | ConvertTo-Json -Compress)"
}

$base = Join-Path $env:LOCALAPPDATA '16code'
Install-OneSvc '16code-agent'    '16code Agent (HK)' "$base\code-agent\code-agent.exe"       'code-agent'    "$base\code-agent\state"
Install-OneSvc '16code-agent-sz' '16code Agent (SZ)' "$base\code-agent-sz\code-agent-sz.exe" 'code-agent-sz' "$base\code-agent-sz\state"
```

---

## 步骤五：全量验收命令

在控制端运行一条命令即可验证整台无托管主机的所有关键状态：

```bash
ssh win11 "
Write-Host '=== 1. Core Services ==='
Get-CimInstance Win32_Service | Where-Object { \$_.Name -in @('Tailscale','sshd','TermService','RemoDroidInput','16code-agent','16code-agent-sz') } | Select-Object Name, State, StartMode, StartName, ProcessId | Format-Table -AutoSize

Write-Host '=== 2. Listening Ports (22, 3389) ==='
netstat -ano | Select-String ':22 |:3389 ' | Select-String 'LISTENING'

Write-Host '=== 3. Firewall Rules ==='
Get-NetFirewallRule -Name 'OpenSSH*','RD-Allow-RDP-*' -ErrorAction SilentlyContinue | Format-Table Name, Enabled, Direction, Action -AutoSize

Write-Host '=== 4. RemoDroid Pre-Login & Task ==='
Get-ItemProperty 'HKLM:\Software\RemoDroid' -ErrorAction SilentlyContinue | Select-Object AgentExe, AgentConf
Get-ScheduledTask -TaskName RemoDroid -ErrorAction SilentlyContinue | Select-Object TaskName, State

Write-Host '=== 5. AutoAdminLogon ==='
Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon' -Name AutoAdminLogon, DefaultUserName, DefaultDomainName | Select-Object AutoAdminLogon, DefaultUserName, DefaultDomainName

Write-Host '=== 6. 16code Service Link State ==='
Get-Content \"\$env:LOCALAPPDATA\16code\code-agent\state\agent-state.json\"
Get-Content \"\$env:LOCALAPPDATA\16code\code-agent-sz\state\agent-state.json\"
"
```

**验收通过标准**：
1. 6 个核心服务全部为 `Running` + `Auto`；
2. `0.0.0.0:22` 与 `0.0.0.0:3389` 处于 `LISTENING`，对应防火墙规则均为 `Enabled=True`；
3. `HKLM\Software\RemoDroid` 指向正确的 `remodroid-desktopd.exe` 和 `desktop.ini`，计划任务 `RemoDroid` 为 `Ready`；
4. `AutoAdminLogon = 1`；
5. 两个 `agent-state.json` 均为 `"mode":"service","status":2` 且 `pid` 与服务进程一致。

---

## 常见排障与维护注意事项

- **RDP 报 `The Credentials Did Not Work`**：检查 Win11 安全日志 Event ID `4625`：
  - `SubStatus=0xC000006A`：密码不对（最常见原因是输成了 Windows Hello PIN，或账号原本为空密码）。
- **服务安装报 Win32 错误 `1326` / `1385`**：
  - `1326`：账号或密码错误；
  - `1385`：缺少 `SeServiceLogonRight`（Log on as a service）权限。
- **`Start-Service` 报 Event `7009`（30s 超时）**：
  - 对应 `code-agent.exe` 为不支持 `service` 子命令的旧版本，替换为新版二进制后重启服务即可。
- **修改 Windows 登录密码后**：
  - 必须同步更新 3 处密码：`16code-agent` 服务登录密码、`16code-agent-sz` 服务登录密码、`HKLM\...\Winlogon\DefaultPassword`（否则服务启动会报 1069，开机自动登录会失效）。

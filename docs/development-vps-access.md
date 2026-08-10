# 开发 VPS 临时 SSH 访问

> 公开仓库脱敏版：本文件中的主机、域名、用户、路径和指纹均为示例值，不能用于真实生产登录或发布。

> 更新：2026-07-31  
> 用途：开发人员在受限权限下向 `example.com` 生产节点上传并发布已构建的 Linux 二进制。  
> 凭据性质：临时 SSH Key，约 24 小时有效；不得写入仓库、文档正文、日志或聊天记录。

## 1. 当前临时凭据

| 项目 | 值 |
|---|---|
| 主机 | `203.0.113.10` |
| SSH 用户 | `deploy` |
| 预期私钥文件名 | `deployment_key` |
| 本机凭据目录 | `D:\secrets` |
| 密钥格式 | OpenSSH ED25519 |
| 公钥指纹 | `SHA256:<public-key-fingerprint>` |
| 本机状态 | 私钥已到位；Windows ACL 已收紧；`deploy` SSH 登录与受限部署已验证通过 |
| 预计失效时间 | `2026-08-01 03:27:22 CST` 左右 |
| 上传目录 | `/srv/codexflow/releases` |
| 生产目录 | `/srv/codexflow` |
| 受限部署命令 | `/usr/local/sbin/deploy-codexflow` |

2026-07-31 再次核对时，`deployment_key` 已放入上述仓库外目录，
文件头和 ED25519 公钥指纹可正常识别。私钥没有复制进
`D:\path\to\bugteam`，文档也不保存其正文。

首次核对时文件继承了过宽的目录 ACL，Windows OpenSSH 会以
`UNPROTECTED PRIVATE KEY FILE` 拒绝使用。2026-07-31 已移除继承权限，当前
仅文件所有者可读，`SYSTEM` 与 `Administrators` 保留管理权限；
`ssh-keygen -y` 私钥校验已通过。

2026-07-31 实测已使用该密钥成功以 `deploy` 登录；服务器 Host Key 指纹为
`SHA256:<host-key-fingerprint>`。`sudo -l` 显示免密权限仅限
`/usr/local/sbin/deploy-codexflow`，上传、备份、切换、重启和公网健康检查均已验证通过。

私钥不绑定开发机。任何取得该文件的人在有效期内都可能以 `deploy` 登录，
因此应按临时生产秘密处理。

## 2. 权限边界

- `deploy` 不是 `root`，没有通用 root shell。
- `deploy` 只允许免密执行：

  ```text
  sudo /usr/local/sbin/deploy-codexflow
  ```

- 上传必须先进入 `/srv/codexflow/releases`；开发人员不得直接覆盖生产目录。
- 部署脚本负责校验 Linux x86-64 ELF、备份旧二进制、替换生产二进制并通过宝塔 Go Project 重启 `codexflow`。
- `/admin/` 的 Basic Auth 是另一套凭据；SSH Key 不能登录 Web 管理后台。
- `deploy` 不能读取生产 `/srv/codexflow/.env` 或 PG Compose `.env`，也不能执行数据库备份/预检；带 migration 的版本必须先由 root/DB 运维按 `docs/production-deployment-migration-checklist.md` 完成备份和显式迁移。
- 到期后服务器应自动删除 SSH 授权，并移除对应的受限 sudo 权限。

## 3. 本机私钥准备

私钥到位后，先设置路径并确认文件存在：

```powershell
$key = 'D:\secrets\deployment_key'
Get-Item -LiteralPath $key
```

Windows OpenSSH 要求私钥不能被其他普通用户读取。移除继承权限，只授予当前用户读取：

```powershell
icacls $key /inheritance:r
icacls $key /grant:r "$($env:USERNAME):(R)"
icacls $key
```

收紧权限后重新核对指纹，必须与第 1 节记录一致。**只记录指纹，不记录公钥或私钥正文**：

```powershell
ssh-keygen -lf $key
```

macOS / Linux 使用：

```bash
chmod 600 ./deployment_key
ssh-keygen -lf ./deployment_key
```

## 4. 登录与只读核对

```powershell
ssh -i $key deploy@203.0.113.10
```

首次连接必须人工核对服务器 host key 指纹；不得为了省事使用
`StrictHostKeyChecking=no`。登录后先确认身份和允许执行的 sudo 命令：

```bash
id
sudo -l
pwd
```

预期结果是用户为 `deploy`，且 sudo 白名单只包含部署脚本。

## 5. 构建、上传和部署

在项目根目录完成测试和 Linux 构建：

```powershell
go test ./...
$env:GOOS = 'linux'
$env:GOARCH = 'amd64'
$env:CGO_ENABLED = '0'
go build -buildvcs=false -trimpath -o codex-flow-linux .
```

确认产物存在后上传到受限目录：

```powershell
Get-Item .\codex-flow-linux
scp -i $key .\codex-flow-linux deploy@203.0.113.10:/srv/codexflow/releases/codex-flow-linux
```

无 schema 变更时可直接触发受限部署脚本：

```powershell
ssh -i $key deploy@203.0.113.10 "chmod +x /srv/codexflow/releases/codex-flow-linux && sudo /usr/local/sbin/deploy-codexflow"
```

不要改成直接 `sudo cp`、`sudo mv`、手工启动第二个 Go 进程或直接写
`/srv/codexflow`。

如果候选二进制包含尚未上线的 migration（当前为 `012_supply_uploads.sql` 与数据变更 migration `013_quarantine_legacy_test_inventory.sql`），上传后先停在 `/srv/codexflow/releases`：

1. root/DB 运维完成生产数据重复预检与 PG 备份；
2. root 用该候选二进制执行 `-migrate-only`；
3. 验证 migration ledger 和 schema 对象；
4. 再由 `deploy` 执行白名单部署脚本。

禁止先切换并重启新二进制，再临时补数据库迁移。完整命令和回滚条件见 `docs/production-deployment-migration-checklist.md`。

## 6. 发布后冒烟

```powershell
curl.exe -fsS https://example.com/api/public/status
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/admin/
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/api/customer/balance
```

预期：

- `/` 返回 `200`；
- `/api/public/status` 返回 `200`；
- 无 Basic Auth 访问 `/admin/` 返回 `401`；
- 无客户会话访问 `/api/customer/balance` 返回 `401`。

涉及数据库迁移、R2 验证、客户订单全链路或回滚时，继续遵守
`operations-deployment-boundaries.md` 和 `production-deployment-migration-checklist.md`，不得扩大 `deploy` 的 sudo 权限。

## 7. 凭据收尾

- 有效期结束或任务完成后，从开发机安全删除私钥文件。
- 不在命令历史、截图、工单和日志中输出私钥正文。
- 如果私钥曾被发到群聊、公开仓库或不受控设备，立即视为泄露并撤销服务器授权，不等待 24 小时自然失效。
- 临时凭据续期必须生成新 Key；不得延长或复用已经暴露的旧 Key。

# RFC-013 · WebSSH 密钥登录与凭据保存

[Issue #652](https://github.com/ongridio/ongrid/issues/652) 需要从浏览器连接只接受公钥认证、使用自定义端口的 SSH 服务。Manager 作为 SSH 客户端签名，Edge 继续转发到设备的 `127.0.0.1`。沿用一次性票据、主机指纹校验和 [WebSSH 审计与回放](RFC-012-webssh-recordings.md)。

## 使用方式

- **生成密钥**。在「新增账户」填入目标机的 OS 用户和 SSH 端口，选择「生成并保存密钥」。Manager 生成专用 Ed25519 密钥对，加密保存私钥。复制公钥，通过已有的受信渠道将它作为单独一行添加到目标用户的 `~/.ssh/authorized_keys`，再选择该账户连接。Ongrid 不会自动修改目标机。
- **导入私钥**。目标机已授权公钥时，可选择或粘贴配对的 OpenSSH 或 PEM 私钥。支持 RSA、Ed25519、ECDSA，单个文件最多 32 KiB。某些旧式 EC PEM 文件无法被 Go 解析，建议在本机将 ECDSA 私钥导出为 OpenSSH 格式。加密的 OpenSSH 私钥需输入口令，bcrypt 轮数上限为 256。请使用 HTTPS 和专用密钥，避免复用个人或其他系统的密钥。Manager 会收到私钥和口令。默认仅本次连接使用，勾选保存且认证通过后，Manager 加密保存解锁后的私钥，丢弃口令。
- **密码登录**保留原流程。保存的账户只供当前 Ongrid 用户连接指定设备。相同 OS 用户可以同时保存密码和密钥，每个 SSH 端口可保存一把密钥。重复保存不会覆盖已有密钥。
- 首次连接前核对主机指纹。主机指纹变化时连接会被阻止，须在独立确认新指纹后再重置信任。删除已保存账户仅移除 Manager 的凭据，撤销授权还需从目标机移除对应公钥。已建立的会话和已签发的短时票据不会因此失效。

## 接口和信任边界

`/v1/devices/{device_id}/shell` 下的凭据和票据接口均要求 `device:shell` 的 `exec` 权限。

- `POST /credentials/generate` 接收 `ssh_user`、`ssh_port`，立即保存新生成的凭据，只返回账户信息和公钥。它不接收外部密钥。和申请票据一样，此操作需要设备在线，外部 MCP 无此入口。
- `POST /tickets` 接收 `credential_id`，或接收用户名、端口及二选一的 `ssh_pass`、`ssh_private_key`。仅私钥允许 `ssh_passphrase`。手动输入可选 `save_credential`。确认主机指纹后可带 `accept_host_key` 再申请。票据绑定客户端 IP 和设备，30 秒内一次有效。WebSocket 只携带票据。
- `GET /credentials` 增加 `auth_type`（`password` 或 `private_key`）和密钥账户的 `public_key`。私钥、口令、密码和密文均不返回。

## 部署与回滚

启动时自动为 `webshell_credentials` 增加可空的 `private_key_ciphertext`、`public_key` 两列。原密码记录保持不变。先升级 Manager 再更新控制台，已支持自定义端口的 Edge 无需升级。

Manager 使用现有凭据库加密。优先使用 `ONGRID_SECRET_KEY`，未设置时从 `ONGRID_JWT_SECRET` 派生。标准安装会生成并持久化 JWT 密钥。仅有开发回退密钥时禁止生成或保存私钥，临时导入仍可用。各实例需要一致的密钥配置，备份时将密钥与数据库分开保管。持有 Manager 运行权限或同时获得密钥与数据库的人有能力使用这些凭据。

回滚时保留加密密钥和新增列。旧版 Manager 仍能使用原密码记录，无法使用密钥记录。若需停用专用密钥，先在目标机撤销对应的公钥授权。

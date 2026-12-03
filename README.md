# headscale-plane

headscale + headplane 合成一个产品：两个镜像、一个入口、一次登录、一套用户。
设计见 [DESIGN.md](DESIGN.md)。

- 后端镜像 `headscale-plane/headscale`：headscale v0.29.7 + 网页登录/会话/`/admin` 反代
- 前端镜像 `headscale-plane/headplane`：headplane main 4d97ffd + 信任 headscale 身份

谁都只登录一次：先登网页还是先登 Tailscale 客户端都一样，headscale 用户只有一条，
后台账号就是这个 headscale 用户，没有 link。

## 构建与测试

```sh
make test     # headscale TestWeb*/OIDC + headplane 单测
make images   # 两个 linux/amd64 镜像，tag v0.29.7-plane.N
```

## 和上游的差异

| 位置 | 内容 |
| --- | --- |
| `headscale/hscontrol/web.go` (+test) | 新文件：`/web/login` `/web/logout`、签名会话、`/admin` 反代、注入 `X-Headscale-User-*` |
| `headscale/hscontrol/oidc.go` | `AuthInfo.Web`；回调里网页流程转给 web.go |
| `headscale/hscontrol/app.go` | 挂路由、初始化 |
| `headscale/hscontrol/types/config.go` | `web:` 配置段 |
| `headscale/hscontrol/types/version.go` | `ReleaseVersion` ldflags |
| `headplane/app/server/web/auth.ts` | `proxy_auth.headscale_identity` 模式 |
| `headplane/app/routes/auth/{login,logout}` | 登录跳 headscale、退出清 headscale 会话 |
| `headplane/app/server/config/config-schema.ts`、`context.ts` | 新配置项 |

升级上游：`git subtree pull --prefix headscale https://github.com/juanfont/headscale.git <tag> --squash`
（headplane 同理），冲突只会落在上表。

## 应急入口

SSO 或 `bootstrap_owners` 出问题时：打开 `/admin/login?s=apikey`，填
`headscale apikeys create -e 1h` 生成的 key 登录（全权限）。

## 上线（需单独批准；真实配置在未纳入 git 的 deploy/local/）

1. 备份 `/root/headscale`（data/headplane、config、compose、pg_dump）。
2. 传镜像：`docker save ... | ssh ... docker load`。
3. `config.yaml` 追加 `deploy/headscale-web.yaml`。
4. `headplane/config.yaml` 换成 `deploy/headplane.config.yaml`（删掉自带 `oidc:`，密钥仍走 secret.env）。
   **同时删掉 secret.env 里的 `HEADPLANE_OIDC__*`**，否则残留变量会让 headplane 因 oidc 段不完整而起不来。
5. compose 换成 `deploy/docker-compose.yaml`，`.env` 加 `HEADSCALE_IMAGE`、`HEADPLANE_IMAGE`。
6. 停 headplane，`deploy/migrate-headplane-db.py data/headplane/hp_persist.db` 先演练再 `--apply`。
7. NPM：`/admin` 的转发目标从 headplane:3000 改为 headscale:8080（全站都转给 headscale）。
8. `docker compose up -d`；验证网页登录、设备登录、角色、旧设备在线。

注意：网页会话存在 headscale 内存里，headscale 重启后所有人需要重新登录后台（设备不受影响）。

回退：恢复备份的 compose/config/hp_persist.db，镜像换回官方。headscale 数据库没有任何改动。

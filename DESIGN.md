# headscale-plane 设计

把 headscale（控制面，Go）和 headplane（管理后台，TS/Node SSR）合并成一个产品：
一个仓库、两个镜像（前后端分离）、一个入口、一次登录、一套用户身份。

## 为什么不是一个 Go 二进制

headplane 是 React Router SSR 应用（loader/action 在 Node 侧调 headscale API，
drizzle + sqlite 存角色与会话），约 2.1 万行。编进 Go 等于重写。这里的"合并"是：
headscale 是唯一对外入口，把 `/admin` 反代给 headplane 容器；headplane 只在一个
仅 headscale 能访问的私有网络里。

## 核心不变量

**所有身份只从 headscale 的 `createOrUpdateUserFromClaim` 进入，按 `provider_identifier`（issuer/sub）唯一。**

- 设备登录（tailscale 客户端）：原样走 headscale 的 `/register` → `/oidc/callback`。
- 网页登录（后台）：新增 `/web/login`，复用同一个 OIDC client、同一个 `/oidc/callback`、
  同一套 `doOIDCAuthorization` 校验和 `createOrUpdateUserFromClaim`。回调识别出是网页流程后，
  签发 headscale 的网页会话 cookie，跳转 `/admin`。
- 所以无论先登哪边，headscale 用户都只有一条；后台账号就是 headscale 用户本身，没有 link。

## 请求链路

```
浏览器 ──443──> NPM ──8080──> headscale
                              ├─ /ts2021 /register /oidc/* /derp ...  (原样)
                              ├─ /web/login /web/logout                (新增)
                              └─ /admin/*  ──校验网页会话──> 172.31.250.3:3000 headplane（私有 console 网络）
                                           注入 X-Headscale-User-* 头，剥掉客户端伪造的同名头
```

headplane 侧：关闭自带 OIDC，启用已有的 `proxy_auth`（只信 headscale 的固定地址 172.31.250.2），
身份头里带 headscale 用户 id；`findOrCreateUser` 以 `hs:<id>` 为 subject 并直接写
`headscale_user_id`，所以 link 页与自动 link 逻辑在此模式下永远走不到（代码保留以减小与上游的差异）。API key 登录保留作为应急入口。

## 角色

headplane 的 `users` 表退化为"headscale 用户 → 后台角色"的侧表（主键仍是 headplane 自己的 ulid，
`sub = hs:<headscale_user_id>`）。不改 headscale 的 `users` 表。

- 首位登录者成为 owner（headplane 原逻辑保留）。
- `proxy_auth.bootstrap_owners`（OIDC 身份 issuer/sub 列表，不用邮箱）：命中的用户强制为 owner，用于迁移和锁死恢复。

## headscale 侧改动（尽量新文件 + 一行挂钩，便于跟上游合并）

- `hscontrol/web.go`（新）：`/web/login`、`/web/logout`、会话 cookie 签发/校验（密钥由 noise 私钥派生）、
  `/admin` 反代并注入 `X-Headscale-User-{Id,Email,Name,Picture,Provider-Id}`，先剥掉客户端同名头。
- `hscontrol/oidc.go`：`AuthInfo` 加 `Web bool`；回调里 `createOrUpdateUserFromClaim` 之后若 `Web`
  则交给 web.go 完成会话。
- `hscontrol/app.go`：路由挂 `/web/*`、`/admin`、`/admin/*`。
- `hscontrol/types/config.go`：新增 `web:` 配置段。

## 迁移（现网，需单独批准）

1. headscale 数据库零改动（不新增表、不改表）。
2. headplane `hp_persist.db`：已 link 的行改写 `sub = hs:<headscale_user_id>`；未 link 的行删除，
   其中 owner 通过 `proxy_auth.bootstrap_owners` 恢复（`deploy/migrate-headplane-db.py`）。
3. NPM 的 `/admin` 转发从 headplane:3000 改到 headscale:8080。
4. Zitadel 不用改：网页登录走 headscale 已注册的 `/oidc/callback`。

## 验收

两种登录顺序（先网页后设备 / 先设备后网页）下：每个 sub 恰好一条 headscale 用户；不出现 `/link`；
设备归属该用户；后台角色正确；伪造 `X-Headscale-User-*` 头无效。

## 上游

- `headscale/`：juanfont/headscale v0.29.7（git subtree --squash）
- `headplane/`：tale/headplane main 4d97ffd（git subtree --squash）
- 升级：`git subtree pull --prefix <dir> <url> <ref> --squash`，冲突集中在上面列出的挂钩点。

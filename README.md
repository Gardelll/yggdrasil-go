# Go Yggdrasil Server

使用 Go 语言 Gin + GORM 框架编写的 Minecraft 登录协议服务端。

## 功能

+ 实现了 Minecraft 登录服务器时的认证部分以及材质部分。支持注册。
+ 兼容 [authlib-injector](https://github.com/yushijinhun/authlib-injector) 。
+ 支持使用在线账号（正版账号）登录，起到透明代理的功能。

## 用途

用于服务器管理员调试和测试时使用小号登录而不必关闭在线验证 (online-mode)。

禁止其他违反 [EULA](https://www.minecraft.net/eula) 的行为。

## 准备

+ 运行 Linux, Windows 或 MacOS 的主机
+ SMTP 服务器和账号用于发送邮箱验证和密码重置邮件（**完全可选**）
  - 无SMTP配置时：用户注册后自动验证，密码重置功能禁用
  - 有SMTP配置时：保持原有邮箱验证流程
+ MySQL 或 PostgreSQL 数据库（如果使用 SQLite 则不需要）
+ Redis 服务器（**完全可选**，用于分布式缓存和令牌持久化）
  - 无 Redis 配置时：使用内存缓存，重启后令牌失效
  - 有 Redis 配置时：支持 standalone、sentinel、cluster 三种部署模式

## 用法

下载或编译得到可执行文件并运行，将会自动生成所需的配置文件和数据库文件。

配置文件格式详见 `config_example.ini`，请重命名为 `config.ini` 并放在执行目录下。

启动成功后在启动器（请使用第三方启动器）外置登录选项上填写运行的 URL 的根路径，比如 `http://localhost:8080`。

注册地址在 `/profile/`。

## Docker

使用 docker 快速上手：

```shell
docker run -d --name yggdrasil-go -v $(pwd)/data:/app/data -p 8080:8080 gardel/yggdrasil-go:latest
```

## 开服指南

使用本认证服务器开服非常简单，只需以下几个步骤：

### 1. 启动认证服务器
确保认证服务器已在运行，记录下服务器的 URL（例如：`http://localhost:8080`）。

### 2. 下载 authlib-injector
从 [authlib-injector 官网](https://authlib-injector.yushi.moe/) 下载最新版本的 `authlib-injector.jar`。

### 3. 配置 Minecraft 服务端
#### 基本配置
1. 在服务端 `server.properties` 中设置：
   ```
   online-mode=true
   ```
2. 对于 Minecraft 1.19+ 版本，由于本认证服务器兼容正版验证，使用官方启动器的玩家无法信任本认证服务器的签名密钥，需要设置：
   ```
   enforce-secure-profile=false
   ```

#### 启动参数配置
在启动 Minecraft 服务端时添加以下 JVM 参数（参数位于 `-jar` 之前）：

```bash
-javaagent:{path/to/authlib-injector.jar}={your-yggdrasil-server-url} -Dauthlibinjector.disableHttpd
```

请使用 authlibinjector.disableHttpd 参数关闭 authlib-injector 内置的 http 端点，以确保 Minecraft 服务器能直接访问本认证服务器的拓展接口。

例如，如果你将 `authlib-injector.jar` 放在服务端同一目录下，认证服务器运行在 `http://localhost:8080`，则启动命令为：

```bash
java -javaagent:authlib-injector.jar=http://localhost:8080 -Dauthlibinjector.disableHttpd -jar minecraft_server.1.21.10.jar nogui
```

### 4. 玩家登录
玩家需要在支持外置登录的第三方启动器中配置此认证服务器：
1. 选择外置登录模式
2. 填入认证服务器 URL（例如：`http://localhost:8080`）
3. 使用在认证服务器上注册的账号登录

### 5. 使用正版账号登录（不使用authlib-injector）
不使用 authlib-injector 将无法加载外置登录玩家的皮肤，
可以配合此 [修复模组](https://git.gardel.top/magic-server/yggdrasil-skinfix) 使用

### 6. BungeeCord/Velocity 配置（可选）
如果使用 BungeeCord 或 Velocity 代理：
1. 在所有后端服务端和代理服务器上都加载 authlib-injector
2. 只在 BungeeCord/Velocity 上开启 `online-mode=true`
3. 后端服务端设置 `online-mode=false`
4. 在 BungeeCord/Velocity 上开启 `enforce-secure-chat=false`

### 7. 自定义认证服务器上游
在配置文件中可以配置上游认证服务器的端点，也支持配置非 Mojang 官方认证服务器。
但是若用户使用配置的上游认证服务器认证，仅能保证进服，不能保证皮肤和聊天签名可用。

上游账号的游戏客户端向账号原认证服务提交 `/join`，Minecraft 服务端仍通过 Yggdrasil-Go 的 `/hasJoined` 在配置的上游中查询入服状态。Yggdrasil-Go 的 `/join` 只处理本地账号，旧配置中的 `join_url` 会自动忽略。

上游认证服务器可在配置中完全关闭，关闭后将完全不验证上游，仅考虑本地账号。

### 注意事项
- 确保认证服务器可通过公共网络访问
- Minecraft 1.19+ 版本必须正确设置 `enforce-secure-profile`
- 本认证服务器兼容正版登录，因此注册时使用的角色名不可与官方服务器重复
- 如果客户端也关闭内置 http 端点，`@mojang` 后缀获取官方皮肤的功能将会失效

## 缓存配置

默认使用内存缓存，无需额外配置。如需使用 Redis 实现令牌持久化（重启不丢失）或分布式部署，在 `config.ini` 的 `[cache]` 段中配置：

```ini
[cache]
cache_driver = redis
redis_mode = standalone
redis_address = 127.0.0.1:6379
redis_password =
redis_db = 0
redis_key_prefix = ygg:
```

支持的 Redis 部署模式：
- **standalone**：单节点模式
- **sentinel**：哨兵模式（需配置 `redis_master_name`，多个哨兵地址用逗号分隔）
- **cluster**：集群模式（多个节点地址用逗号分隔）

> 注意：使用 Redis 需要在编译时包含 `redis` 构建标签（官方发布版已默认包含）。

## 网络代理配置

当服务器无法直连 Mojang 等上游认证服务（如部署在国内机房）时，可让上游 HTTP 请求走代理。支持的 scheme：`http`、`https`、`socks5`，认证信息内嵌在 URL 中（`scheme://user:pass@host:port`）。

### 上游代理

在 `config.ini` 的 `[upstream]` 段配置全局默认代理，并按需在各个 `[upstream_*]` 段中覆盖：

```ini
[upstream]
services = mojang
; 全局默认代理
;   留空     -> 回退到环境变量 HTTPS_PROXY / ALL_PROXY / HTTP_PROXY
;   direct   -> 强制直连，忽略环境变量
;   <url>    -> 使用指定代理（覆盖环境变量）
default_proxy = socks5://user:pass@127.0.0.1:1080

[upstream_mojang]
; 省略其他字段……
; proxy 取值：
;   留空     -> 继承 [upstream].default_proxy
;   direct   -> 强制直连，忽略全局默认代理
;   <url>    -> 使用指定代理（覆盖全局默认）
;proxy =
```

### SMTP 发信代理

`[smtp]` 段的 `proxy` 让验证 / 重置密码邮件也经代理投递，取值语义与 `default_proxy` 一致（留空回退环境变量、`direct` 强制直连、`<url>` 显式指定）：

```ini
[smtp]
; 省略其他字段……
proxy = socks5://user:pass@127.0.0.1:1080
```

`http` / `https` 代理通过 CONNECT 隧道转发；`smtp_ssl = true`（隐式 TLS / 465 端口）时 TLS 握手在隧道内完成，STARTTLS 同样正常工作。

### 环境变量回退

配置文件始终优先，留空时才读环境变量；大写变量优先于小写：

| 用途 | 读取的环境变量（按优先级） |
| --- | --- |
| 上游请求 | `HTTPS_PROXY` → `ALL_PROXY` → `HTTP_PROXY` |
| SMTP 发信 | `SMTP_PROXY` → `ALL_PROXY` |

SMTP 刻意不继承 `HTTP_PROXY` / `HTTPS_PROXY`：这两个变量是为 HTTP 流量定义的，而企业 HTTP 代理通常拒绝 CONNECT 到 25/465/587 端口，继承只会让原本能直连发信的部署突然发不出邮件。

环境变量的值可以省略 scheme（`proxy.example.com:8080` 等同于 `http://proxy.example.com:8080`）。`NO_PROXY` 例外列表**不**被支持：需要某个上游直连时，在其 `[upstream_*]` 段写 `proxy = direct`；需要全部直连时把 `default_proxy` / `[smtp] proxy` 写成 `direct`。代理地址无效时进程启动即失败（日志中会指出是配置项还是哪个环境变量出错），不会静默退化为直连。

## 实现差异

本实现完全兼容 [Yggdrasil 服务端技术规范](https://github.com/yushijinhun/authlib-injector/wiki/Yggdrasil-%E6%9C%8D%E5%8A%A1%E7%AB%AF%E6%8A%80%E6%9C%AF%E8%A7%84%E8%8C%83)

### 核心规范兼容性
**100% 实现** - 所有12个核心API端点均已完全实现

### 实现细节差异

#### 1. UUID 生成方式

通过 `config.ini` 中 `[server]` 段的 `offline_uuid` 选项控制：

| 配置 | UUID 生成方式 | 是否允许改名 | 适用场景 |
|------|-------------|------------|---------|
| `offline_uuid = false`（默认） | 注册时随机生成 UUID | 允许 | 全新部署、在线验证服务器 |
| `offline_uuid = true` | 根据角色名确定性生成，与 Minecraft 离线模式算法一致（`OfflinePlayer:<name>` 的 MD5） | 禁止（改名会导致 UUID 变化） | 从离线/盗版服务器迁移，需保留玩家数据 |

> 注意：`offline_uuid` 选项应在首次部署前决定，启用后切换可能导致已有玩家的 UUID 不一致。

#### 2. 材质 ID 生成算法

使用了与 Mojang 不同的材质 hash 计算方法。

#### 3. 玩家证书

`/minecraftservices/player/certificates` 仅为持有有效本地访问令牌的玩家签发证书。上游账号应通过其认证服务获取证书。

## 贡献指南

我们欢迎任何形式的贡献！在提交贡献之前，请注意：

### 开发环境准备
1. 安装 Go 1.25+
2. 安装 Node.js 22+ 和 Yarn（用于前端开发）
3. Fork 项目并创建功能分支

### 启动后端服务

```shell
go run -tags='sqlite' main.go
```

### 启动前端服务

```shell
cd frontend
yarn dev
```

### 代码规范
- 遵循项目现有的代码风格
- 添加必要的测试用例
- 确保所有测试通过：`go test ./...`
- 运行代码格式化：`go fmt ./...`

### 提交 Pull Request
1. 编写清晰的提交信息
2. 关联相关 Issue（如果有）

## 计划

- [x] 支持密码重置
- [x] 支持不同的数据库如 PostgreSQL 等
- [x] SMTP配置可选化（无SMTP时自动禁用邮箱验证）
- [x] 添加选项以支持完全离线模式（不检查 Mojang 接口）或多个上游认证服务器
- [x] 兼容离线 UUID 生成方式，支持从离线验证系统迁移
- [x] 支持 Redis 缓存后端，实现令牌持久化
- [ ] 提供管理后台，便于配置账号和材质
- [ ] 支持邀请码注册功能
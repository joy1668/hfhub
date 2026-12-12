# hfhub — HuggingFace 存储管理器

单二进制 Go 应用，内置 Web UI。管理多个 HuggingFace token 与仓库挂载，提供文件浏览、上传下载、定时同步（上传 / 下载 / 双向）、历史压缩（super-squash），让 HF 仓库当一个网盘用。

## 功能

- **多令牌**：添加多个 fine-grained token，AES-256-GCM 加密落盘；重复 token 自动去重；自动回填账号名（whoami）。
- **多仓库（存储）**：挂载任意 model / dataset / space 仓库，支持自定义 endpoint（如 hf-mirror.com 镜像站）；「列出仓库」一键导入账号名下全部仓库；验证可达性与私有状态。
- **文件浏览**：自动加载目录树，面包屑导航；新建文件夹（`.gitkeep` 占位）、上传（≤5GB，自动走 regular / LFS）、删除、下载（中转流式 / 公开仓可直连 HF）。
- **定时同步**：本地目录 ⇄ HF 仓库，三种方向——
  - `本地 → HF`：逐文件镜像上传（按 size 跳过相同文件），或整目录压成 zip / tar.gz 上传；
  - `HF → 本地`：拉取远端文件到本地（缺的或大小不同的才拉，本地多出的文件不删）；
  - `双向`：先上行后下行，两边差异自动合并。
- **super-squash**：把分支全部历史压成单个 commit，释放 git 历史占用的存储配额。
- **简易间隔调度**：`10m` / `30m` / `1h` / `6h` / `24h`（也支持 `s` / `d` 后缀），每 30 秒扫描一次到期任务，防重入。

## 快速开始

### 二进制直跑

```bash
go build -o hfhub .
HFHUB_HOME=/data/hfhub ./hfhub            # 默认监听 127.0.0.1:8787
HFHUB_HOME=/data/hfhub ./hfhub -addr 0.0.0.0:8787
```

### Docker

镜像已发布到 Docker Hub（amd64 / arm64），可直接拉取，无需本地构建：

```bash
docker pull cxzjoy/hfhub:latest
```

挂载目录必须先建好并交给 uid 1000，否则容器会因 `config.json` 写入失败而起不来：

```bash
sudo mkdir -p /data/hfhub
sudo chown 1000:1000 /data/hfhub
```

#### docker run

`HFHUB_SECRET` 用 `openssl rand -hex 32` 生成一个随机串替换，只写一次、之后不要改——它丢了或换掉，已保存的 token 就解不开。`HFHUB_USER` / `HFHUB_PASSWORD` 是页面登录用的账号密码，监听到 `0.0.0.0` 时必须设置，否则拒绝启动：

```bash
docker run -d --name hfhub --restart unless-stopped \
  -p 0.0.0.0:8787:8787 \
  -v /data/hfhub:/data \
  -e HFHUB_HOME=/data \
  -e HFHUB_SECRET="换成你自己的随机字符串" \
  -e HFHUB_USER=admin \
  -e HFHUB_PASSWORD="换成你自己的登录密码" \
  cxzjoy/hfhub:latest
```

#### Docker Compose

把下面内容存为 `compose.yaml`，`HFHUB_SECRET` 换成自己的随机串即可，不需要额外准备 `.env`：

```yaml
services:
  hfhub:
    image: cxzjoy/hfhub:latest
    container_name: hfhub
    restart: unless-stopped
    ports:
      - "0.0.0.0:8787:8787"
    volumes:
      - /data/hfhub:/data
    environment:
      HFHUB_HOME: /data
      # 换成自己的随机串（openssl rand -hex 32 的输出），固定不变
      HFHUB_SECRET: 换成你自己的随机字符串
      # 页面登录账号密码
      HFHUB_USER: admin
      HFHUB_PASSWORD: 换成你自己的登录密码
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    # 镜像内固定以 uid 1000 运行，所以上面的 chown 1000:1000 仍然必须做
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8787/health"]
      interval: 30s
      timeout: 3s
      retries: 3
      start_period: 10s
```

```bash
docker compose up -d        # 启动
docker compose logs -f hfhub
docker compose down         # 停止，数据保留在 /data/hfhub
```

值里只用 `0-9` 和 `a-f`（hex），避免 `$` 被 compose 当成变量插值。若想改成从 `.env` 注入，把该行写成 `HFHUB_SECRET: ${HFHUB_SECRET:?}` 并在同目录建 `.env` 即可。

#### 从源码构建

改过代码或想锁定具体提交时再本地构建：

```bash
docker build -t hfhub:latest .

docker run -d --name hfhub --restart unless-stopped \
  -p 0.0.0.0:8787:8787 \
  -v /data/hfhub:/data \
  -e HFHUB_SECRET="换成你自己的随机字符串" \
  -e HFHUB_USER=admin \
  -e HFHUB_PASSWORD="换成你自己的登录密码" \
  hfhub:latest
```

浏览器打开 `http://<服务器IP>:8787`（本机访问用 `http://127.0.0.1:8787`），会跳到站内登录页，输入设置的账号密码后进入，登录状态保持 7 天，右上角可「退出登录」。先到「访问令牌」添加一个 [HuggingFace token](https://huggingface.co/settings/tokens)（fine-grained，含 repo write 权限），再到「仓库」添加或一键导入仓库。

> 登录成功后下发 HttpOnly 签名 Cookie，密码只在登录那一次表单里传输（经 HTTPS 时走加密传输，反向代理需设置 `X-Forwarded-Proto: https` 才会加 `Secure`）。同一来源连续输错 5 次锁定 5 分钟。监听地址不是回环而又没设账号密码时，程序会直接拒绝启动。

## 配置

| 环境变量 | 说明 |
|---|---|
| `HFHUB_HOME` | 配置目录，存放 `config.json`；默认为二进制所在目录 |
| `HFHUB_SECRET` | 凭据加密密钥派生源。**一经使用不可更换**——换掉后旧 token 解不开（会表现为 401），只能删除重新添加 |
| `HFHUB_USER` | 页面登录用户名，可被 `-user` 覆盖 |
| `HFHUB_PASSWORD` | 页面登录密码，可被 `-password` 覆盖；监听非回环地址时必填 |

`config.json` 含全部 token（密文）/ 存储 / 任务，`VOLUME /data` 已声明，挂载即可持久化。容器内以 uid 1000（非 root）运行，挂载目录属主需为 `1000:1000`。

## API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/state` | 全量状态（tokens / storages / jobs） |
| POST | `/api/tokens` | 添加 token `{label, value}` |
| DELETE | `/api/tokens/{id}` | 删除 token |
| GET | `/api/tokens/{id}/repos` | 列出该 token 账号名下全部仓库 |
| POST | `/api/storages` | 添加仓库挂载 |
| POST | `/api/storages/{id}` | 更新仓库挂载 |
| DELETE | `/api/storages/{id}` | 删除仓库挂载 |
| POST | `/api/storages/{id}/verify` | 验证可达性，返回 private / sha |
| POST | `/api/storages/{id}/squash` | super-squash 压缩历史 |
| GET | `/api/storages/{id}/tree?path=` | 列目录 |
| GET | `/api/storages/{id}/download?path=` | 流式代理下载 |
| POST | `/api/storages/{id}/upload` | multipart 上传（字段 `file`、可选 `path`） |
| POST | `/api/storages/{id}/mkdir` | 新建文件夹（`.gitkeep` 占位） |
| DELETE | `/api/storages/{id}/file` | 删除文件 `{path}` |
| POST | `/api/jobs` | 创建同步任务 |
| POST | `/api/jobs/{id}` | 部分更新（空字段保留原值） |
| DELETE | `/api/jobs/{id}` | 删除任务 |
| POST | `/api/jobs/{id}/run` | 立即执行 |

同步任务字段：`storage_id`、`local_dir`、`remote_dir`（可空 = 仓库根）、`direction`（`up` / `down` / `both`，空视为 `up`）、`cron_spec`、`compress`（空 / `zip` / `targz`，仅上行有效）、`concurrency`（1–8，默认 3）、`enabled`。

示例：

```bash
# 创建双向同步任务
curl -X POST http://127.0.0.1:8787/api/jobs \
  -H 'Content-Type: application/json' \
  -d '{"label":"docs 双向","storage_id":"<storage_id>","local_dir":"/data/docs","remote_dir":"backup/docs","direction":"both","cron_spec":"24h","enabled":true}'

# 手动触发
curl -X POST http://127.0.0.1:8787/api/jobs/<job_id>/run

# 压缩仓库历史
curl -X POST http://127.0.0.1:8787/api/storages/<storage_id>/squash
```

## 实现说明

- 纯标准库，零第三方依赖；单二进制，`web/` 通过 `embed` 打进二进制。
- 上传走 HF 官方链路：`preupload` 判定 regular / LFS → regular 内联 base64 提交，LFS 先算 sha256 走 batch 拿预签名地址 PUT；`files[].sample`（内容前 128B）与 `size` 为必填。
- 提交为 NDJSON（header 行 + 操作行）；删除用 `deletedEntry`，只能删文件路径，删目录需逐文件。
- tree 接口用 `limit=100 + expand=true`（expand 模式单页上限 100）+ `Link: rel="next"` cursor 翻页，可拿到 lastCommit 时间。
- 私有仓库下载走服务端中转（resolve 直链需 token，浏览器带不了）；公开仓库可选直连。
- 同步按文件 size 对比做增量跳过，不比较内容哈希；任务级防重入，同一任务同时只会跑一份。

## 项目结构

```
main.go            入口：flag / 调度启动 / 静态路由
embed.go           web/ 嵌入
internal/store/    状态与持久化（config.json，AES-256-GCM）
internal/hf/       HuggingFace Hub REST 封装（tree / preupload / commit / LFS / squash）
internal/sync/     同步引擎（up / down / both，zip / tar.gz）
internal/sched/    定时调度（30s 扫描，简易间隔）
internal/api/      HTTP 路由与处理器
web/               单文件前端（原生 JS）
```

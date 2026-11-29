# 本地多路复用中继（Local Multiplexing Relay）

> 一个跑在 `127.0.0.1` 的 HTTP 反向代理：客户端发 1 条普通请求，它到源站拆成 N 条
> Range 并发，再把结果按序流回。**对客户端完全透明**——`curl`、`web_fetch`、任何
> HTTP 工具都能直接用，不需要改参数。

## 为什么需要它

DAL 的 Elastic Flow 解决的是"OpenDrain 自己下载"时的调度问题。但很多场景不走
OpenDrain：Agent 用 `web_fetch`、脚本用 `requests`、或者某个工具只认 `base_url`。

这些客户端只有 1 条连接。如果源站**按连接限速**（单连接 2MB/s，但支持 Range），
它们就只能跑 2MB/s——哪怕链路和源站还有余量。

中继把这件事对客户端隐藏：

```
curl http://127.0.0.1:8787/https://files.example.com/big.bin
   └─ 中继探测源站 → 支持 Range → 拆成 16 段并发拉取 → 按序回给 curl
```

## 用法

```sh
opendrain relay --listen 127.0.0.1:8787 --workers 16
```

然后把任意 HTTP 客户端的 URL 前面加上中继地址：

| 原始 URL | 走中继 |
|---|---|
| `https://example.com/a/b.bin` | `http://127.0.0.1:8787/https://example.com/a/b.bin` |

```sh
curl -o big.bin http://127.0.0.1:8787/https://example.com/big.bin
```

健康检查：`GET http://127.0.0.1:8787/healthz` → `{"ok":true,...}`

## 行为

| 源站情况 | 中继行为 |
|---|---|
| 支持 Range、文件 ≥ 4MB | 拆成最多 16 段并发，按序流回 |
| 支持 Range、文件 < 4MB | 单流透传（拆分的请求开销不划算） |
| 不支持 Range（忽略 Range 返回 200） | 单流透传，不失败 |
| 客户端带 `Range` 头 | 在该范围内再做并发拆分，返回 206 |
| `HEAD` | 透传 |
| 目标不可达 | 502 + 结构化错误 |

响应头（`Content-Type`、`Content-Length`、`Content-Range`、`ETag`）按源站透传，
客户端看到的就是一个正常的 HTTP 响应。

## 安全

- 默认只监听 `127.0.0.1`。
- **默认拒绝私有/回环地址**（`127.0.0.1`、`10.x`、`192.168.x`、`localhost` 等）。
  本地代理能访问内网就是 SSRF 入口——任何本地进程（包括网页里的 `fetch`）都能借它
  探测内网。确实需要时用 `--allow-private`。
- 拒绝 `https → http` 降级重定向，最多 10 跳。
- 不转发客户端的 `Authorization`/`Cookie`（避免把凭据带给第三方源站）。

## 与 DAL 的关系

| | DAL（`fetch`/`act`） | 中继（`relay`） |
|---|---|---|
| 谁发起 | OpenDrain 自己 | 任意 HTTP 客户端 |
| 状态/续传 | 有（`~/.opendrain/state`） | 无（透明代理，不落盘） |
| 校验 | sha256 + 原子发布 | 无（客户端自己负责） |
| 适用 | Agent 主动取文件 | 已有工具/脚本不改代码就加速 |

两者互补：需要可续传+校验时用 DAL；需要在不改客户端的前提下提速时用中继。

## 实测

本地 16MB Range 服务器，一条连接限速 2MB/s，其余不限速：

| 路径 | 耗时 |
|---|---|
| 直连单连接 | 8.61s |
| 经中继（16 路） | **0.03s** |

字节与源站逐字节一致（sha256 相同）。

**边界**：中继只解决"单连接被限速"。如果源站对**总带宽**限速，或链路本身是瓶颈，
并发拆分不会更快——和 DAL 一样，先用 curl 单连接 + 16 路并行 Range 判断瓶颈在哪。

## 实现

- `internal/relay/relay.go` — 代理、探测、拆分、按序流回、SSRF 防护
- `internal/relay/relay_test.go` — 9 个用例：扇出正确性、乱序完成仍按序、
  客户端 Range、无 Range 回退、私网拦截、非法目标、拆分边界、解析函数
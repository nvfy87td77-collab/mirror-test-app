# 镜像测试应用

用于在自托管平台（earnly.cn PaaS）上验证应用部署，重点是**无状态**与**持久化存储**两种场景。

单个 Go 静态二进制，无依赖。镜像基于 alpine，以 root 运行，确保能写入挂载的持久卷。

## 功能

页面 `/` 同时显示两组数据：

| | 内存 | 磁盘（`DATA_DIR`，默认 `/data`） |
|---|---|---|
| 计数器 | 重启归零 | 写入 `counter.txt` |
| 笔记 | 重启清空 | 追加写入 `notes.jsonl` |

页面还会显示：主机名、实例 ID、启动时间、`DATA_DIR` 是否可写、`DATA_DIR` 是否为独立挂载点（挂了卷时通常为“是”）。

### 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/healthz` | 存活检查，返回 `ok` |
| GET | `/` | 页面；带 `Accept: application/json` 返回 JSON |
| GET | `/api/status` | JSON 状态 |
| POST | `/incr` | 内存和磁盘计数器各 +1 |
| GET / POST | `/notes` | 列出 / 新增笔记（表单 `text=` 或 JSON `{"text":"..."}`） |
| POST | `/reset` | 清空计数和笔记 |

### 环境变量

- `PORT`：监听端口，默认 `8080`
- `DATA_DIR`：持久化目录，默认 `/data`

## 验证方法

1. 部署后打开应用地址，点几次“两个计数器 +1”，写几条笔记。
2. 重启或重建 Pod。
3. **无状态**：内存计数和内存笔记归零，实例 ID 变化。
4. **持久化**：`/data` 挂了卷时，磁盘计数和磁盘笔记保持不变；没挂卷则同样丢失。

## 构建

```bash
docker build -t <registry>/<name>:v1 .
docker push <registry>/<name>:v1
```

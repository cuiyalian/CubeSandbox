---
title: LangChain 集成指南
author: peerless-hero
date: 2026-07-07
tags:
  - integration
  - langchain
  - agent
lang: zh-CN
---

# LangChain 集成指南

[English](../../guide/integrations/langchain.md)

将调用 Python 工具的 [LangChain](https://github.com/langchain-ai/langchain) Agent 运行在
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) 的 MicroVM 中。由于 Cube 暴露了
**与 E2B 兼容的 API**，把 LangChain 应用从 E2B 迁移到 Cube 通常只需改一个环境变量，同时还能为
Agent 生成的每一行代码获得 KVM 级隔离。本文附带可运行的
[`examples/langchain-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/langchain-integration)
示例工程。

## 集成对象与版本

| 组件 | 版本 |
|---|---|
| LangChain | `langchain` `>= 0.3` |
| langchain-openai | `>= 0.2` |
| LangGraph（预置 ReAct Agent） | `langgraph` `>= 0.2` |
| E2B SDK（E2B 兼容驱动） | `e2b`（最新） |
| CubeSandbox 基础镜像 | `ghcr.io/tencentcloud/cubesandbox-base:2026.16` |
| CubeSandbox 平台 | `>= 0.3.0` |

## 前置条件

- 已部署 CubeSandbox，CubeAPI 可从 `http://<node>:3000` 访问。
- `$PATH` 中包含 `cubemastercli`，并已连接到集群。
- 构建工作站已安装 Docker，且 Cube 节点可拉取的镜像仓库。
- 一个 OpenAI 兼容的 LLM 端点（示例使用 TokenHub；任何 OpenAI 兼容端点均可经
  `OPENAI_BASE_URL` / `OPENAI_API_KEY` 接入）。
- 主机驱动脚本需要 Python 3.10+。

## 为什么把 LangChain Agent 放进沙箱

LangChain Agent 经常会暴露代码执行工具（数据分析、文件转换、调用 shell）。在宿主机上运行该工具，
会把 Agent 的影响范围与你的开发机混在一起。放进 CubeSandbox 后，你将获得：

| 关注点 | CubeSandbox 提供 |
|---|---|
| **隔离** | 每个会话一个 KVM MicroVM，独立客户机内核——Agent 代码无法触碰宿主机 |
| **可复现** | 每次会话都从同一个模板快照启动 |
| **快速启动** | 冷启动低于 60ms，因此并行跑多个 Agent 成本很低 |
| **长任务** | `sandbox.pause()` 快照 VM + 根文件系统，稍后恢复 |
| **密钥卫生** | CubeEgress 可在网络层注入 LLM 鉴权头——VM 内永远看不到真实密钥 |
| **出口审计** | 每一次出站请求都会记录到出口审计日志 |

## 接入步骤

### 1. 构建模板镜像

在 `cubesandbox-base` 之上叠加 Python 数据科学栈（envd 已在 `:49983` 监听）。

```dockerfile
# examples/langchain-integration/Dockerfile
ARG CUBE_BASE_IMAGE=ghcr.io/tencentcloud/cubesandbox-base:2026.16
FROM ${CUBE_BASE_IMAGE}

ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        python3 python3-pip ca-certificates git \
    && rm -rf /var/lib/apt/lists/*

# 为可复现构建锁定版本，按需升级
RUN python3 -m pip install --no-cache-dir --break-system-packages \
        pandas==2.2.3 numpy==1.26.4 matplotlib==3.9.3 scikit-learn==1.6.1

WORKDIR /workspace

# 预置演示数据集，使示例 Agent 无需外部输入即可运行
COPY sales.csv /workspace/sales.csv

EXPOSE 49983
```

构建并推送：

```bash
docker build --platform linux/amd64 \
  -t <your-registry>/langchain-cube:latest \
  examples/langchain-integration
docker push <your-registry>/langchain-cube:latest
```

### 2. 注册为 Cube 模板

```bash
cubemastercli tpl create-from-image \
  --image <your-registry>/langchain-cube:latest \
  --writable-layer-size 2G \
  --expose-port 49983 \
  --probe       49983 \
  --probe-path  /health

cubemastercli tpl watch --job-id <job_id>
```

任务进入 `READY` 后，记下 `template_id`——每次 `Sandbox.create()` 都要传入它。`2G` 可写层适合中等
分析任务；若 Agent 运行时安装大体积包，可调到 `4G+`。

### 3. 安装依赖并配置环境变量

```bash
cd examples/langchain-integration
cp .env.example .env
# 填写 E2B_API_URL（CubeAPI）、E2B_API_KEY、CUBE_TEMPLATE_ID 以及你的 LLM 密钥
pip install -r requirements.txt
```

| 变量 | 流向 | 说明 |
|---|---|---|
| `E2B_API_URL` | 本地进程 | CubeAPI 地址（`http://<node>:3000`） |
| `E2B_API_KEY` | 本地进程 | 本地开发填任意非空字符串 |
| `CUBE_TEMPLATE_ID` | `Sandbox.create(template=...)` | 来自步骤 2 |
| `OPENAI_API_KEY` / `TOKENHUB_API_KEY` | LLM 客户端 | OpenAI 兼容密钥 |
| `OPENAI_BASE_URL` | LLM 客户端 | 如 `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | LLM 客户端 | 如 `deepseek-v3` |
| `CUBE_SSL_CERT_FILE` | 本地进程 | （可选）HTTPS CubeAPI 的 CA 证书路径 |

### 4. 把代码执行工具接到 Cube

Agent 本身不变，只是工具体从本地 REPL 换成 Cube 沙箱。

```python
# langchain_agent_demo.py（节选——环境变量校验与工具定义）
import os
from dotenv import load_dotenv

load_dotenv()
# load_dotenv 后，脚本会校验 CUBE_TEMPLATE_ID、E2B_API_KEY、LLM API key，
# 然后：
import e2b.envd.rpc as _e2b_rpc
_e2b_rpc.default_username = "root"   # Cube 的 envd 只服务 root

from e2b import Sandbox                       # E2B 兼容；连接 CubeAPI
from langchain_core.tools import tool


@tool
def run_python(code: str) -> str:
    """在 Cube Sandbox MicroVM 内执行 Python，并返回 stdout/stderr。"""
    sandbox = None
    try:
        sandbox = Sandbox.create(
            template=os.environ["CUBE_TEMPLATE_ID"], timeout=300
        )
        sandbox.files.write("/workspace/_agent_code.py", code)
        res = sandbox.commands.run(
            "python3 /workspace/_agent_code.py", user="root", timeout=120
        )
        out: list[str] = []
        if res.stdout:
            out.append(res.stdout)
        if res.stderr:
            out.append("stderr:\n" + res.stderr)
        if not out:
            out.append(f"(exit code {res.exit_code})" if res.exit_code != 0 else "(无输出)")
        return "\n".join(out)
    finally:
        if sandbox is not None:
            try:
                sandbox.kill()
            except Exception:
                print(
                    "Warning: failed to kill sandbox:",
                    traceback.format_exc(),
                    file=sys.stderr,
                )  # 清理失败不能掩盖原始异常
```

### 5. 运行 Agent

```python
from langchain_openai import ChatOpenAI
from langchain_core.messages import HumanMessage
from langgraph.prebuilt import create_react_agent

llm = ChatOpenAI(
    model=os.getenv("CHAT_MODEL") or "deepseek-v3",
    api_key=os.getenv("OPENAI_API_KEY") or os.getenv("TOKENHUB_API_KEY"),
    base_url=os.getenv("OPENAI_BASE_URL") or "https://tokenhub.tencentmaas.com/v1",
    timeout=60,
    max_retries=2,
    temperature=0,
)
agent = create_react_agent(llm, [run_python])

result = agent.invoke({
    "messages": [HumanMessage(
        content="从 /workspace 读取 sales.csv，按月计算总营收，并画出折线图保存到 /workspace/revenue.png。"
    )]
})
print(result["messages"][-1].content)
```

运行：

```bash
python langchain_agent_demo.py
# 自定义问题：
python langchain_agent_demo.py --question "在数据集上训练一个线性模型并报告 RMSE。"
```

## 关键代码片段

### （几乎为零的）E2B → Cube 改造

如果你的 LangChain 应用已经在驱动 E2B 沙箱，**无需改任何代码**——只要把 E2B SDK 指向 CubeAPI：

```diff
- # E2B 云端（托管）
- export E2B_API_KEY="e2b_xxx"
- export E2B_API_URL="https://api.e2b.dev"   # 默认值，通常省略
+ # Cube Sandbox（自托管，MicroVM 隔离）
+ export E2B_API_KEY="<任意非空字符串>"
+ export E2B_API_URL="http://<your-cube-host>:3000"
```

`Sandbox` 的导入与所有调用（`Sandbox.create`、`commands.run`、`files.write`）都保持不变。反向迁移同样适用。

### 本地基线（被替换的部分）

```python
# 改造前：代码经 langchain_experimental 在宿主机运行
from langchain_experimental.tools import PythonREPLTool
tools = [PythonREPLTool()]
```

把 `PythonREPLTool` 换成上面的 `run_python` Cube 工具，即可免费获得隔离能力。

## 注意事项

- **envd 用户。** Cube 的 envd 只服务 `root`；E2B SDK 默认用 `user`。示例在所有 import 之后
  设置了 `e2b.envd.rpc.default_username = "root"`，使 `files.write` 等 SDK 操作能正确
  定位用户。`commands.run` 调用同时显式传入 `user="root"`。
- **清理安全。** 若 `Sandbox.create()` 抛出异常（网络错误、模板无效等），`finally` 通过
  `if sandbox is not None` 防护 `UnboundLocalError`。嵌套的 try/except 防止 `kill()`
  失败掩盖原始异常。
- **每次工具调用创建新沙箱。** 示例在每次 `run_python` 调用时创建并销毁一个全新 MicroVM。
  ReAct Agent 通常每轮问题需要 3-8 次工具调用，每次都需完整生命周期。生产环境建议在 Agent
  循环内保持单个 `Sandbox` 存活，用 `commands.run` 复用于每个代码片段。
- **状态不跨轮次保留。** 与 E2B code-interpreter（Jupyter）变体不同，`commands.run` 每次都是全新
  进程，变量/导入不会在工具调用间存续。把片段需要的一切内联进去，或把中间状态写到 `/workspace`
  再读回。
- **模板必须包含所需栈。** 把 pandas/numpy/matplotlib 预装进镜像；在默认拒绝出口策略下，运行时
  `pip install` 会失败。
- **超时。** 同时设置沙箱 `timeout`（平台回收）和单次命令 `timeout`；长 Agent 循环可能耗尽任意一个。

## 进阶用法

### 网络隔离 + 密钥注入（原生 SDK）

在共享集群上，优先使用原生 `cubesandbox` SDK，配合默认拒绝出口与网络层密钥注入，让 LLM 密钥永
不进入 VM：

```python
from cubesandbox import Sandbox, Rule, Match, Action, Inject

rules = [
    Rule(
        name="allow_llm",
        match=Match(scheme="https", sni="api.openai.com", host="api.openai.com"),
        action=Action(allow=True, audit="metadata", inject=[
            Inject(header="Authorization",
                   secret=os.environ["OPENAI_API_KEY"],
                   format="Bearer ${SECRET}"),
        ]),
    ),
]
sandbox = Sandbox.create(
    template=os.environ["CUBE_TEMPLATE_ID"],
    allow_internet_access=False,           # 默认拒绝；规则中的主机自动放行
    network={"rules": rules},
)
```

### 文件挂载

把宿主机目录挂载进沙箱，让 Agent 直接读写共享数据，无需经 `files.write` 来回搬运：

```python
sandbox = Sandbox.create(
    template=os.environ["CUBE_TEMPLATE_ID"],
    mounts=[{"source": "/data/datasets", "target": "/workspace/datasets"}],
)
```

### 长任务暂停 / 恢复

```python
sandbox = Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=1800)
try:
    turn_1(sandbox)
    sandbox_id = sandbox.pause() or sandbox.sandbox_id
    sandbox = Sandbox.connect(sandbox_id)   # 恢复后 /workspace 完好
    turn_2(sandbox)
finally:
    sandbox.kill()
```

## 故障排查

| 现象 | 可能原因 | 解决办法 |
|---|---|---|
| 文件操作 `permission denied` | envd 用户不匹配 | 确认脚本设置了 `e2b.envd.rpc.default_username = "root"` |
| `command not found: python` | 模板缺少 Python | 重新构建包含 `python3` 的镜像 |
| `ModuleNotFoundError: pandas` | 镜像未含该栈 | 在 Dockerfile 中加入 pandas/numpy/matplotlib |
| `403 Forbidden - CubeEgress` | 默认拒绝且无放行规则 | 放行 LLM 主机（及其他所需主机） |
| 连接 CubeAPI `Connection refused` | `E2B_API_URL` 错误 | 设为 `http://<node>:3000` |
| 模板卡在 `PULLING` | 集群无法访问仓库 | 推送到集群可访问的仓库 |
| `run_python` 无返回 | 脚本没有 stdout | 让 Agent 显式 `print()` 结果 |

## 参考资料

- 可运行示例：[`examples/langchain-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/langchain-integration)
- 自带镜像：[`docs/guide/tutorials/bring-your-own-image.md`](../tutorials/bring-your-own-image.md)
- 从镜像创建模板：[`docs/guide/tutorials/template-from-image.md`](../tutorials/template-from-image.md)
- 快照 / 克隆 / 回滚：[`docs/guide/snapshot-rollback-clone.md`](../snapshot-rollback-clone.md)
- 凭证保管 + 出口控制：[`docs/guide/security-proxy.md`](../security-proxy.md)
- LangChain：<https://github.com/langchain-ai/langchain>
- E2B SDK：<https://github.com/e2b-dev/e2b>

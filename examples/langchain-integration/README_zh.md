# LangChain + CubeSandbox 集成示例

[English](README.md)

运行一个 LangChain Agent，其代码执行工具在
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) 的 MicroVM 内执行。Cube 暴露了
**与 E2B 兼容的 API**，因此 Agent 驱动的是标准的 `e2b` `Sandbox`——只需把连接地址
（`E2B_API_URL`）指向 CubeAPI，而非 E2B 云端。

## 你需要准备

- 已部署 CubeSandbox，CubeAPI 可从 `http://<node>:3000` 访问。
- 一个预装了 Python + pandas/numpy/matplotlib/scikit-learn 的沙箱模板（用随附的
  `Dockerfile` 构建）。
- 一个 OpenAI 兼容的 LLM 端点（示例使用 TokenHub）。

## 配置

```bash
# 1. 构建并推送数据科学模板镜像
docker build --platform linux/amd64 \
  -t <your-registry>/langchain-cube:latest .
docker push <your-registry>/langchain-cube:latest

# 2. 注册为 Cube 模板
cubemastercli tpl create-from-image \
  --image <your-registry>/langchain-cube:latest \
  --writable-layer-size 2G \
  --expose-port 49983 --probe 49983 --probe-path /health
# 记下得到的 template_id

# 3. 配置主机驱动
cp .env.example .env        # 填写 E2B_API_URL、E2B_API_KEY、CUBE_TEMPLATE_ID、LLM 密钥
pip install -r requirements.txt
```

## 运行

```bash
python langchain_agent_demo.py
# 自定义任务：
python langchain_agent_demo.py --question "在数据集上训练线性模型并报告 RMSE。"
```

模板镜像已在 `/workspace` 下预置了 `sales.csv` 种子数据，Agent 可直接加载分析。
Agent 通过 `run_python` 工具计算月营收并画折线图——全部在 MicroVM 内执行。

## 文件

| 文件 | 用途 |
|---|---|
| `langchain_agent_demo.py` | 可运行的 Agent + `run_python` Cube 工具 |
| `Dockerfile` | 数据科学模板镜像（基于 `cubesandbox-base`） |
| `requirements.txt` | 主机驱动依赖（langchain、langgraph、e2b） |
| `.env.example` | 环境变量模板 |

## 与 E2B 的对应关系

如果你已经在用 E2B，**无需改代码**——只需：

```diff
- export E2B_API_URL="https://api.e2b.dev"
+ export E2B_API_URL="http://<your-cube-host>:3000"
```

`Sandbox` 的导入与所有调用都保持不变；你只是免费获得了 MicroVM 隔离。

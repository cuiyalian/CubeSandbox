# LangChain + CubeSandbox Integration Example

[中文文档](README_zh.md)

Run a LangChain agent whose code-execution tool runs inside a
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) MicroVM. Cube exposes an
**E2B-compatible API**, so the agent drives a standard `e2b` `Sandbox` — only the
connection endpoint (`E2B_API_URL`) points at CubeAPI instead of E2B cloud.

## What you need

- A CubeSandbox deployment with CubeAPI reachable at `http://<node>:3000`.
- A sandbox template with Python + pandas/numpy/matplotlib/scikit-learn preinstalled
  (build it from the included `Dockerfile`).
- An OpenAI-compatible LLM endpoint (TokenHub in this example).

## Setup

```bash
# 1. Build & push the data-science template image
docker build --platform linux/amd64 \
  -t <your-registry>/langchain-cube:latest .
docker push <your-registry>/langchain-cube:latest

# 2. Register it as a Cube template
cubemastercli tpl create-from-image \
  --image <your-registry>/langchain-cube:latest \
  --writable-layer-size 2G \
  --expose-port 49983 --probe 49983 --probe-path /health
# copy the resulting template_id

# 3. Configure the host driver
cp .env.example .env        # fill E2B_API_URL, E2B_API_KEY, CUBE_TEMPLATE_ID, LLM key
pip install -r requirements.txt
```

## Run

```bash
python langchain_agent_demo.py
# custom task:
python langchain_agent_demo.py --question "Train a linear model on the dataset and report RMSE."
```

The template image pre-seeds `sales.csv` under `/workspace`, so the agent can
directly load and analyze it. The agent uses the `run_python` tool to
compute monthly revenue and plot a line chart — all executed inside the MicroVM.

## Files

| File | Purpose |
|---|---|
| `langchain_agent_demo.py` | The runnable agent + `run_python` Cube tool |
| `Dockerfile` | Data-science template image (on `cubesandbox-base`) |
| `requirements.txt` | Host driver deps (langchain, langgraph, e2b) |
| `.env.example` | Environment variable template |

## How it maps to E2B

If you already use E2B, **no code change** is required — only:

```diff
- export E2B_API_URL="https://api.e2b.dev"
+ export E2B_API_URL="http://<your-cube-host>:3000"
```

The `Sandbox` import and every call stay identical; you simply gain MicroVM isolation.

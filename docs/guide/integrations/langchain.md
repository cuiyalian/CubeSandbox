---
title: LangChain Integration Guide
author: peerless-hero
date: 2026-07-07
tags:
  - integration
  - langchain
  - agent
lang: en-US
---

# LangChain Integration Guide

[中文文档](../../zh/guide/integrations/langchain.md)

Run a [LangChain](https://github.com/langchain-ai/langchain) agent — whose tools execute
Python — inside [CubeSandbox](https://github.com/TencentCloud/CubeSandbox) MicroVMs. Because
Cube exposes an **E2B-compatible API**, moving a LangChain app from E2B to Cube is usually a
single environment-variable change, while gaining KVM-level isolation for every line of
agent-generated code. This guide ships with a runnable
[`examples/langchain-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/langchain-integration)
project.

## Integration Target and Version

| Component | Version |
|---|---|
| LangChain | `langchain` `>= 0.3` |
| langchain-openai | `>= 0.2` |
| LangGraph (prebuilt ReAct agent) | `langgraph` `>= 0.2` |
| E2B SDK (E2B-compatible driver) | `e2b` (latest) |
| CubeSandbox base image | `ghcr.io/tencentcloud/cubesandbox-base:2026.16` |
| CubeSandbox platform | `>= 0.3.0` |

## Prerequisites

- A running CubeSandbox deployment; CubeAPI reachable at `http://<node>:3000`.
- `cubemastercli` on `$PATH`, connected to the cluster.
- Docker on the build workstation, plus a registry the Cube nodes can pull from.
- An OpenAI-compatible LLM endpoint (TokenHub is used in the example; any
  OpenAI-compatible endpoint works via `OPENAI_BASE_URL` / `OPENAI_API_KEY`).
- Python 3.10+ for the host driver scripts.

## Why Run LangChain Agents Inside a Sandbox

LangChain agents frequently expose a code-execution tool (data analysis, file transforms,
shelling out). Running that tool on the host blends the agent's blast radius with your dev
machine. Running it inside CubeSandbox gives you:

| Concern | CubeSandbox provides |
|---|---|
| **Isolation** | KVM MicroVM per session, dedicated guest kernel — agent code cannot touch the host |
| **Reproducibility** | Every session boots from the same template snapshot |
| **Fast spin-up** | Sub-60 ms cold start, so many parallel agents are cheap |
| **Long tasks** | `sandbox.pause()` snapshots VM + rootfs; resume later |
| **Key hygiene** | CubeEgress can inject the LLM auth header on the wire — the VM never sees the real key |
| **Egress audit** | Every outbound request is recorded in the egress audit log |

## Integration Steps

### 1. Build the template image

The image stacks a Python data-science stack on top of `cubesandbox-base` (envd already
listens on `:49983`).

```dockerfile
# examples/langchain-integration/Dockerfile
ARG CUBE_BASE_IMAGE=ghcr.io/tencentcloud/cubesandbox-base:2026.16
FROM ${CUBE_BASE_IMAGE}

ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        python3 python3-pip ca-certificates git \
    && rm -rf /var/lib/apt/lists/*

# Pin data-science versions for reproducible builds. Bump as needed.
RUN python3 -m pip install --no-cache-dir --break-system-packages \
        pandas==2.2.3 numpy==1.26.4 matplotlib==3.9.3 scikit-learn==1.6.1

WORKDIR /workspace

# Pre-seed a demo dataset so the example agent can run without external inputs.
COPY sales.csv /workspace/sales.csv

EXPOSE 49983
```

Build and push:

```bash
docker build --platform linux/amd64 \
  -t <your-registry>/langchain-cube:latest \
  examples/langchain-integration
docker push <your-registry>/langchain-cube:latest
```

### 2. Register as a Cube template

```bash
cubemastercli tpl create-from-image \
  --image <your-registry>/langchain-cube:latest \
  --writable-layer-size 2G \
  --expose-port 49983 \
  --probe       49983 \
  --probe-path  /health

cubemastercli tpl watch --job-id <job_id>
```

Once the job reaches `READY`, note the `template_id` — you pass it to every
`Sandbox.create()` call. `2G` writable layer suits medium analysis tasks; bump to `4G+`
if the agent installs large packages at runtime.

### 3. Install dependencies and configure env

```bash
cd examples/langchain-integration
cp .env.example .env
# fill in E2B_API_URL (CubeAPI), E2B_API_KEY, CUBE_TEMPLATE_ID, and your LLM key
pip install -r requirements.txt
```

| Variable | Where it flows | Notes |
|---|---|---|
| `E2B_API_URL` | Local process | CubeAPI address (`http://<node>:3000`) |
| `E2B_API_KEY` | Local process | Any non-empty string in local dev |
| `CUBE_TEMPLATE_ID` | `Sandbox.create(template=...)` | From step 2 |
| `OPENAI_API_KEY` / `TOKENHUB_API_KEY` | LLM client | OpenAI-compatible key |
| `OPENAI_BASE_URL` | LLM client | e.g. `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | LLM client | e.g. `deepseek-v3` |
| `CUBE_SSL_CERT_FILE` | Local process | Optional CA bundle for HTTPS CubeAPI |

### 4. Wire the code-execution tool to Cube

The agent is unchanged; only the tool body swaps from a local REPL to a Cube Sandbox.

```python
# langchain_agent_demo.py (excerpt — env validation and tool definition)
import os
from dotenv import load_dotenv

load_dotenv()
# After load_dotenv, the script validates CUBE_TEMPLATE_ID, E2B_API_KEY,
# and the LLM API key, then:
import e2b.envd.rpc as _e2b_rpc
_e2b_rpc.default_username = "root"   # Cube's envd serves only root

from e2b import Sandbox                       # E2B-compatible; talks to CubeAPI
from langchain_core.tools import tool


@tool
def run_python(code: str) -> str:
    """Execute Python inside a Cube Sandbox MicroVM and return stdout/stderr."""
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
            out.append(f"(exit code {res.exit_code})" if res.exit_code != 0 else "(no output)")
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
                )  # cleanup failure must not mask the original exception
```

### 5. Run the agent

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
        content="Load sales.csv from /workspace, compute total revenue per month, "
                 "and plot a line chart saved to /workspace/revenue.png."
    )]
})
print(result["messages"][-1].content)
```

Run it:

```bash
python langchain_agent_demo.py
# custom prompt:
python langchain_agent_demo.py --question "Train a linear model on the dataset and report RMSE."
```

## Key Code Snippets

### The (near-zero) E2B → Cube refactor

If your LangChain app already drives an E2B sandbox, **no code changes are needed** — just
point the E2B SDK at CubeAPI:

```diff
- # E2B cloud (managed)
- export E2B_API_KEY="e2b_xxx"
- export E2B_API_URL="https://api.e2b.dev"   # default, often omitted
+ # Cube Sandbox (self-hosted, MicroVM isolation)
+ export E2B_API_KEY="<any-non-empty-string>"
+ export E2B_API_URL="http://<your-cube-host>:3000"
```

The `Sandbox` import and every call (`Sandbox.create`, `commands.run`, `files.write`) stay
identical. The same applies when moving the other way.

### Local-only baseline (what you replace)

```python
# Before: code runs on the host via langchain_experimental
from langchain_experimental.tools import PythonREPLTool
tools = [PythonREPLTool()]
```

Replace `PythonREPLTool` with the `run_python` Cube tool above to get isolation for free.

## Caveats

- **envd user.** Cube's envd serves only `root`; the E2B SDK defaults to `user`. The
  example sets `e2b.envd.rpc.default_username = "root"` (after all imports) so that
  `files.write` and all other SDK operations target the correct user. For `commands.run`
  the user is also passed explicitly via `user="root"`.
- **Cleanup safety.** If `Sandbox.create()` fails (network error, invalid template), the
  `finally` block guards against `UnboundLocalError` by checking `if sandbox is not None`.
  A nested try/except also prevents a `kill()` failure from masking the original exception.
- **New sandbox per tool call.** The demo creates + destroys a fresh MicroVM on every
  `run_python` invocation. A ReAct agent typically makes 3-8 tool calls per query, so each
  one pays the full lifecycle cost. For production, consider keeping a single `Sandbox`
  alive across the agent loop and reusing `commands.run` for each snippet.
- **State does not persist across turns.** Unlike the E2B code-interpreter (Jupyter) variant,
  `commands.run` starts a fresh process each call, so variables/imports do not survive between
  tool invocations. Inline everything the snippet needs, or write intermediate state to
  `/workspace` and re-read it.
- **Template must contain the stack.** Preinstall pandas/numpy/matplotlib into the image; under
  a default-deny egress policy, runtime `pip install` will fail.
- **Timeouts.** Set both the sandbox `timeout` (platform eviction) and the per-command
  `timeout`; long agent loops can exhaust either.

## Going Further

### Network isolation + key injection (native SDK)

For shared clusters, prefer the native `cubesandbox` SDK with default-deny egress and
on-the-wire key injection so the LLM key never enters the VM:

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
    allow_internet_access=False,           # default-deny; rule's host auto-allowed
    network={"rules": rules},
)
```

### File mounts

Mount a host directory into the sandbox so the agent reads/writes shared data without
round-tripping through `files.write`:

```python
sandbox = Sandbox.create(
    template=os.environ["CUBE_TEMPLATE_ID"],
    mounts=[{"source": "/data/datasets", "target": "/workspace/datasets"}],
)
```

### Pause / resume long tasks

```python
sandbox = Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=1800)
try:
    turn_1(sandbox)
    sandbox_id = sandbox.pause() or sandbox.sandbox_id
    sandbox = Sandbox.connect(sandbox_id)   # resumes with /workspace intact
    turn_2(sandbox)
finally:
    sandbox.kill()
```

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| `permission denied` on file ops | envd user mismatch | The example sets `e2b.envd.rpc.default_username = "root"` — ensure that line is present in your script |
| `command not found: python` | Template lacks Python | Rebuild image with `python3` installed |
| `ModuleNotFoundError: pandas` | Stack not in image | Add pandas/numpy/matplotlib to the Dockerfile |
| `403 Forbidden - CubeEgress` | Default-deny, no allow rule | Allow the LLM host (and any extra hosts) |
| `Connection refused` to CubeAPI | `E2B_API_URL` wrong | Set it to `http://<node>:3000` |
| Template stuck in `PULLING` | Registry unreachable | Push to a registry the cluster can reach |
| `run_python` returns nothing | Script produced no stdout | Have the agent `print()` results explicitly |

## References

- Runnable example: [`examples/langchain-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/langchain-integration)
- Bring Your Own Image: [`docs/guide/tutorials/bring-your-own-image.md`](../tutorials/bring-your-own-image.md)
- Template from image: [`docs/guide/tutorials/template-from-image.md`](../tutorials/template-from-image.md)
- Snapshot / Clone / Rollback: [`docs/guide/snapshot-rollback-clone.md`](../snapshot-rollback-clone.md)
- Credential vault + egress control: [`docs/guide/security-proxy.md`](../security-proxy.md)
- LangChain: <https://github.com/langchain-ai/langchain>
- E2B SDK: <https://github.com/e2b-dev/e2b>

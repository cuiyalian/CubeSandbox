"""LangChain agent running tool-generated Python code inside Cube Sandbox.

Ports the E2B code-execution pattern to Cube Sandbox (E2B-compatible API). The
agent exposes a single `run_python` tool; every snippet it emits runs inside a
KVM MicroVM, so the host is never touched by agent-generated code.

What it shows
-------------
- A Cube (E2B-compatible) `Sandbox` used as the execution backend for a
  LangChain tool.
- A ReAct agent built with LangGraph's `create_react_agent`.
- The near-zero-refactor story: point `E2B_API_URL` at CubeAPI and the existing
  E2B code path works unchanged.

Usage
-----
    cp .env.example .env   # fill in real values
    pip install -r requirements.txt
    python langchain_agent_demo.py
    python langchain_agent_demo.py --question "Train a linear model and report RMSE."
"""

from __future__ import annotations

import argparse
import os
import sys
import traceback

from dotenv import load_dotenv

load_dotenv()

# ---------------------------------------------------------------------------
# CUBE_SSL_CERT_FILE → SSL_CERT_FILE (for HTTPS CubeAPI deployments)
# ---------------------------------------------------------------------------
_cube_ssl = os.environ.get("CUBE_SSL_CERT_FILE")
if _cube_ssl and os.path.isfile(_cube_ssl):
    os.environ["SSL_CERT_FILE"] = _cube_ssl

# Warn when running over plain HTTP (sandbox traffic in cleartext)
_e2b_api_url = os.environ.get("E2B_API_URL", "")
if _e2b_api_url.startswith("http://"):
    print(
        "Warning: E2B_API_URL uses plain HTTP — sandbox traffic (code, keys, data) "
        "is transmitted in cleartext.",
        file=sys.stderr,
    )

# ---------------------------------------------------------------------------
# Environment variable validation — fail fast with clear messages
# ---------------------------------------------------------------------------
_REQUIRED_ENV = {
    "CUBE_TEMPLATE_ID": "set CUBE_TEMPLATE_ID=<template-id> in .env",
    "E2B_API_KEY": "set E2B_API_KEY=<any-non-empty-string> in .env",
}
_UNSET = []
for var, hint in _REQUIRED_ENV.items():
    if not os.environ.get(var):
        _UNSET.append(f"  {var} — {hint}")
if _UNSET:
    print("Missing required environment variables:", file=sys.stderr)
    print("\n".join(_UNSET), file=sys.stderr)
    sys.exit(1)

_api_key = os.getenv("OPENAI_API_KEY") or os.getenv("TOKENHUB_API_KEY")
if not _api_key:
    print(
        "Missing LLM API key. Set either OPENAI_API_KEY or TOKENHUB_API_KEY in .env",
        file=sys.stderr,
    )
    sys.exit(1)

import e2b.envd.rpc as _e2b_rpc

# Cube's envd serves only the "root" user. The E2B SDK defaults to "user",
# so configure the RPC layer to target root for all filesystem operations.
# This must happen before any Filesystem is constructed.
_e2b_rpc.default_username = "root"

from e2b import Sandbox  # E2B-compatible; talks to CubeAPI via E2B_API_URL
from langchain_core.messages import HumanMessage
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI
from langgraph.prebuilt import create_react_agent


@tool
def run_python(code: str) -> str:
    """Execute a Python snippet inside a Cube Sandbox MicroVM and return stdout/stderr.

    Use this to compute with pandas/numpy/matplotlib, read files under
    /workspace, or install nothing (the stack is preinstalled in the template).

    The template image pre-seeds /workspace/sales.csv so the default demo
    question works without external inputs.
    """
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
            # Distinguish "no output" from "non-zero exit with nothing printed"
            if res.exit_code != 0:
                out.append(f"(exit code {res.exit_code})")
            else:
                out.append("(no output)")
        result = "\n".join(out)
        # Cap output size to avoid overflowing the LLM context window
        _MAX_OUTPUT_CHARS = 8192
        if len(result) > _MAX_OUTPUT_CHARS:
            result = result[:_MAX_OUTPUT_CHARS] + (
                f"\n... (truncated, {len(result)} total chars)"
            )
        return result
    finally:
        if sandbox is not None:
            try:
                sandbox.kill()
            except Exception:
                print(
                    "Warning: failed to kill sandbox:",
                    traceback.format_exc(),
                    file=sys.stderr,
                )


def build_agent():
    llm = ChatOpenAI(
        model=os.getenv("CHAT_MODEL") or "deepseek-v3",
        api_key=_api_key,
        base_url=os.getenv("OPENAI_BASE_URL") or "https://tokenhub.tencentmaas.com/v1",
        timeout=60,
        max_retries=2,
        temperature=0,
    )
    return create_react_agent(llm, [run_python])


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--question",
        default=(
            "Load sales.csv from /workspace, compute total revenue per month, "
            "and plot a line chart saved to /workspace/revenue.png."
        ),
        help="The task given to the LangChain agent.",
    )
    args = parser.parse_args()

    agent = build_agent()
    result = agent.invoke({"messages": [HumanMessage(content=args.question)]})
    print(result["messages"][-1].content)


if __name__ == "__main__":
    main()

# examples/langchain-integration/Dockerfile
# Stacks a Python data-science stack on top of cubesandbox-base so LangChain
# agents can execute pandas / numpy / matplotlib code inside the MicroVM.
ARG CUBE_BASE_IMAGE=ghcr.io/tencentcloud/cubesandbox-base:2026.16
FROM ${CUBE_BASE_IMAGE}

ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        python3 python3-pip python3-venv ca-certificates git \
    && rm -rf /var/lib/apt/lists/*

RUN python3 -m pip install --no-cache-dir --break-system-packages \
        pandas numpy matplotlib scikit-learn

WORKDIR /workspace

# Pre-seed a demo dataset so the example agent can run without external inputs.
COPY sales.csv /workspace/sales.csv

EXPOSE 49983

#!/bin/sh
# GPUWorks callable adapter for Project Maya's DeepSeek engine. See gpuworks_adapter.py
# for the arguments; the platform starts the container as
#   gpuworks-entrypoint.sh --model <mount> --host <bind> --port <port> --served-model-name <name> [args]
set -eu
home="${GPUWORKS_MAYA_HOME:-$(dirname "$0")}"
py="$home/.venv/bin/python"
[ -x "$py" ] || py=python3
exec "$py" "$home/gpuworks_adapter.py" "$@"

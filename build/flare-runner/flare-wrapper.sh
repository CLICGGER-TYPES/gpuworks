#!/bin/sh
# Hyperflare with the CUDA 13.2 forward-compatibility driver (cuda-compat-13-2,
# 595.58.03). The DGX Spark (GB10) cores replay CUDA graphs whose kernel-node
# attributes the R580 user-mode driver rejects, so on a host kernel driver older
# than 595 Flare loads the compat libcuda instead of the host's. On 595 or newer
# the host driver is used as is. FLARE_CUDA_COMPAT=0 turns the compat path off.
v=$(grep -o '[0-9]\{3\}\.[0-9]\{1,3\}\.[0-9]\{1,3\}' /proc/driver/nvidia/version 2>/dev/null | head -n 1)
if [ "${FLARE_CUDA_COMPAT:-1}" != 0 ] && [ -n "$v" ] && [ "${v%%.*}" -lt 595 ]; then
  export LD_LIBRARY_PATH="/usr/local/cuda/compat${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
fi
exec /opt/flare/flare "$@"

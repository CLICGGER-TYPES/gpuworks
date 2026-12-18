# HGGC vLLM SAIL runner

`Dockerfile.vllm-sail` builds the GWKS-545 candidate `hggc13.0-vllm0.34.0-r2` for Linux amd64. The digest-pinned r1 base already provides the SAIL PPU plugin and an empty vLLM wheel. The recipe builds the cuMem allocator against that base's PPU SDK and installs the extension in its vLLM virtual environment. The final image inherits the base's entrypoint, environment and Python packages.

## Build the internal candidate

From `build/runner-images/`, use an existing authorized isolated Buildx builder. Set `GWKS545_DOCKER_CONTEXT` and `GWKS545_BUILDER` to the verified context and builder. Check that no artifact has already been published at the destination tag before pushing.

```bash
docker --context "${GWKS545_DOCKER_CONTEXT:?Set the authorized Docker context}" buildx build \
  --builder "${GWKS545_BUILDER:?Set the authorized builder}" \
  --platform linux/amd64 --provenance=false --sbom=false \
  --file hggc/Dockerfile.vllm-sail \
  --tag registry.zstack.ai/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r2 --push .
```

The build checks source digests, the base vLLM and PPU plugin, the extension's exported entry points, and the existing `engine overlays` requirements. Its ELF checks need no device. Runtime validation checks the driver's actual allocator support.

## Verify on PPU before promoting the runner

1. Deploy a small supported model through GPUWorks with one replica on an idle ZW810E card, `sleepable: true`, and the explicit r2 image. Give it a unique served name and use that name in each chat request. Record the image digest, node kernel, instance UUID and container ID. Wait for Ready and confirm the engine runs with `--enable-sleep-mode`.
2. In that running container with its normal PPU bindings, run `/opt/vllm/.venv/bin/python -c 'from vllm.device_allocator.cumem import cumem_available; assert cumem_available'`. Send the same chat request twice with `temperature: 0`, `seed: 1` and `max_tokens: 64`. Record the response text and GPU memory as the awake baseline.
3. Call `POST /api/v1/deployments/{id}/sleep?level=1&mode=wait&wake_on_request=false`. Confirm the deployment reports asleep, GPU memory drops, and chat returns 503 while asleep. Call `POST /api/v1/deployments/{id}/wake`, wait for Ready, and compare the next chat reply with the baseline.
4. Repeat with `level=2`. Check the reported level, weight reload, response text, and instance and container identity across both cycles. Review the engine and deployment events for allocator failures, container exits or replica rebuilds.
5. Create a regular deployment from r2 with sleep disabled and verify a chat request. Delete the temporary deployments and confirm the card is free.

After the PPU run passes, publish the immutable r2 artifact, verify each registry digest, and update the matrix and generated image seed. The manifest stays on r1 until r2 meets these checks.

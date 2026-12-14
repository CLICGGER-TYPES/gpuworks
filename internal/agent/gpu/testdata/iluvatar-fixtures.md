# Iluvatar ixsmi fixtures

Captured read-only on 2026-12-07 from node `ilu-mr-v100-host` (hostname `test`,
linux/amd64), which serves sixteen Iluvatar Corex MR-V100 cards of 32 GiB each,
driver 5.0.0, ixsmi 5.0.0. No cards, driver settings or ECC mode were changed
to produce the captures.

- `iluvatar-query-gpu-info.csv` is the output of
  `ixsmi --query-gpu=index,name,uuid,pci.bus_id,memory.total,gpu.current.power.limit,driver_version,ecc.errors.uncorrected.volatile,ecc.errors.uncorrected.aggregate --format=csv,noheader,nounits`.
  UUIDs and PCI addresses are the values ixsmi reported; the sixteen rows are
  the whole inventory.
- `iluvatar-query-gpu-metrics.csv` is the output of
  `ixsmi --query-gpu=index,uuid,memory.used,memory.total,utilization.gpu,temperature.gpu,gpu.power.draw --format=csv,noheader,nounits`.
  It records card 0 holding 30826 MiB at capture time.
- `iluvatar-ixsmi-L.txt` is the same host's `ixsmi -L` listing. No test reads
  it; it documents the device-list format for reference.

The deployment evidence in the pull request comes from the same node: sixteen
cards in total, with cards 0-3 selected for the four-rank vLLM instance. The
fixtures cover the whole inventory; the deployment used a subset.

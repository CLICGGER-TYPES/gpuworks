# Run a Performance Evaluation and Read the Report

Once your model service can answer questions, run a performance evaluation with the built-in **Fixed-Length Random** workload. This tutorial sends requests to your chosen service at concurrency levels `1, 2, 4`, checks the success rate, time to first token, per-user output speed, and overall throughput, and then saves the report.

The screenshots show the English UI. The setup images use a `tutorial-performance-random-en` draft for the current service; the report image shows the preserved `tutorial-performance-random` run from 2026-10-20 with the same workload settings.

## Before You Begin

- You have permission to view deployments, create evaluations, and download reports.
- You have a running managed chat service that uses a non-reasoning model or has reasoning output disabled. Confirm that it streams answer text normally in **Playground → Chat**, and note the service name.
- Reserve an exclusive test window and pause other business requests and evaluations for this service. Load generation consumes service resources.

The screenshots and data use `tutorial-pd-qwen3-14b`, with the `Qwen/Qwen3-14B` model and vLLM `0.30.0`. Reasoning output is disabled for the service. Select your own service as you follow the steps; you do not need to complete another tutorial first.

The platform generates input for Fixed-Length Random. This workload helps you learn to generate load and read reports without preparing or uploading a dataset. Random input does not represent business questions, and this evaluation does not assess answer correctness.

## 1. Select the Service Under Test

1. Open **Inference → Evaluations** and click **New Evaluation**.
2. In **Choose Question**, select **Parameter Sweep**.
3. In **Set Target**, enter the following values and click **Next**.

| Field | Value |
|---|---|
| **Evaluation Name** | `tutorial-performance-random`, or a name of your choice |
| **Target** | **Managed Instance** |
| **Inference Service** | Select the service you confirmed is callable before starting; the screenshot uses `tutorial-pd-qwen3-14b` |
| **Load Origin** | **Server** |

![Evaluation target: select the managed service to test and set the load origin to Server](../assets/screenshots/en/tutorial-benchmark-random-target.png)

Load generated from **Server** passes through the service gateway and is then routed according to the deployment mode. The service in this example uses PD disaggregation; standard single-node and multi-replica services also work. If your service is missing from the list, return to its deployment details, confirm that its instances are running and awake, and test a call in the Playground.

## 2. Configure and Start the Built-In Random Workload

1. In **Configure Load**, set **Dataset** to **Fixed-Length Random** and enter the following parameters.

| Field | Value | Meaning |
|---|---|---|
| **Input Length (ISL)** | `128` | Target number of input tokens per request |
| **Output Length (OSL)** | `128` | Target number of output tokens per request |
| **Samples per Channel** | `10` | Each concurrent channel sends 10 requests in sequence |
| **Concurrency List** | `1,2,4` | Run three points in sequence, with 1, 2, and 4 requests in flight, respectively |

2. Expand **Advanced Settings** and check the following configuration.

| Field | Value |
|---|---|
| **Load mode** | **Fixed concurrency** |
| **Warmup requests** | `1` |
| **Fixed output length (ignore_eos)** | Selected |
| **Keep per-request details** | Selected |
| **Detail Limit** | `20 MB` |
| **Tokenizer Source** | **Automatic** |

![Random workload: ISL and OSL are both 128, concurrency levels are 1, 2, and 4, each channel sends 10 samples, and fixed output length is enabled](../assets/screenshots/en/tutorial-benchmark-random-load.png)

Fixed concurrency sends the next request whenever one completes. The three points send `10, 20, 40` measured requests, respectively, for a total of `70`. There is also `1` warmup request, whose results are excluded from the points. Fixed output length asks the engine to ignore early termination signals and generate the target length.

Automatic mode obtains the tokenizer from the target machine or model repository to generate random input of the target length. In this run, it resolves to `ms://Qwen/Qwen3-14B`. The chat template may add input tokens, so use the actual **ISL / OSL** in the report.

3. Click **Start Evaluation** to open the details page. In **Target Under Test**, check the service name and the `server` load origin.

> [!TIP] Queue Conflicting Evaluations Instead of Running in Parallel
> If a message says that this evaluation conflicts with one that has not finished, click the **Queue** button (it shows the position and the longest wait): this evaluation starts by itself once the earlier one ends. The list shows its position and which evaluation it is waiting for, and **Run lifecycle** on the detail page records how long it queued. Do not click **Start now anyway**: two evaluations sending load at once distort each other's measurements. If the service returns an error because it does not support `ignore_eos`, disable fixed output length and run again. Interpret the results using the actual OSL in the report; do not assume that every request generates 128 tokens.

## 3. Read the Report From Four Perspectives

1. Wait for the status to become **Completed**. Confirm that **Point Results** contains three rows for concurrency levels `1, 2, 4`, with total request counts of `10, 20, 40`, respectively.
2. Click **Customize Columns** and show **Concurrency**, **ISL / OSL**, **Total Requests**, **Success Rate**, **TTFT P50**, **Interactivity** (per-user output speed), and **Average Output Throughput**.
3. Review the four perspectives in the table below for each row, then compare how they change with concurrency.

| Perspective | Metric | Interpretation |
|---|---|---|
| Do requests succeed? | **Success Rate** | The proportion of successful requests at this point; check errors and details first if any requests fail |
| How long do you wait for the first token? | **TTFT P50** | The wait from sending a request to receiving its first token, including queueing and prompt processing; P50 is the median for this set of requests |
| How fast is output once the answer starts? | **Interactivity** | `1000 ÷ TPOT P50 (ms)`, in tok/s/user; excludes the wait before the first token |
| How many tokens does the whole service output per second? | **Average Output Throughput** | Total output tokens from successful requests at this point, divided by the time from the first request sent to the last request completed |

Do not substitute overall throughput divided by concurrency for per-user output speed. Even when overall throughput increases, the wait for an individual request's first token may grow. Read these metrics together.

The following measurements come from the `tutorial-performance-random` run on 2026-10-20. All three points have a `100%` success rate. Record your own service's values as you follow the tutorial.

| Concurrency | Successful / Total Requests | TTFT P50 (ms) | Per-User Output Speed (tok/s/user) | Average Output Throughput (tok/s) |
|---|---|---|---|---|
| `1` | `10 / 10` | `1561.21` | `31.38` | `20.04` |
| `2` | `20 / 20` | `1638.67` | `21.51` | `32.80` |
| `4` | `40 / 40` | `4878.68` | `16.59` | `41.07` |

```echarts {height="340px"}
title:
  text: "Concurrency 1 / 2 / 4: Throughput vs. Per-User Speed & TTFT P50"
  left: center
  textStyle:
    fontSize: 14
tooltip:
  trigger: axis
  axisPointer:
    type: cross
legend:
  bottom: 0
grid:
  top: 56
  left: 56
  right: 76
  bottom: 48
xAxis:
  type: category
  data:
    - "Concurrency 1"
    - "Concurrency 2"
    - "Concurrency 4"
yAxis:
  - type: value
    name: "tok/s"
    min: 0
    max: 60
  - type: value
    name: "TTFT P50 (ms)"
    min: 0
    max: 6000
series:
  - name: "Average Output Throughput (tok/s)"
    type: bar
    yAxisIndex: 0
    barMaxWidth: 44
    label:
      show: true
      position: top
    data: [20.04, 32.80, 41.07]
  - name: "Per-User Output Speed (tok/s/user)"
    type: line
    yAxisIndex: 0
    symbolSize: 8
    label:
      show: true
      position: top
    data: [31.38, 21.51, 16.59]
  - name: "TTFT P50 (ms)"
    type: line
    yAxisIndex: 1
    symbolSize: 8
    lineStyle:
      type: dashed
    label:
      show: true
      position: top
    data: [1561.21, 1638.67, 4878.68]
```

![Completed report: success rate, time to first token, per-user output speed, and overall throughput for three concurrency points](../assets/screenshots/en/tutorial-benchmark-random-results.png)

From concurrency `1` to `4`, average output throughput increases from `20.04` to `41.07 tok/s`, approximately `2.05` times the original value. Meanwhile, per-user output speed drops from `31.38` to `16.59 tok/s/user`, and median time to first token rises from `1.56` to `4.88` seconds. More overall output does not mean that every user receives a faster answer.

In this run, the actual average input length across the points is `145.10–147.43` tokens, and the output length is `128` tokens at every point. The target and actual input lengths differ, so record the actual lengths when reading the report.

If the task fails or only some points complete, check the errors and rerun it. If output tokens are present but both throughput and timing are `0`, retain the details for investigation; do not interpret this as zero latency. For more metrics, see [Run Evaluations and Interpret Reports](../how-to/benchmark.md#指标口径).

## 4. Save the Report

1. Choose **Export Report → Download Standalone HTML (with charts)**. Open the downloaded file and confirm that you can view all three points. Select **Download CSV** if you also need tabular data.
2. Expand **Run Parameter Snapshot** and click **Copy the complete parameter snapshot**. Save it with the report to retain the service, model, image, workload, and concurrency configuration.
3. To repeat the test, click **Run Again**, check the service and parameters, and start. When comparing two runs, record and control the conditions you intend to change.

**Completion criteria**: All three points finish; you can explain from the report whether requests succeed, how long the first token takes, how fast output is once generation starts, and the throughput of the whole service; and you save a report that you can reopen.

This small random workload teaches you how to run performance evaluations; it does not establish business capacity. To assess business capacity, first define acceptable success rates and response times. Then use representative business samples and input/output lengths, increase the request count, and repeat the tests.

<!-- translation-source-sha256: 55111fa29a428003fceee91df2adaad7f8309283f9d79053c8f5736662da3603 # Run a Performance Evaluation and Read the Report -->

<!-- translation-source-sha256: 74958de3bfa74ce454686d9d1cb7b845f139f77a8ed6b855da55286fd1ac78e5 ## Before You Begin -->

<!-- translation-source-sha256: 826f273e909923da1f8d36f6b055deda3bc93c4320a8dfe7c6faf7acc07cadf6 ## 1. Select the Service Under Test -->

<!-- translation-source-sha256: 5fb6288a3b4e573afd3cd7dbdc6f248d628df8b27a23f958dd0364920cb5f943 ## 2. Configure and Start the Built-In Random Workload -->

<!-- translation-source-sha256: 9aef2be477c6057d8683c3291fb2171d187a38237f5e17169e08cc703c929593 ## 3. Read the Report From Four Perspectives -->

<!-- translation-source-sha256: 9396ea6609ef74d192d68c2fb81a245777c736b684b352615a5075e3d0ea2a7e ## 4. Save the Report -->

<!-- translation-localized-code-block: 6ccfc39806f33d413ceb03612a226ec975f613f3f74167eacdf618997225a516 4f0e0b144c9190f68a01f47fd385c829c5256846671012ebae464790ef0c1552 -->

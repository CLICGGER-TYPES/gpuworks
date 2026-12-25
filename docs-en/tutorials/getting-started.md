# Install GPUWorks and Deploy Your First Model

**Use case**: Install GPUWorks for the first time, connect a GPU node, and deploy a chat model.

**Prerequisites**: The Linux hosts, permissions, and network access listed below. This tutorial does not cover upgrading an existing environment.

**Goal**: Call `Qwen/Qwen3-1.7B` through the OpenAI-compatible API and receive a model response.

Screenshots in this tutorial show the English UI.

```infographic {height="220px"}
infographic list-row-simple-horizontal-arrow
data
  title Deploy Your First Model From Scratch
  items
    - label 1. Install Control Plane
      desc Start the server and web console
    - label 2. Connect a Node
      desc Run the command to install the agent
    - label 3. Deploy a Model
      desc Register, download, and launch service
    - label 4. Call the Model
      desc Create a token and verify /v1 response
```

## Before You Begin

If these hosts already run another inference platform, or you plan to reuse its GPUs, first follow [Replace an Existing Inference Platform](../how-to/install-server.md#替换已有推理平台) to back up the environment, stop the old services, and check port and GPU occupancy. Then begin this tutorial. The installation command does not automatically take over the old platform.

| What you need | Description |
|---|---|
| Control plane host | Linux x86_64 + systemd, with Bash, curl, tar, sha256sum, and sudo privileges. The browser and GPU node must be able to reach port 8800 on this host. The control plane provides resource management, the web console, and the inference endpoint |
| GPU node | A Linux x86_64 + systemd host dedicated to this experiment, with no other GPUWorks agent installed. It needs curl, root access or passwordless sudo, and local disk space for models and images |
| GPU and driver | This example uses a GeForce RTX 4090 (48 GiB), NVIDIA driver ≥ 580, and a GPU recognized by `nvidia-smi`. For other models, confirm compatibility with the recommended template |
| Runtime environment | Use Docker when available; otherwise, the agent uses built-in runveil. The driver, GPU, and inference image must be compatible. Check the configuration evaluation before deploying |
| Network | The control plane host can download GPUWorks release packages. Both the control plane and the node can access ModelScope, and the node can access the inference image registry. For offline environments, use [Offline Deployment](../how-to/deploy-offline.md) instead |

> [!TIP] GPU Memory Capacity
> The demo machine in this tutorial uses a 48 GiB RTX 4090. Standard 24 GiB GPUs (such as a standard RTX 4090, RTX 3090, or L4) can also run `Qwen3-1.7B` smoothly without changing the context length or GPU memory settings in this tutorial.

The control plane and GPU node can share a host; still run each command in the location specified below. Model and image download times depend on network and disk speeds.
For a local Mac trial, see [Run Your First Local Model on a Mac](mac-local-model.md). For Linux environments without sudo or systemd, see [Install and Upgrade the Control Plane](../how-to/install-server.md).

This tutorial uses `host3` as the node display name; you do not need to change the operating system hostname. Enter model, deployment, and token names in the corresponding steps.

## 1. Start the Server

Choose one method to start the control plane. A permanent deployment writes a systemd unit, runs persistently in the background, and uses `/opt/gpuworks/server` as the default directory. The one-line installer automatically selects the fastest source, downloads, and verifies the package; for manual download and verification steps, see [Install and Upgrade the Control Plane](../how-to/install-server.md).

```bash {tab="One-Line Install (Recommended)" group="install" value="script"}
bash <(curl -fsSL https://dl.gpuworks.ai/get.sh) --addr 192.0.2.10:8800
```

```bash {tab="Manual Install" value="manual"}
./gpuworks install --addr 192.0.2.10:8800
```

```bash {tab="Foreground Trial" value="foreground"}
./gpuworks serve --addr :8800 --data ./data
```

This tutorial uses `192.0.2.10` to represent the server host address (an example address reserved for documentation). Replace it with your host's IP address when running the commands.

**Expected result**: The install command prints an installation summary at the end, including the access URL and initial admin password. For either startup method, `curl http://192.0.2.10:8800/healthz` returns `{"status":"ok",...}`.

The first startup creates an admin account. Its password is recorded in `initial-credentials` (`0600` by default; `0660` for the trusted Linux platform group) in the data directory and is also printed once in the installation summary.
Open `http://192.0.2.10:8800` in your browser and sign in as admin. Change the password, then delete that file. By default, the UI follows your browser language;
choose English in the upper-right corner to match this tutorial.

## 2. Connect a Node

Open “Compute Nodes” in the left menu and click “Add node” in the upper-right corner. This tutorial uses the broadly applicable curl method: set “Does the target machine support SSH?” to
“SSH unavailable”, enter `host3` for “Node name”, and leave “Connection direction” as “Agent-initiated connection”. “Management node address” is prefilled with the address currently used by your browser (you can also change it to
a domain name or reverse proxy address). Then click “Create node and generate command”.

![Add a node](../assets/screenshots/en/tutorial-add-node.png)

Copy the generated command and run it on the GPU node (the command already includes this node's unique token):

```bash
curl -fsSL http://192.0.2.10:8800/install.sh | sh -s -- \
  --server http://192.0.2.10:8800 --token <node-token>
```

By default, the agent initiates an outbound connection to the server, so the node needs no open inbound port. If the node cannot connect outbound to the server, but the server can directly reach the node's listening port, use the
[server_dial Connection Guide](../how-to/connect-nodes.md) instead.

**Expected result**: Return to “Compute Nodes”. Within a few seconds, the status changes to “Online”, and the page shows the GPU model and count, driver version, memory, and CPU.
Click “Details” at the end of the row to see the runtime (docker / runveil), agent version, network addresses, and other information.

![Compute Nodes list: locate your node and check its Online status; the screenshot includes other example nodes](../assets/screenshots/en/nodes.png)

If the node stays offline, see “Node Stays Offline” in the [Troubleshooting Guide](../how-to/troubleshooting.md).

## 3. Register and Download a Model

> [!TIP] Register-First vs. One-Click Deploy From Inference Templates
> You can also deploy in one click directly from **Inference Templates** and let the platform download model weights automatically when starting the instance, which works well for a quick single-node trial. This tutorial registers and downloads the model to the node first so you can verify network and disk readiness up front and reuse the cached weights in later co-located, multi-node, or redeployed setups.

### Register the Model

1. Open **Models** in the left menu and click **Register model**.
2. Select **ModelScope** as the **Source**, enter `Qwen/Qwen3-1.7B` as the **Source ID**, and enter `dgpu-demo-a-ms` as the **Name**.
   Leave **Advanced options → Revision** blank to use the default branch.
3. Click **Confirm registration**, then check the name and source ID in the model list.

![Model registration form: check the model source, source ID, and registered name](../assets/screenshots/en/tutorial-register-model.png)

Figure: Select ModelScope as the source and enter `dgpu-demo-a-ms` as the name.

Registration only records model information; you must download the weights separately. `dgpu-demo-a-ms` is an example name and does not enable dGPU. You can reuse this model and the vLLM image in later deployments.

### Download to the Node

1. On the `dgpu-demo-a-ms` model card, click **Download to…**. The download icon tooltip is **Download from the model source to a storage**.
2. For **Storage**, select the local storage used by the node (if only one writable local storage is available, it is selected automatically and this field is hidden).
3. Under **Nodes**, select only `host3`, then click **Download**.
4. Click the model name, find `host3` under **Model files** in the details, and wait for the download to finish and the status to become **Available** before continuing.
   **Download started** only means the task has been submitted.

![Model files page: check the target node, file status, and download progress](../assets/screenshots/en/tutorial-model-ready.png)

Figure: Confirm that the model files on host3 are “Available”.

## 4. Create an Inference Token

1. Open **API Tokens** in the left menu and click **Create inference token** in the **Inference tokens** section.
2. In the **Create API token** page, enter `tutorial-qwen3-17b` as the name and click **Create**.
3. In the **Save this API token now** page, click **Copy API token**, save the full value securely, then click **I have saved it**.

**Completion criteria**: `tutorial-qwen3-17b` appears in the list, and you have saved the full token beginning with `gw-`. The list only shows a prefix, which cannot be used for requests.

> [!IMPORTANT] `/v1` Requests Are Rejected Without a Token
> A fresh server ships with no tokens, and the `/v1` inference gateway requires an inference token beginning with `gw-` by default; until you create your first token, it refuses every inference request. Tokens beginning with `gwp_` are **Platform API tokens** for management APIs and are not used in this tutorial.

## 5. Deploy the Model

1. Open **Inference Services** in the left menu, click **Create Deployment**, and use **Quick Deploy**. Select `dgpu-demo-a-ms` as the **Model** and NVIDIA as the **Target accelerator**.
2. Under **Recommended Inference Template**, select **Qwen3-1.7B → general · vllm · balanced**. The image should be `gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4`.
   If **Use a registered model?** appears, select `dgpu-demo-a-ms` with the **MS** and **1 node** labels, click **Use this model and deploy**, and check the selected model after returning.
3. Enter `tutorial-qwen3-17b` for both **Deployment Name** and **Public Model Name**. The latter is used as `model` in requests.

![Model deployment form: check the model, target chip, inference template, and deployment name](../assets/screenshots/en/tutorial-deploy-model.png)

Figure: Keep the deployment name and public model name identical.

4. In the **Nodes** section, select **Single node** and **Manual**, then select `host3` and the idle **GPU 0**. Keep the replica count at `1`.
   Leave **dGPU Memory (GiB)** blank (use the full GPU), and turn off **Sleepable**. Set **Maximum Context Length** to `2048` and **GPU Memory Utilization** to `0.90`; keep template values for the other settings.

![Node selection form: check the target node, GPU, and configuration evaluation on the right](../assets/screenshots/en/tutorial-deploy-node.png)

Figure: Select GPU 0 on host3 and check the configuration evaluation on the right.

5. Wait for **Configuration Evaluation** to finish. Check the node, GPU, image, and GPU memory, and confirm there are no errors blocking deployment.
6. Click **Deploy**, open `tutorial-qwen3-17b` in **Inference Services**, and check model preparation, image pulling, and instance startup progress.

**Completion criteria**: Both the deployment and instance are **Running**. The first startup downloads the image and loads the model; wait for it to finish.
In the next step, verify the inference API with a real request.

![Inference Services: tutorial-qwen3-17b is running and healthy, with 1/1 replicas](../assets/screenshots/en/tutorial-deployment-ready.png)

Figure: Confirm that the deployment is “Running”, the health check is healthy, and the replica count is `1/1`.

## 6. Call the Model and Verify the Response

Open a terminal on a machine that can reach the control plane. Choose either method below, replace the URL, and run it. When prompted, paste the full inference token from step 4 (input is hidden).

```bash {tab="curl" group="client" value="curl"}
GPUWORKS_URL=http://192.0.2.10:8800
read -r -s -p 'Paste your inference token: ' GPUWORKS_API_KEY
printf '\n'
curl -sS -w '\nHTTP %{http_code}\n' "$GPUWORKS_URL/v1/chat/completions" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"tutorial-qwen3-17b","messages":[{"role":"user","content":"Please introduce yourself in one sentence."}],"max_tokens":256,"chat_template_kwargs":{"enable_thinking":false}}'
unset GPUWORKS_API_KEY
```

```python {tab="Python (OpenAI SDK)" value="python"}
# pip install openai
from getpass import getpass
from openai import OpenAI

client = OpenAI(
    base_url="http://192.0.2.10:8800/v1",
    api_key=getpass("Paste your inference token: "),
)
resp = client.chat.completions.create(
    model="tutorial-qwen3-17b",
    messages=[{"role": "user", "content": "Please introduce yourself in one sentence."}],
    max_tokens=256,
    extra_body={"chat_template_kwargs": {"enable_thinking": False}},
)
print(resp.choices[0].message.content)
```

The example request asks the model to introduce itself in one sentence and disables Qwen3 thinking mode to make a short response easier to check. **Final verification** requires both of the following:

- The request succeeds (`curl` ends with `HTTP 200`; the Python script returns without error).
- `choices[0].message.content` in the returned response contains an answer; its content does not have to match the example.

A “Running” status alone, or an HTTP error response, does not count as completion.

You can also select `tutorial-qwen3-17b` under **Playground → Chat**, enter “Please introduce yourself in one sentence.”, and click **Send** to view the response.

![Playground: tutorial-qwen3-17b has returned an actual response](../assets/screenshots/en/tutorial-model-answer.png)

Figure: The model name matches the public model name entered during deployment, and the response to this question appears below.

## Next Steps

- Run two models on one GPU at the same time: [Run Two Models on One GPU](one-gpu-two-models.md)
- Understand each field in the deployment form: [Deploy Models and Interpret Scheduling Results](../how-to/deploy-models.md)
- Explore the entire console: [Console Page Tour](../reference/web-ui-tour.md)
- Choose the right combination of features: [Choosing Features: dGPU, Sleep/Wake, Multiple Nodes, Replicas, and PD](../explanation/choosing-features.md)
- Before going into production: [Production Deployment](../how-to/deploy-production.md)

<!-- translation-source-sha256: 809835708077193f0805914da1d3aa61ca2f3c79f3e42623d7baf6b78b141efa # Install GPUWorks and Deploy Your First Model -->

<!-- translation-source-sha256: 4113723554aded2ea5d7462c39f108e00303b8d227d9139056a893a6da78f65f ## Before You Begin -->

<!-- translation-source-sha256: ba5d9a16412d3a0688db968383228f681d8edafffb334577b6d3322e80fefb2d ## 1. Start the Server -->

<!-- translation-source-sha256: c28b173dafab9b83847d1b2b3b9dd263a4c82643f34212ee1a24f88e853f7869 ## 2. Connect a Node -->

<!-- translation-source-sha256: f21ce6d327c382774bb751983f6fc070395e70aa41c9e5a8e4a599b191588e97 ## 3. Register and Download a Model -->

<!-- translation-source-sha256: 883b48ca84fc3533ce5ddf8e6f7df3fdf68d79ac9bab87f107e4b8d337c64e4a ### Register the Model -->

<!-- translation-source-sha256: 5b113bb77054fcf5c0fe7697207604810e0f946ebdf93aca9f371c15b811a267 ### Download to the Node -->

<!-- translation-source-sha256: 0b86a1f8c3ee55d4ee3e24e28d45407ebd064efb003ec0035fc21cbac889d911 ## 4. Create an Inference Token -->

<!-- translation-source-sha256: 481a689060b21382ad63259425df5cbbb43edaf67c2600d2ff2cf06898a973be ## 5. Deploy the Model -->

<!-- translation-source-sha256: 3edb415ab38886dfeee7553224ec62292ebdddc53e60039e3389aaa108350b16 ## 6. Call the Model and Verify the Response -->

<!-- translation-source-sha256: b91e4a2f03ec21487cfaa1e9610b1a52e4df922fb1be928ed11d29f3c340de06 ## Next Steps -->

<!-- translation-localized-code-block: 67a909cee93b54be65825f9c5da0b6b4eafd15081144a904900a85136e7db1fc 27799eb2a181dff558873570dde36d49edb833ce2812daafbb1800de330d2c5d -->

<!-- translation-localized-code-block: 78b2f97d3caa8a77f95998c8aa0dbd2d0d224e79b2c070872b86fd8b92938b4b d51788efe5f2cba97ac25784bf7b815dc34d18e30b31026345e1fccabc167514 -->

<!-- translation-localized-code-block: a402767a4453bdb9c224145b27c239d04599e6975c36499662839757292bb4e4 e764873ab2c969bc73fc6078a4e712973ab17ab4c51a83826501e3388dfa3694 -->

<!-- translation-localized-code-block: f93c64a19e36b4aecc30f28fa70193f5819a290c58747957c9e2991d5011e2a4 93aa815826ac83d31f104ee64148b1aee788ef3b4ef0665c89b0509ca4f01105 -->

<!-- translation-localized-code-block: 76d7aa64cb05f818fc4317e2d5dc58180c460d08a8abb11aafc8fb9039e32a43 fb1d3bb043e8483a5da8b6be8f4234bf17f36b43734b240277a9fde18a04c98a -->

<!-- translation-localized-code-block: 40f6d1a9650c594efedf0dbb614839f94a43f4abbdeea94626803b0b9b7985ff 0afbd4fb0cac8c5c51aac981cb9af03d8b953f155e68799e3e80229913c69bfe -->

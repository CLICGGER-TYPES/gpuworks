# Deploy GPUWorks on Alibaba Cloud ACS with T-Head PPU

This guide explains how to deploy the GPUWorks control plane on Alibaba Cloud Container Compute Service (ACS), rent 1, 8, or 16 T-Head PPU-ZW810E accelerators with per-second pay-as-you-go billing, onboard them into GPUWorks, and serve models over a public endpoint.

**When to use this guide**: You want on-demand T-Head PPU capacity in the cloud for LLM inference, billed by the second with no bare-metal procurement or host maintenance.

Because ACS runs Serverless containers without DaemonSet or privileged container support, this workflow does not use **Connect Kubernetes Cluster**. Instead, the GPUWorks control plane and each PPU compute node run as standalone container workloads: each PPU node connects back to the control plane over an internal load balancer and automatically launches inference engines inside the container with the unprivileged [runveil runtime](../explanation/runveil-and-udocker.md). Every step can be completed in the web console by clicking and pasting ready-made templates.

![Overall architecture for deploying GPUWorks and onboarding T-Head PPU nodes on Alibaba Cloud ACS](../assets/screenshots/acs-ppu-01-arch.png)

## 1. Create an ACS Cluster

Open the Alibaba Cloud ACS console and verify at the top of the **Clusters** page that **GPU Pay-As-You-Go**, **GPU Capacity Reservation**, and **CPU Pay-As-You-Go** are all enabled.

![ACS cluster list showing enabled pay-as-you-go service statuses](../assets/screenshots/acs-ppu-02-service-enabled.png)

Click **Create Cluster**, select a region that offers PPU810E (such as China North 6 Ulanqab, China North 2 Beijing, China East 2 Shanghai, or China East 1 Hangzhou), and keep the default latest Kubernetes version. Check these three settings under **Network** and **Components**:

- **VPC and SNAT**: Select **Auto Create** for VPC and check **Configure SNAT for VPC**. ACS automatically creates a NAT gateway, EIP, default route, and SNAT entries; without SNAT, nodes cannot pull inference images or model weights from the public network.
- **Select the zone with Resource Recommendation**: Open the **Resource Recommendation** dropdown and choose **GPU → PPU810E**. The console displays recommended zones and filters the zone selector automatically. PPU stock varies by zone and over time, so follow the recommendation.
- **Do not install Ingress**: Set **Ingress** to **Do Not Install** and leave the remaining component options at their defaults. This setup exposes the control plane via LoadBalancer Services.

![ACS network configuration showing the PPU810E resource recommendation dropdown](../assets/screenshots/acs-ppu-03-reco-ppu810e.png)

![Recommended availability zone automatically selected for PPU810E](../assets/screenshots/acs-ppu-04-zone-snat.png)

Click create and wait about 4 minutes for the cluster to become **Running**. ACS charges no cluster management fee; you pay only for the pay-as-you-go NAT gateway, load balancers, cloud disk, and running workloads. Open **Cluster Information → Basic Information** to view the VPC, vSwitch, security group, and public NAT gateway created for the cluster.

![ACS cluster basic information and networking resource IDs](../assets/screenshots/acs-ppu-05-cluster-overview.png)

## 2. Deploy the GPUWorks Control Plane

Inside the ACS cluster, go to **Workloads → Deployments** in the left sidebar and click **Create from YAML**.

> [!TIP] Control plane manifest
> Download or open the template: <https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/server-full.yaml>
>
> Replace only `<管理员密码>` at the top of the file with your own admin password, clear the sample YAML in the editor, paste the file, and click **Create**.

Submitting this template creates 5 resources in one step:

| Created Resource | Purpose |
| --- | --- |
| Admin password secret | Stores your custom console admin password |
| 40 GiB pay-as-you-go disk | Persists GPUWorks data across restarts |
| GPUWorks control plane | 2 vCPU / 4 GiB general-purpose container that installs automatically on first boot |
| Internal endpoint `gpuworks-internal` | Internal CLB listening on port 8800 for private PPU node registration |
| Public endpoint `gpuworks-public` | Public CLB listening on port 80 and forwarding to 8800 for browser and API access |

The template automates installation and startup; wait about 1 minute on first launch. Then open **Network → Services**, scroll right to the **External IP** column, and record both addresses:

- **Public console address**: The external IP of `gpuworks-public`. Open `http://<public-ip>/` in your browser and sign in with username `admin` and the password you set. The public listener uses port 80 only, so use `http://`.
- **Internal node onboarding address**: The private IP of `gpuworks-internal`, formatted as `http://<internal-clb-ip>:8800` for the next step.

![ACS Services list showing external IPs for gpuworks-internal and gpuworks-public](../assets/screenshots/acs-ppu-06-services-endpoints.png)

> [!NOTE] Access control and existing control planes
> The public CLB is reachable from the internet as soon as it is created. Configure an access control allowlist on its port 80 listener in the Alibaba Cloud CLB console to restrict source IPs. If you already run an externally reachable GPUWorks control plane, skip this section and enter your existing server URL in the steps below.

## 3. Add a Node in GPUWorks and Copy Its Token

Sign in to the GPUWorks console, open **Nodes → Add Node**, and fill in the form:

- **SSH Available**: Select **No SSH**
- **Node Name**: Enter a recognizable name such as `acs-ppu-1`
- **Connection Direction**: Keep **Agent initiates connection**
- **Server Address for Node**: Enter the full internal CLB URL including `http://` and `:8800` (for example `http://172.23.95.5:8800`); do not use the public IP
- **Advanced → Start with systemd**: Turn this switch **off**

![GPUWorks Add Node drawer showing No SSH mode, internal CLB URL, and generated command](../assets/screenshots/acs-ppu-07-add-node.png)

After creating the node, the bottom of the drawer displays a generated install command. You do not need to run this command manually in a terminal; simply copy the string after `--token` to paste into the node template in the next step. Repeat this step to mint a separate token for each PPU node you add.

## 4. Launch a PPU Node and Onboard Automatically

Return to the ACS console under **Workloads → Deployments → Create from YAML**, and download the template matching the GPU count you need:

- **1-card template**: <https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-1card.yaml>
- **8-card template**: <https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-8card.yaml>
- **16-card template**: <https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-16card.yaml>

Edit only the two placeholders under `env`: replace `<内网 CLB IP>` with your internal CLB IP while keeping `:8800`, and replace `<节点 Token>` with the token copied in the previous step. Paste the YAML into ACS and click **Create**. Agent installation and supervision are built into the template, so no manual commands are required.

Keep three details in mind before launching:

- **Region-specific image registry**: ACS injects device nodes into containers without `ppu-smi` or userspace driver libraries, so the templates use Alibaba Cloud's official VPC-hosted `egslingjun/inference-xpu-pytorch` image for sub-second cached startup. The templates default to Ulanqab (`cn-wulanchabu`); for Beijing, Shanghai, or Hangzhou clusters, replace `cn-wulanchabu` in the image URL with the matching region ID.
- **Shared memory and ephemeral disk**: Each template enlarges `/dev/shm` to 32 GiB or more and allocates 200–500 GiB of ephemeral storage for runner images and model weights. The first 30 GiB of ephemeral storage is free and excess capacity is billed pay-as-you-go; ephemeral storage is wiped when a workload is recreated.
- **Card counts and estimated hourly rates**: ACS requires fixed vCPU and memory combinations per GPU count, which are preconfigured in the templates:

| Cards | Preconfigured Spec | Ephemeral Disk | Estimated Pay-As-You-Go Rate (Mainland China) |
| --- | --- | --- | --- |
| 1 card | 10 vCPU · 64 GiB · 32 GiB shm | 200 GiB | ~¥17 / hr |
| 8 cards | 64 vCPU · 512 GiB · 128 GiB shm | 300 GiB | ~¥138 / hr |
| 16 cards | 128 vCPU · 1024 GiB · 256 GiB shm | 500 GiB | ~¥275 / hr |

Workloads typically enter the running state in 40–90 seconds. Wait another half minute, then check **Nodes** in GPUWorks to confirm `acs-ppu-1` is **Online** with **1× PPU-ZW810E** detected automatically.

![GPUWorks Nodes list showing acs-ppu-1 online with 1x PPU-ZW810E](../assets/screenshots/acs-ppu-08-node-online.png)

## 5. Deploy a Model and Verify Inference

Once the node is online, open **Inference Templates** in GPUWorks and search for your model. GPUWorks automatically filters profiles compatible with PPU-ZW810E; click **Deploy** and select **ModelScope** as the weight source in Mainland China.

Before submitting, GPUWorks runs **Configuration Evaluation**, breaking down per-card VRAM usage and estimated KV cache capacity while previewing the final engine launch command. Confirm evaluation passes and click **Deploy**.

![GPUWorks pre-deployment configuration evaluation and launch command preview](../assets/screenshots/acs-ppu-09-deploy-eval.png)

When multiple nodes run in the same VPC, GPUWorks automatically syncs runner images from an existing node instead of pulling large images from the public internet again.

![GPUWorks 8-card tensor parallel deployment syncing runner image from acs-ppu-1](../assets/screenshots/acs-ppu-10-tp8-sync.png)

Once the service under **Deployments** reaches **Running**, click **Open Playground** on the right side of the row to chat with the model directly in your browser.

To integrate with application code or an external OpenAI-compatible client, create a `gw-` API key under **API Keys** and send a request to your public endpoint:

```bash
curl http://<public-clb-ip>/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer gw-xxxxxxxx" \
  -d '{"model":"qwen3-8b","messages":[{"role":"user","content":"Introduce yourself in one sentence. /no_think"}]}'
```

## 6. Network Troubleshooting, Adding Zones, and Stopping Costs

### Load Balancers and Adding Another Zone

After deployment, the Alibaba Cloud CLB console lists 3 instances: the port 80 public CLB for console and inference traffic, the port 8800 internal CLB for PPU node onboarding, and the port 6443 private CLB belonging to the cluster API server (do not delete it).

![Alibaba Cloud CLB console showing the three load balancer instances](../assets/screenshots/acs-ppu-11-clb-list.png)

If a multi-card request reports out-of-stock in the current zone, add another zone in three steps:

1. In the VPC console, create a new vSwitch with a non-overlapping CIDR block in another availability zone.
2. In the ACS console under **Configurations → ConfigMaps**, switch to namespace `kube-system`, edit `acs-profile`, and append the new vSwitch ID to `vSwitchIds` (comma-separated).
3. In the public NAT gateway console under **SNAT Management**, add a new **vSwitch-level** SNAT entry for the new vSwitch. Without this entry, workloads schedule in the new zone but cannot reach the internet to pull images or weights.

![NAT gateway SNAT table configured per vSwitch](../assets/screenshots/acs-ppu-12-snat-vswitch.png)

### Quick Troubleshooting

| Symptom | Common Cause | Resolution |
| --- | --- | --- |
| Cannot open public console | Browser used `https://` | Open `http://<public-ip>/` explicitly |
| Agent logs time out on port 80 | Missing `:8800` in server URL | Edit `GPUWORKS_SERVER` in ACS **Deployments** to add `:8800` and save |
| Node is online with no GPUs | Image lacks `ppu-smi` | Use the official PPU inference image provided in the templates |
| New zone cannot pull images | New vSwitch has no SNAT entry | Add a vSwitch-level SNAT entry in the NAT gateway |

### Pausing Charges and Cleanup

- **Keep the environment while pausing GPU billing**: In ACS under **Workloads → Deployments**, click **Scale** on the PPU node and set replicas to `0`. PPU charges stop immediately while the control plane, 40 GiB disk, and GPUWorks node record remain intact; scale back to `1` to reconnect in about 1 minute.
- **Delete all resources**: Delete the cluster from the ACS **Clusters** list and check the options to release the NAT gateway, CLBs, and EIPs. Then verify in ECS **Block Storage** that the 40 GiB pay-as-you-go disk is deleted, and clean up any manually added vSwitches or SNAT entries in the VPC console.

<!-- translation-source-sha256: 46327a53512e4fea96477deece463ea3b01fa351656964a199e3ea38bacdf7d7 # Deploy GPUWorks on Alibaba Cloud ACS with T-Head PPU -->

<!-- translation-source-sha256: a1f99fa1e5e6b22b4d311bb320c22027965d1499508a3dd7cdd8d99eb858e0f8 ## 1. Create an ACS Cluster -->

<!-- translation-source-sha256: 14f49108229c3b6139afe0cad3494273b08b9bca0fa1fca9de1d6eec0a7155cc ## 2. Deploy the GPUWorks Control Plane -->

<!-- translation-source-sha256: 7fc21dd3772fde180536c4815d7910b3bc4da0b369d3dd68076cef8b7df34cc0 ## 3. Add a Node in GPUWorks and Copy Its Token -->

<!-- translation-source-sha256: 15fd43575c9240941dd3b3d1745783b8e2dd4b0980f7b6833f07b5292b1fd514 ## 4. Launch a PPU Node and Onboard Automatically -->

<!-- translation-source-sha256: 951272629c3c242a88fea2c52bbdc154c2cf533ba3d0c9df88abe88b44c479fb ## 5. Deploy a Model and Verify Inference -->

<!-- translation-source-sha256: f835aa7a5f477a3e34fae7e304e1b83fcdd943e205e8e5e909c7fa8798933628 ## 6. Network Troubleshooting, Adding Zones, and Stopping Costs -->

<!-- translation-source-sha256: 8efe7d1389895c5ebd181082209ccf5d0e7f5d58951fdbba8b92969ad698500d ### Load Balancers and Adding Another Zone -->

<!-- translation-source-sha256: 193c74e3a1180057a6d29bfe9630f8f0bf988d751982afe36b5e0362e356ab37 ### Quick Troubleshooting -->

<!-- translation-source-sha256: 6c85adfee3c6ee063d2ac73cfa7e626e388eba545265d0d8d4b4df4ac19caa32 ### Pausing Charges and Cleanup -->

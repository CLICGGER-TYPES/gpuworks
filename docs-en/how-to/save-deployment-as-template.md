# Save a Deployment as an Inference Template

**When to use this**: you have a model running in GPUWorks (the service is up and its API answers) and want to turn that configuration into an inference template, to reuse it yourself or on another cluster, or to contribute it to the official catalog, without writing `model.yaml` by hand.

An export includes a test record. Ordinary deployments produce editable YAML. Deployments using packaged assets produce a template archive with the configuration and original files.

The deployment must be running with every participating instance ready. Signed-in users can download ordinary YAML. Downloading a package with assets and saving to the catalog require permission to manage templates.

An ordinary multi-node deployment saves the number of nodes per replica, TP, PP and the replica count. A PD deployment saves the transport mode, fallback and KV load failure policies, and each role’s parallelism, nodes per unit and initial units. Choose nodes again when deploying the template. Every participating rank must be ready. Generation probes of PD deployments use both stages.

## Where the data comes from

| Template field | Source |
|---|---|
| `image` | The image the instance actually runs |
| `args` | The deployment's launch arguments: form fields, template arguments and user arguments together, written the way the engine actually builds its command line; arguments the platform injects itself (model path, port, served name, TP/PP, distributed arguments) are not written |
| `env` | The source template's environment variables; variables the deployment added itself are not exported by default, see below |
| `gpus` | The vendor and model of the instance's cards, the model written as a pattern that matches only that model (such as `^NVIDIA H20$`) |
| `weights` | A deployment made from a template keeps the template's weight sources; a public-repository custom deployment keeps the commit its instance reads; a local registration keeps its logical weight identity without a host path or an invented commit |
| `model_config`, `context_length`, `input_modalities` | Current catalog model metadata for a template deployment (estimation facts that may change with catalog updates), or the registered model row's config.json and metadata for a custom deployment; these are not claimed to be a launch-time snapshot |
| `api` | The API declaration in the instance's immutable launch record, used to choose operation checks |
| `kv_bytes_per_token` | Written only when there is a reliable source: the source template, or the catalog's value for the same model. Otherwise it is left out and a comment says so |
| `placement` | A deployment made from a template keeps the template's; a custom deployment states none, so estimation and scheduling decide the card count, and the tested card count and memory per card go into a comment. A deployment on a manual command is pinned to the tested card count, see [Custom launch commands](#自定义启动命令) |
| `entrypoint`, `manual_command` | The launch command the deployment changed itself, see [Custom launch commands](#自定义启动命令) |

One success proves one card model, so `gpus` matches only the tested model; widening it to more models is an explicit edit by you or the reviewer. A dGPU memory limit is this deployment's resource choice, not a requirement of the model, so it only goes into a comment.

Export checks one running instance for a single-node deployment and every role and rank for a distributed deployment. If an instance changes during probing or the current configuration differs from the running launches, apply the configuration and retry. Later catalog updates do not replace the executed weights, pre-start script, topology or API declaration.

## In the console

On the Deployments page, find the running deployment, open the More menu at the end of its row and choose Save as template. The dialog tests the API first, then shows:

- **API checks**: the result for each operation; an operation that was not tested says why.
- **What the template states and what is missing**: the same facts as the comments at the top of the YAML, such as the card it was verified on, the placement left out, or the missing KV cost per token.
- **Environment variables left out**: tick the ones that are really needed and hold no secret, then choose Rebuild.
- **Template YAML** is editable unless the deployment uses packaged assets. In that case the preview is read-only. Download template package and Save to catalog use the same full archive.

You can copy the test record. Failed checks prevent saving. After saving, the dialog links to the template. The steps below use the API.

## Reuse registered local weights

A model registered from a local directory can also be saved. The template keeps engine settings and uses the existing weight-source structure to reference the registered model's `source_id`:

```yaml
weights:
  quantization: bf16
  sources:
    - local: company-tuned-model
```

`local` is not a download provider. Its value is a registration identity, not an absolute path, URL or database ID. Names containing spaces receive a stable catalog `model_id` without changing the weight identity. The template contains no weight or image files. Register local weights with the same identity before using it on another cluster.

After an administrator chooses Save to catalog, find the model by name or weight identity and select the saved spec to deploy it again. The saved template is independent of the source deployment. Save before deleting; an already deleted deployment cannot automatically recover its parameters. An absent local registration is refused during deployment resolution with 400 `MODEL_SOURCE_UNAVAILABLE`, without first creating an empty downloadable model or substituting a public repository with the same name. Existing evaluation, storage-permission and sync-group rules still decide whether registered copies are readable or can be copied; none are bypassed.

Deployment-added environment variables remain excluded by default. The local-weight notice is included in the YAML comments and test record as well as the UI, making clear that the template references files rather than bundling them.

## 1. Export

```bash
curl --silent --show-error -X POST \
  -H "Authorization: Bearer $TOKEN" \
  http://<server>/api/v1/deployments/<deployment-id>/catalog-template
```

Before writing the template, the server sends the smallest request to each chat, completions, embeddings and System One decision operation the deployment declares (the same request the health check sends; it is not metered). Video, image, speech and other operations that are slow or costly to test get no request; a comment marks them as not tested, and the export still succeeds.

The returned `yaml` starts with comments, for example:

```yaml
# Saved from GPUWorks deployment "olmo" (id 12).
# Verified on 1 x NVIDIA H20.
# No placement: the deployment ran on 1 card(s) with 97871 MiB each.
# Missing kv_bytes_per_token for vllm: compute it from config.json
# (scripts/estimate-calib/kv_layout.py) before proposing this template.
# Deployment env not exported: HF_TOKEN.
# Tested openai.chat: HTTP 200.
models:
  - model_id: allenai/olmo-2-0425-1b-instruct
    ...
```

The comments do not change what the document parses to. Fields and error codes are in the [API reference: Save as an inference template](../reference/api.md#另存为推理模板).

## 2. Decide which environment variables to keep

Variables the deployment added itself often hold tokens (such as `HF_TOKEN`) and host paths, so none are exported by default; their names are listed in `excluded_env`. Once you have confirmed a variable is something the model needs and holds no secret, name it in the request body:

```bash
curl --silent --show-error -X POST \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"include_env": ["VLLM_USE_V1"]}' \
  http://<server>/api/v1/deployments/<deployment-id>/catalog-template
```

Container overrides such as mounts and docker arguments describe one host and are not exported.

## Custom launch commands

When the deployment changed its command under Launch command, the export follows the command mode:

- **The engine command with only its entrypoint replaced** (`entrypoint_display`): written into the spec's `entrypoint`; the engine arguments go into `args` as usual.
- **A manual command** (a shell script with `command_mode: manual`): the script is written into the spec's `manual_command` as it is, and a deployment made from the spec runs it; `args` no longer reach the engine. When the script says it includes the preparation steps, the spec drops the source template's `pre_start_argv` / `pre_start_script`; otherwise it keeps them.
  - The script writes out values tied to the card count, such as the tensor parallel size, so `placement` is pinned to the tested card count on one node and a deployment on another card count is refused; the source template's resolver stays behind the pin. When the deployment runs the source template's own `manual_command`, the source template's `placement` is kept and not pinned.
  - The deploy form's manual command editor writes an `export` line for every launch environment variable, the deployment's own included. A deployment environment variable you did not keep in the template (see [the previous section](#2-决定带上哪些环境变量)) is not carried into it through the command either, whether the command assigns it or just contains its value: those values are replaced with `<redacted>`, `saveable` is `false`, and the `command_env_withheld` note lists the variable names. Keep them in the template or take them out of the command, then save as template again.
  - A secret in the command is redacted the same way: `saveable` is `false` and the note `command_redacted` says so. Secrets are recognised by the command-log rules: variable names containing `TOKEN`, `PASSWORD`, `SECRET`, `API_KEY`, `ACCESS_KEY` or `PRIVATE_KEY`, flags such as `--token` and `--api-key`, `hf_` and `sk-` shaped tokens, and passwords in URLs. When such a variable is assigned, the whole script is replaced with `<redacted>`; copy it again from the deployment's launch command and take the secret out. Put private values these rules do not cover into the deployment's environment variables, not into the command.
  - When the script sets environment variables the platform sets for each node itself (such as the collective network interface `NCCL_SOCKET_IFNAME`), the note `command_sets_platform_env` says the values are this node's and may be wrong on another node.
  - When the script neither states `--port` nor references `${GPUWORKS_API_PORT}`, a note warns that the engine may not listen on the port a new deployment is given.
  - Secrets in an `entrypoint` are redacted by the same rules.

The image's own command (`image-entry`), a command written as a complete argv, a manual command with a moved model mount, and a manual command that uses an extra mount's path cannot be written as a template; see the table below. Before answering, the platform rebuilds the launch from the spec's command the way a new deployment would and compares it field by field with what the instance ran; any difference is refused rather than approximated. That comparison still carries this deployment's container overrides such as mounts and docker arguments (they are not exported, and the note `container_overrides_omitted` says so), so it proves the command itself reproduces, not that the command does not depend on those overrides; a command that names an extra mount's path is refused.

## 3. Save into the catalog or propose it upstream

- **Save into this cluster's catalog**: when the response includes `package_base64`, decode it and use the resulting gzip archive as the request body. Otherwise use `yaml`. An administrator checks the body with `POST /api/v1/inference-templates/evaluate`, then imports it with `POST /api/v1/inference-templates/import`. An export of a deployment made from a template is a new user spec under the original model, and importing it leaves the existing specs alone. An export with a failed check (`saveable: false`) is for troubleshooting only; do not import it.
- **Contribute to the official catalog**: submit the `yaml` together with `evidence` (a plain-text record of the GPU, driver, image, engine and test results) in an issue or merge request. The reviewer fills in what the comments list as missing (such as `kv_bytes_per_token`).

## When the export is refused

For 409 `TEMPLATE_EXPORT_UNAVAILABLE`, read `params.reason`:

| reason | Cause and what to do |
|---|---|
| `not_running` | The deployment is not running or has no running instance; start it first |
| `distributed`, `pd` | If `params.topology_issue` is `topology_incomplete`, check the instances on every node. For PD, check both Prefill and Decode. Retry once all instances are ready. |
| `role_shape_mismatch` | Each unit of the same PD role must span the same number of nodes |
| `template_assets` | The original assets referenced by the deployment snapshot are missing or failed verification. Restore the original package before retrying. |
| `components` | The template references component models. Export it from the template library. |
| `weights_not_public` | The current source, such as a URL, cannot be exported; use registered local weights or an HF/ModelScope repository |
| `revision_unpinned`, `revisions_differ` | The weight revision is a branch name, or the copies resolved different commits; pin the model to one commit and deploy again |
| `launch_changed` | Configuration or the running instance changed; apply it and restart before retrying |
| `launch_snapshot_missing` | The instance has no complete, verifiable launch snapshot; restart it with the current server version |
| `heterogeneous_gpus` | The instance uses different card models that one tested-model selector cannot describe |
| `command_image_entry` | The deployment runs the image's own command, which a template cannot state; switch to the engine command or a manual command |
| `command_full_argv` | The deployment replaced the engine command with a complete argv; write it as a manual shell command |
| `command_model_mount` | The manual command runs with the model mounted at another path (`params.model_mount_path`), which a template does not carry; use the default model path |
| `command_mount` | The manual command uses an extra mount's path (`params.mount_path`), which a template does not carry; take it out of the command |
| `command_not_importable` | The spec the command is written into is one the catalog import refuses, such as a manual command longer than 64 KiB |
| `no_gpu_facts`, `template_missing`, `model_missing` | The instance is not bound to specific cards, or the source template or model has been deleted |

409 `LAUNCH_NOT_EXPORTABLE` means the exported arguments or command cannot rebuild the deployment's original command line, and the platform refuses to give an approximation; report the deployment's launch arguments and engine version to the maintainers.

<!-- translation-source-sha256: 6755d577c4c8e24af1110800d1d4ff9c0c69cae6749efbc81625dc15a4457946 # Save a Deployment as an Inference Template -->

<!-- translation-source-sha256: 07a68381c179ef24cb6bffa097235b7aa46524ad0cdcffa64c91d93daaaeb131 ## Where the data comes from -->

<!-- translation-source-sha256: 65cadcdaf9461d390b735342ba0e7b0b27181573143b5b9ab301e7ce76fc0b90 ## In the console -->

<!-- translation-source-sha256: 92725c5493d0e62885a78363ba06a3fe5ba0cdd1f7c1ac4da129b84d8db62c5e ## Reuse registered local weights -->

<!-- translation-source-sha256: 9271969b16e8636594df83814c66fc82cfad6ac18147d830e93b1ad82f4feea3 ## 1. Export -->

<!-- translation-source-sha256: 59399b7e6c36fe6be686081ff9449862e2ce26b0509b25787cd5d367df815008 ## 2. Decide which environment variables to keep -->

<!-- translation-source-sha256: 8238d8bc7d7e7edce9d531ca93d4af22d4a1af5d940643d6fb3fc63d953337f4 ## Custom launch commands -->

<!-- translation-source-sha256: bc1fcef219a53db5bd2498604f1fccc9b70c98d8367f42c56e471ac8f6666f7f ## 3. Save into the catalog or propose it upstream -->

<!-- translation-source-sha256: 34eeefcf57f2ab516508a3dcb517ed768b5aea3384afe9ab93ff0de58de19ea0 ## When the export is refused -->

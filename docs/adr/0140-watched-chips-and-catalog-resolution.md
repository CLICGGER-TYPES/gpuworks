# ADR 0140：推理模板关注芯片的目录解析、规范键与服务端校验

日期：2026-12-10 · 状态：提议中（修订 ADR 0009 决策 8）

## 背景

推理模板页允许用户选择当前环境尚未接入的芯片型号来浏览可用模板，此前入口名为「编辑芯片」，仅能从固定静态列表勾选。实际使用中有三个问题：

1. **主流与国产衍生卡覆盖不足，且静态列表永远追不上新卡**：如 NVIDIA H20 / H20-3e / L20 / L20X / H800 / A800 / RTX 6000D / RTX 5090D / RTX 4090D、AMD MI325X / MI350X / MI355X、海光 K100_AI / Z100 / BW100 / BW105 / BW150 / BW200、PPU M890P 等未收录；当新卡出现时，用户需要能够输入自定义关注芯片，并看到该芯片在当前目录中的真实匹配数量。
2. **模板筛选与真实部署共用同一套 `chipmatch` 谓词**：built-in 种子模板的 `gpus` 谓词决定真实部署时的选档与调度（ADR 0009 决策 10–11）。如果为了方便用户输短名（如 `M890`、`P800`）而放宽内置 `gpus.name` 正则，会直接改变生产调度匹配范围，引入未经硬件验证的误匹配。
3. **跨层契约与国产卡键一致性风险**：如果没有统一的跨端芯片键、厂商事实归口和服务端校验入口，前端与后端容易重复维护厂商正则、展示前缀、CC/架构 ID 格式规则与错误码；同时国产卡 agent 上报携带 `ArchID`（如昇腾 `910C`、海光 `K100_AI`），若所有厂商都把 `arch_id` 编进键，会导致实测卡与目录/自定义条目键不一致，无法识别「已接入」。

## 决策

1. **内置种子谓词保持不动；扩展静态假想规划目录并修订 ADR 0009 决策 8（延续 ADR 0009 决策 10–11）。**
   - 不为关注芯片或自定义输入放宽 `internal/server/inferencecatalog/seed/catalog/models/**` 中任何内置 spec 的 `gpus` 谓词；部署与调度仍严格按已验证的内置谓词匹配。
   - 修订 ADR 0009 决策 8 的静态卡表清单：增补主流 NVIDIA/AMD 与国产卡（如 NVIDIA H20/H20-3e/H800/A800/L20/L20X/RTX 6000D/RTX 5090D/RTX 4090D，AMD MI325X/MI350X/MI355X，海光 K100_AI/Z100/BW100/BW105/BW150/BW200，PPU M890P），并在 `internal/server/hardwarecatalog/catalog.go` 注释中逐类标明出处（NVIDIA CUDA GPUs 表 2026-12-10 查询、实机探针测试 `seed/gpu_names_test.go`、AMD ROCm LLVM 目标文档 2026-12-10 查询、ADR 0009 决策 10、内置 `seed/ppu_m890p_test.go`）。静态目录只服务于假设性模板筛选，不构成运行时支持声明，也不参与调度。
   - 用户输入短名或常见别名（如 `M890`、`M890P`、`P800`、`Ascend910B`、`H20`、`6000D`）时，由 `hardwarecatalog.LookupByNameOrAliasForVendor` 先在所选厂商内查找、再跨厂商查找，归一化到静态目录的标准条目。只收录不改变谓词匹配结果的别名（如不把 `910C3` 映射到精确匹配 `910C` 的条目，避免预览偏高）。

2. **厂商身份、型号提示、子品牌裁剪与额外匹配维度单一归口于 `internal/accelerator`。**
   - 每个厂商是否需要型号之外的匹配事实（`templateMatchField`：NVIDIA 为 `"cc"`，AMD 为 `"arch_id"`，其余按名称匹配的厂商为空）、未带品牌前缀时的型号提示正则（`modelNameHint`），以及简洁展示名需裁剪的子品牌前缀（`displaySubBrands`，如 NVIDIA 的 `GeForce`/`Quadro`/`Tesla`），一律声明在 `internal/accelerator/<vendor>.go` 的 `vendorSpec` 上，通过 `accelerator.TemplateMatchField`、`accelerator.SuggestVendorByModelName` 与 `accelerator.StripDisplaySubBrand` 暴露。
   - `internal/server/hardwarecatalog` 不维护第二套厂商正则或 `switch vendor` 分支，只调用 `internal/accelerator` 生成 `VendorProfiles`、计算 `ChipKey`、`DisplayName` 与提供厂商提示。与 `accelerator.InferVendor` 不同，`SuggestVendorByModelName` 遇到无法识别或多厂商同时命中的型号名（如 `Quadro P800`）返回空字符串，绝不默认猜成 NVIDIA。

3. **规范 `ChipKey` 契约、按匹配维度入键，以及 `v26.11`/`v26.12` 旧键的服务端迁移与退场。**
   - 静态目录、环境实测 GPU 与自定义关注芯片共享同一 URL 安全的规范键格式：`v1~<vendor>~<base64url(lower(NormalizeGPUName(name)))>~<cc>~<arch_id>`。分隔符使用 RFC 3986 非保留字符 `~`，避免 `URLSearchParams` 转义与型号名标点冲突。
   - `cc` 仅在 `accelerator.TemplateMatchField(vendor) == "cc"` 时入键（经 `FormatCC` 归一化，如 `9.0` → `9`）；`arch_id` 仅在 `accelerator.TemplateMatchField(vendor) == "arch_id"` 时入键（小写）及拼入 `DisplayName`。由此昇腾、海光、PPU、昆仑等 agent 上报 `ArchID` 的国产卡与静态目录、自定义条目产生完全相同的键，能准确去重和标记「已接入」。
   - 该键持久化在浏览器的 `localStorage` 与 `?chip=` 查询参数中。未来若键结构变更，新增 `v2~...` 版本并保留 `v1~` 读取迁移。
   - `v26.11` 与 `v26.12` 发出的无 `v1~` 前缀旧 `localStorage` 条目与旧 NUL 分隔 `?chip=` 链接，在控制台加载时统一交给服务端 `GET /api/v1/inference-templates/chips/resolve` 补齐规范 `v1~` 键与 `display_name`（涵盖目录项与旧自定义项）；前端不再自建品牌表或 `legacyChipTuple`，已带 `v1~` 键的条目一律只按 `key` 匹配。**退场条件**：兼容 `v26.11`/`v26.12` 的旧键迁移逻辑随 `v26.14` 之后（超过 N-2 发布线）移除。

4. **`GET /api/v1/inference-templates/chips/resolve` 限于只读规划校验，服务端拥有校验规则与 ADR 0067 错误码。**
   - 该接口只做只读规范化、目录/别名命中、跨品牌纠偏（`vendor_conflict`）、环境已接入去重（`detected_duplicate`）、字段校验与全目录 `chipmatch` 匹配数预览，不写入数据库，也不在服务端持久化用户关注芯片列表（关注芯片维持浏览器本地偏好；加载时不主动删除与当前实测卡重合的关注项，避免节点离线后丢失用户偏好）。
   - 所有业务校验规则（型号长度 `<= 80`、受支持厂商、NVIDIA `0 < cc <= 30`、AMD `arch_id` 语法）全部由服务端拥有；前端表单（`CustomChipForm.tsx`）的 Zod schema 仅检查必填项是否存在（其中额外字段是否必填读取服务端下发的 `vendor_profiles[].extra_required`），不复制格式、长度或数值区间正则。`vendor_profiles` 拉取失败或网络异常导致无法完成服务端校验时，前端阻断提交并提示重试，不离线保存未经校验的原始值。
   - 缺少厂商时接口返回 `status: "vendor_required"` 与可选 `suggested_vendor`；`field_errors` 返回的全部 7 个字段错误码（`NAME_REQUIRED`、`NAME_TOO_LONG`、`VENDOR_INVALID`、`CC_REQUIRED`、`CC_INVALID`、`ARCH_ID_REQUIRED`、`ARCH_ID_INVALID`）在 `internal/server/messages/catalog_template.go` 声明为 `ChipFieldError*` 常量，由 `scripts/i18n-check.mjs` 自动校验中英文文案齐全（ADR 0067）。

## 不采用的方案

- **放宽内置模板的 `gpus.name` 正则以直接命中短名和衍生卡**：会连带改变真实部署与调度选档，违反 ADR 0009 决策 10–11，在无实机验证证据的情况下引入误调度风险。
- **所有厂商都把 `arch_id` 编进 `ChipKey`**：国产卡探针上报 `ArchID` 而目录与自定义项不带，会导致实测卡与目录/自定义条目键永远对不上，重复展示且无法标记「已接入」。
- **把厂商型号提示、子品牌裁剪或旧键归一化品牌表留在 `hardwarecatalog` 或 TypeScript**：会在 `internal/accelerator` 之外制造第二份厂商身份表，后续新增厂商时容易漏改或漂移（违反 `docs/dev/add-accelerator-vendor.md`）。
- **在本 ADR 顺带改动 `chipmatch` 未知 CC（`<= 0`）的部署选档语义**：会影响用户导入模板的真实部署选档与启动前复验，与假设性关注芯片范围解耦，如有需要另立 PR 与决策。
- **在服务端数据库持久化关注芯片列表**：关注芯片是按浏览器/视角切换的浏览筛选器，不构成集群状态，无需引入新的数据库迁移与多端同步复杂度。

## 后果

- 新增厂商时只需在 `internal/accelerator/<vendor>.go` 声明 `modelNameHint`、`displaySubBrands` 与 `templateMatchField`（可选），`hardwarecatalog.VendorProfiles`、`DisplayName`、`ChipKey`、`SuggestVendorHint` 与 `/chips/resolve` 自动生效，无需再改多处 `switch`。
- 控制台对已带 `v1~` 键的芯片完全按 `key` 匹配并直接展示服务端 `display_name`，分享带目录芯片 `?chip=` 的链接可直接生效；`ListDistinctDetectedGPUs()` 失败时 `/chips/resolve` 返回 HTTP 500 而非吞错跳过重复检测。
- 本 ADR 不改变 `chipmatch` 选档语义，也不改变 `/api/v1/inference-templates` 列表或 `/summary` 的既有查询契约。

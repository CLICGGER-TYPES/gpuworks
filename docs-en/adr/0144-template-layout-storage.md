# ADR 0144: Store multi-node layouts and PD policies as whole values on a template spec

2026-12-14 · Proposed · GWKS-841

## Background

A spec captured from a running deployment must retain parallelism and role failure policies through export, import and redeployment. The command alone loses the replica count and the control plane's response to role failures. Node, network adapter and instance identities are used only for verification. Resources are selected again on redeployment.

## Decision and trade-offs

Use two nullable JSON text columns on `inference_specs` for `multi_node` (`parallelism.MultiNodeShape`) and `pd_policy` (`pdmode.Policies`). Absent values preserve existing defaults. Channel and version remain separate columns.

Each typed value is validated and replaced with the spec. No operation filters, joins or updates their fields independently. Child tables would require extra writes during import and deletion. An untyped configuration would lose the individual field constraints.

Raise `store_text_columns` from 84 to 86 and keep the undocumented JSON column limit at zero. Move the fields to structured child tables if they need independent queries or updates. Reduce the limit by one for each column removed, reversing the entire increase once both are gone.

<!-- translation-source-sha256: efb06ada17101278d1dd9c31c2b6f88f80019558eacfe5c82b05b8e02874387f # ADR 0144: Store multi-node layouts and PD policies as whole values on a template spec -->

<!-- translation-source-sha256: 578e6f6d7a231c0fd2d44655962edbeba63be0e7a91ae4ff997ac1ec41c3c446 ## Background -->

<!-- translation-source-sha256: 4df38628145c82867ce0274212e413f2b442e7c54e44e1ff0bff5511285a870f ## Decision and trade-offs -->

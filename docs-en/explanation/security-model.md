# Security Model and Trust Boundaries

## Control Plane and Data Plane

```mermaid
flowchart LR
  subgraph EXT["External Traffic & Clients"]
    Browser["Browser / Console"]
    AdminCLI["Admin Client / MCP"]
    App["Inference Client (/v1)"]
    NodeAgent["GPU Node Agent"]
  end

  subgraph ENTRY["Entry Layer (Optional)"]
    L4["L4 TCP Entry (PROXY protocol, trusted only from proxy_protocol_from)"]
    L7["L7 Reverse Proxy (TLS termination, X-Forwarded-For trusted only from trusted_proxies)"]
  end

  subgraph SERVER["GPUWorks Server Trust Boundary"]
    CtrlAuth["Control Plane Auth: Persisted Session (HttpOnly Cookie / Session JWT) or Platform API Token"]
    DataAuth["Data Plane Auth (/v1): Scoped API Key (required by default; optional inference_open_access)"]
    AgentAuth["Agent Access Auth: Per-Node Token (agent_dial) or HMAC Challenge (server_dial)"]
    Master["Master Secret (AES-GCM decrypts provider/AI keys & platform SSH private key)"]
    OneShot["Short-Lived Single-Use Credentials (preflight / peer sync / model & image streams)"]
  end

  Browser --> L7
  AdminCLI --> L7
  App --> L4
  App --> L7
  NodeAgent --> L4
  NodeAgent --> L7

  L7 -->|"Management API / Web UI / MCP"| CtrlAuth
  L4 -->|"TCP passthrough"| DataAuth
  L7 -->|"/v1 inference requests"| DataAuth
  L4 -->|"WebSocket"| AgentAuth
  L7 -->|"WebSocket"| AgentAuth
  AgentAuth -.->|"Coordinates without relaying bytes"| OneShot
```

Server-persisted sessions protect management APIs: the web UI uses HttpOnly cookies, and non-browser clients can use session-bound JWTs.
Authentication checks session validity and current user permissions. Changing a password atomically revokes all management sessions; signing out revokes the current credential. Idle and absolute timeouts
are enforced by the server. The frontend only reports real user interactions and handles sign-in again; it does not manage refresh tokens. Background polling does not keep sessions alive.

Platform API Tokens continue to protect management APIs and MCP based on the owning user's permissions, token scopes, and independent expiration. They do not participate in login session renewal or password-change revocation.

API keys protect the /v1 data plane and can be limited to chosen model services (deployments): a model outside the scope returns 403, `/v1/models` lists only the models in scope, and batch requests run under the key's current scope. Every `/v1` request must carry a key by default, even when the database holds none; the only exception is the `inference_open_access` security switch (off by default), which an administrator turns on explicitly so that a request without a key passes anonymously while a request that presents one is still verified. An unreadable switch counts as off, so a failed settings read never opens the gateway. A per-node token only proves the identity of an agent connection;
server_dial uses an HMAC challenge to prevent inbound connections from parties without the token.

preflight, peer sync, and model/image streams use
short-lived, single-use credentials. The server coordinates transfers but does not carry model bytes.

## Reverse Proxy TLS and Forwarded Headers

The server uses HTTP natively, with TLS typically terminated by a reverse proxy. Only sources configured in `trusted_proxies` in `server.yaml`
(or `--trusted-proxies`) may supply X-Forwarded-For as the source
address for node connections, shown in logs and as Source address in node details. Otherwise, the socket peer address is used, preventing arbitrary clients from spoofing their source.

A layer-4 entry (TCP passed through) does not touch HTTP; a PROXY protocol header says who the client is instead. Only sources listed in `proxy_protocol_from`
may send that header, and they must; a header from any other source closes the connection, and loopback cannot be listed. A connection an entry relayed is never from this host,
and its forwarded headers are never believed, even when the address in its header is in `trusted_proxies`. In a control-plane cluster the client is resolved once on the member that accepted the connection and carried to the leader over the member route, and the leader
does not judge it again under its own list ([ADR 0117](../adr/0117-proxy-protocol-from-tcp-entries.md)).

The server no longer stores or infers its own external
address (see [ADR 0025](../adr/0025-server-holds-no-external-address.md)), so `trusted_proxies`
does not affect any address generation. In production, put /install.sh, /dl/, and management APIs behind appropriate access controls.

## Credential Visibility

The master secret unlocks AES-GCM-encrypted provider/AI keys and the platform SSH private key, which the server uses to log in to nodes.
Nodes only need to authorize its public key; node passwords are no longer stored in the database (see [ADR 0035](../adr/0035-platform-ssh-key.md)). Administrators who can read the server data directory or server process memory
remain within the trust boundary.

The agent token must be passed to the agent process. It is stored in `gpuworks-agent.conf` in the state directory with permissions 0600, not on the agent's command line. However, root on the same node or users with permission to inspect process
memory or environments may still obtain it. The platform alone cannot replace node isolation and least privilege.

## Playground HTML Preview

Previews of HTML code blocks in the Playground execute model output and treat it as untrusted code. The iframe uses an opaque-origin sandbox without
`allow-same-origin`, so it cannot access the console's session. By default, CSP also prevents it from making network requests from the viewer's browser.
An administrator can allow network access under Settings → Network & security → Security, but the sandbox remains unchanged. For residual risks, including self-navigation, WebRTC, and content exfiltration through image URLs,
see [ADR 0037](../adr/0037-playground-html-preview-isolation.md).

## Terminals and Instances

Web terminals are subject to concurrency, idle, and kill-switch policies and generate audit records. The instance contract restricts the OpenAI
paths an instance exposes. Sleeping instances return 503 instead of sending requests to stale ports. Logs and external commands are redacted, but release acceptance still needs to
record digests and summaries of commands and environments so that results can be reproduced without exposing secrets.

<!-- translation-source-sha256: d7535388826549d74f0bd75d834c5983a9cde8236e37fa3f581b3bcb3c61eb9a # Security Model and Trust Boundaries -->

<!-- translation-source-sha256: 635227b1f732f55c9d42c47ffd83823b1746f7dbc18fbe06fa2b282f23f7f3c1 ## Control Plane and Data Plane -->

<!-- translation-source-sha256: 50f7e87ad7521a5a87c1cebd4aa0f6f14d73a903df07758081cd4bc8d64b925e ## Reverse Proxy TLS and Forwarded Headers -->

<!-- translation-source-sha256: dd90038a724192ba43396884d832e438107f66489bad5afeea31efebc59b54b5 ## Credential Visibility -->

<!-- translation-source-sha256: 357ca2dbc9b6f4dc182d54092c3bed4f6711145f39b42148f03508b9749aa1d1 ## Playground HTML Preview -->

<!-- translation-source-sha256: 3ae11131e03dbefe7d089f09a5fd85940b4fad5ea2c862dc1a6f8b28f59e63e9 ## Terminals and Instances -->

<!-- translation-localized-code-block: a33920907b8281145c067b579b4c0f3155b858a2331c8df29de48aa0c26fb8d0 78fe6dd1ca77021388ca4c87e45dd14c96faec596fe47bafa97836a36b5d8020 -->

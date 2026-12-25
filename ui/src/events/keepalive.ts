/**
 * The change stream's keepalive. The server sends `event: ping` (data `{}`)
 * in its first flush and every 2 s after. A stream that has sent one and then
 * delivers no frame of any kind for CHANGE_STREAM_IDLE_MS is treated as dead:
 * a connection that hangs without a reset, as after the control-plane address
 * moves to another member, otherwise stays silent until TCP gives up. A
 * stream that has never sent a ping (a server from before the keepalive) is
 * not watched.
 */
export const CHANGE_STREAM_KEEPALIVE_EVENT = "ping";
export const CHANGE_STREAM_IDLE_MS = 4_000;
/**
 * Maximum time to wait for /api/v1/events response headers before treating the
 * connection attempt as dead, reporting "down" (so the console banner appears
 * within 3 s with its 1 s grace), and retrying instead of hanging on a dead
 * TCP peer.
 */
export const CHANGE_STREAM_CONNECT_TIMEOUT_MS = 2_000;

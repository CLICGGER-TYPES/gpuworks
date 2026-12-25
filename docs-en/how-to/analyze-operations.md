# View Usage Analytics

**Use cases**: When providing inference services to external callers, check token usage and cache hits by API key over any time range, review each deployment's success rate and time to first token this month, find GPUs that have been under low load for extended periods, and check GPU hours consumed by each deployment and per million tokens.

**Prerequisites**: Upgrade the server to a version that includes usage analytics. Statistics accumulate live from the time of the upgrade. Earlier token usage and service quality statistics are backfilled once from per-request records, which are retained for 7 days by default. GPU utilization and GPU hours are not backfilled. For the design, see [ADR 0055](../adr/0055-long-term-statistics.md).

## 1. Open the Page

![Usage analytics view showing token usage, service quality, GPU utilization, and GPU hours](../assets/screenshots/readme/usage.webp)

Choose **Usage analytics** under **Overview** in the console sidebar. At the top, select a time range (**Today**, **Yesterday**, **Last 7 days**, **Last 30 days**, **This month**, **Last month**, or **Custom**) and a granularity (**By hour** or **By day**). Hourly views cover at most 7 days and are available only within the hourly data retention period, which defaults to 31 days. Earlier data is available only by day. Day boundaries follow the **Statistics time zone** under **Settings → Data retention**, which defaults to the server's time zone.

The page has four tabs:

- **Token usage**: Shows each API key's request count, total input tokens, cache-hit input tokens, uncached input tokens, and output tokens (including thinking tokens) for each deployment. The cache hit rate includes only requests that report cache hits. SGLang's Anthropic `/v1/messages` endpoint does not report cache usage, so input tokens for those requests count toward total input but not toward the cache hit rate denominator. Requests without usage, such as errors or clients disconnecting early, are counted separately and contribute no tokens. Group by key, deployment, or model, and export the table as CSV. Revoked keys retain their names and are marked **Revoked**; keys deleted before revocation was introduced appear by ID.
- **Service quality**: Shows request outcomes for each deployment (completed, cut by length, client left, interrupted connection, or error), P50/P95 time to first token and end-to-end duration, and output speed. Percentiles are reconstructed from histogram counts, with approximately 10% error.
- **GPU utilization**: Shows mean and peak utilization, memory usage, power, and temperature. Heat map rows can represent card models, nodes, or individual cards, with colors representing utilization, power, temperature, or memory usage. Filter by node labels (user-defined and system labels) and card model. Multiple values for one label key are alternatives; all different keys must match. Labels are matched against the node's current labels, so deleted nodes are excluded from label-filtered results. When filters cover at most 256 cards, cards are listed individually, including the **Low-load cards** count. Above that limit, results are grouped by card model or node, and low-load cards are not counted; narrow the filters first to view individual cards. When grouping by node covers more than 100 nodes, the heat map shows only the 50 nodes with the highest and the 50 with the lowest selected metric, while the details table still lists all nodes.
  Historical statistics are kept after a node is deleted or a card is removed: a deleted node is shown by the name it had when deleted and marked **Node deleted** (its heat map row has “(deleted)” after the name); its cards and its row are not counted in the current card count and are not counted as unassigned. A card that is gone from a node that still exists is marked **Removed**. While a node is offline its cards remain in the inventory and are not marked **Removed**. When cards are listed individually, cards of nodes deleted within the time range are listed too, so the list adds up to the group rows. One known exception: when filtering by card model, a card that was removed from a node that no longer has any card of that model is missing from the per-card list, although the group rows still count it.
  Current inventory cards remain in per-card details even when the selected range has no samples at all. Missing metrics stay unknown and are not counted as zero utilization or low load. **Low-load cards** counts cards whose average utilization is below 5%, by load alone, whoever uses them: a card held by a program outside the platform counts when its load is low and does not when it is high. Its denominator includes only current cards with utilization samples, with the unsampled count shown separately. Removed historical cards do not count toward the current inventory, so details may contain more rows than the current card count.
- **GPU hours**: Shows the number of cards held by each deployment multiplied by hours (dGPUs are weighted by their allocated share of GPU memory), average and maximum replica counts, and **GPU hours per million output tokens**, calculated using tokens from the same period. GPU hours do not include prices.
  The card time here is in the statistics database `stats.db`, for analysis, and can be switched off in the data retention settings. The main database keeps a second copy of card time, recorded under the tenant the deployment is in and the deployment's owner account, as a metering fact ([ADR 0103](../adr/0103-metering-facts.md)); that switch does not affect it, and it is included in backups. Both copies come from the same once-a-minute sample, and both are precise to one minute: a sample counts the cards held at that moment as held for the whole previous minute; a minute whose sample cannot be read is not counted, and nothing is sampled while the server is not running. In a cluster only the scheduling leader samples for metering.

Periods backfilled from before the upgrade appear with a light background in charts. Backfill uses per-request records, which were sampled under high traffic and are estimated using their weights. At that time, the gateway did not recognize usage from `/v1/messages` or `/v1/responses`, so those requests have no token counts.

CSV exports use the current range and filters and include a total row. Token usage exports one row per selected key, deployment, or model group, without repeating its expanded children; each group's hit rate uses only input whose cache usage was reported. GPU utilization totals use the range's overall statistics, rather than averaging group means. The total row leaves memory percentages, deployment ownership, and the low-load flag blank across cards.

The API key filter combines issued keys you are authorized to view with historical usage identities, including unused keys that permit all models. Selecting a key with no requests in the current range shows an empty result without removing it from the filter. Filtering uses a read-only numeric ID and does not expose secrets.

## 2. View Each Key's Usage on the API Tokens Page

The API tokens list includes **Tokens today** and **Tokens, last 7 days** columns. Click a number to open that key's details in Usage analytics.

## 3. Adjust Retention

Under **Settings → Data retention**, configure hourly and daily retention separately for token usage and the other statistics (defaults: 31 days and 400 days). The three other statistics categories can each be disabled independently. When retention is shortened, excess data is deleted in batches in the background. The page also shows current space usage for each category. For the API, see the [API Reference](../reference/api.md#analytics用量分析).

<!-- translation-source-sha256: d4a2cc2f3aa2b764d12baeb1a01e1402aa4ec08b45e3b713b2cfa3e1545cb4e2 # View Usage Analytics -->

<!-- translation-source-sha256: 9c2eee6e22592a29338cbc2b1f38a5a412fca14dc789615114071fa14143b289 ## 1. Open the Page -->

<!-- translation-source-sha256: 7aca1a287c098397c0bf1999a944114ac3f68dd00aa9b4ad439218d9d7c057f0 ## 2. View Each Key's Usage on the API Tokens Page -->

<!-- translation-source-sha256: 3b4d65af9e3906fc6b60bde0d5d1c0dcba42aa767422035c5b6880137d4308e2 ## 3. Adjust Retention -->

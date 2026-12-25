import { useConsoleActions } from "../../extensions/featureAccess";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "../../components/ui/card";
import { Input } from "../../components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table";
import { Tooltip } from "../../components/ui/tooltip";
import EmptyState from "../../components/EmptyState";
import { Notice } from "../../ui-kit/Notice";
import { Pager } from "../../ui-kit/Pager";
import { Spinner } from "../../ui-kit/Spinner";
import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type CommunityRepo, type CommunityRepoBrowse, type CommunityTag } from "../../api";
import { outboundPolicyApi } from "../../outboundPolicyApi";
import CommunityBrowseApproval from "./CommunityBrowseApproval";
import { formatTime } from "../../i18n/datetime";
import { searchCommunityTags } from "./tagFilter";
import { OutboundHostAccess, outboundHostName, useOutboundHostAccess } from "../../components/OutboundHostAccess";

const TAGS_PER_PAGE = 10;

/** What choosing an upstream tag fills into the image form. */
export type CommunityPick = {
  imageRef: string;
  engine: string;
  framework: string;
  engineVersion: string;
  frameworkVersion: string;
  arch: string;
  rollingTag: boolean;
};

type Props = {
  onPick: (pick: CommunityPick) => void;
};

type Browse =
  | { state: "idle" }
  | { state: "loading"; repo: string }
  | { state: "error"; repo: string; message: string }
  | { state: "done"; repo: string; result: CommunityRepoBrowse };

// Match the community API's default tag-list route, not a node's image pull:
// unqualified Docker references are read from hub.docker.com.
function repositoryAPIAddress(repo: string): string {
  const value = repo.trim();
  if (!value || value.includes("://") || /[\s?#@\\]/.test(value)) return "";
  const head = value.split("/", 1)[0];
  const explicit = value.includes("/") && (head.includes(".") || head.includes(":") || head === "localhost");
  const host = !explicit || head === "index.docker.io" || head === "registry-1.docker.io" ? "docker.io" : head.toLowerCase();
  return `https://${host === "docker.io" ? "hub.docker.com" : host}`;
}

/**
 * ImageCommunityBrowser lists the built-in community repositories as cards
 * and every tag upstream holds for the one chosen — release, nightly and
 * model-specific tags alike — with a name search instead of a hidden filter.
 * Any other repository can be typed in and browsed the same way.
 */
export default function ImageCommunityBrowser({ onPick }: Props) {
  const { t } = useTranslation("images");
  const { t: tCommon } = useTranslation("common");
  const [repos, setRepos] = useState<CommunityRepo[] | null>(null);
  const [reposError, setReposError] = useState("");
  const [manualRepo, setManualRepo] = useState("");
  const [browse, setBrowse] = useState<Browse>({ state: "idle" });
  const [repoBrowses, setRepoBrowses] = useState<Record<string, Browse>>({});
  const [query, setQuery] = useState("");
  const [page, setPage] = useState(1);
  const [picked, setPicked] = useState("");
  const [approvalRepo, setApprovalRepo] = useState("");
  const requestVersion = useRef(0);
  const configured = repos?.find((repo) => repo.repo.trim() === manualRepo.trim());
  const reposReady = repos !== null && !reposError;
  const accessUnknown = Boolean(manualRepo.trim()) && (!reposReady || Boolean(configured && !configured.access_host));
  const accessAddress = reposReady ? (configured ? configured.access_host || "" : repositoryAPIAddress(manualRepo)) : "";
  const { actions } = useConsoleActions();
  const canConfigure = actions.has("server.configure");
  const access = useOutboundHostAccess([accessAddress], canConfigure && !accessUnknown);

  useEffect(() => {
    let alive = true;
    api
      .communityRepos()
      .then(async (rows) => {
        if (!alive) return;
        setRepos(rows.items);
        // Mixed repositories have no single default. Their badges come from
        // actual tags, with at most two background metadata requests at once.
        const pending = rows.items.filter((card) => !card.engine || !card.framework);
        let next = 0;
        const load = async () => {
          while (alive && next < pending.length) {
            const card = pending[next++];
            setRepoBrowses((current) => ({ ...current, [card.repo]: { state: "loading", repo: card.repo } }));
            try {
              const result = await api.browseCommunity(card.repo);
              if (alive) setRepoBrowses((current) => ({ ...current, [card.repo]: { state: "done", repo: card.repo, result } }));
            } catch (error) {
              if (alive) setRepoBrowses((current) => ({ ...current, [card.repo]: {
                state: "error", repo: card.repo, message: error instanceof Error ? error.message : String(error),
              } }));
            }
          }
        };
        await Promise.all([load(), load()]);
      })
      .catch((e) => {
        if (!alive) return;
        setRepos([]);
        setReposError(e instanceof Error ? e.message : String(e));
      });
    return () => {
      alive = false;
    };
  }, []);

  const open = async (repo: string, card?: CommunityRepo, authorize = false) => {
    const target = repo.trim();
    if (!target) return false;
    const version = ++requestVersion.current;
    setBrowse({ state: "loading", repo: target });
    setQuery("");
    setPage(1);
    try {
      if (authorize) await access.authorize();
      const result = await api.browseCommunity(target);
      if (version !== requestVersion.current) return false;
      setRepoBrowses((current) => ({ ...current, [target]: { state: "done", repo: target, result } }));
      // A sibling path lists its own tags but belongs to its card, so the
      // card's engine and framework stand in when the answer leaves them out.
      setBrowse({
        state: "done",
        repo: target,
        result: {
          ...result,
          engine: result.engine || card?.engine || "",
          framework: result.framework || card?.framework || "",
        },
      });
      return true;
    } catch (e) {
      if (version === requestVersion.current) setBrowse({ state: "error", repo: target, message: e instanceof Error ? e.message : String(e) });
      return false;
    }
  };

  const addressFor = (repo: string) => {
    const exact = repos?.find((row) => row.repo.trim() === repo.trim());
    return exact ? exact.access_host || "" : repositoryAPIAddress(repo);
  };
  const cardFor = (repo: string) => repos?.find((row) => row.repo === repo)
    ?? repos?.find((row) => row.siblings?.includes(repo));
  const openCard = async (repo: string) => {
    const version = ++requestVersion.current;
    setApprovalRepo("");
    if (!canConfigure) return open(repo, cardFor(repo));
    try {
      const policy = await outboundPolicyApi.get();
      if (version !== requestVersion.current) return;
      if (policy.restrict_private_hosts) {
        const address = addressFor(repo);
        if (!address) { setApprovalRepo(repo); return; }
        const host = outboundHostName(address);
        const checks = await outboundPolicyApi.checkHosts([host]);
        if (version !== requestVersion.current) return;
        if (checks.find((item) => item.host === host)?.status !== "allowed") { setApprovalRepo(repo); return; }
      }
    } catch {
      // Listing tags remains available to members who cannot read admin policy.
      // No permission is written when the optional approval preflight fails.
    }
    if (version === requestVersion.current) await open(repo, cardFor(repo));
  };

  const visible = useMemo(
    () => (browse.state === "done" ? searchCommunityTags(browse.result.tags ?? [], query) : []),
    [browse, query],
  );

  const pick = (result: CommunityRepoBrowse, tag: CommunityTag) => {
    const imageRef = `${result.repo || (browse.state === "done" ? browse.repo : "")}:${tag.tag}`;
    setPicked(imageRef);
    onPick({
      imageRef,
      engine: tag.engine || result.engine,
      framework: tag.framework || result.framework,
      engineVersion: tag.engine_version || "",
      frameworkVersion: tag.framework_version || "",
      arch: tag.arch || "",
      rollingTag: Boolean(tag.rolling_tag),
    });
  };

  const tagPage = Math.min(page, Math.max(1, Math.ceil(visible.length / TAGS_PER_PAGE)));
  const activeRepo = browse.state === "idle" ? "" : browse.repo;

  return (
    <Card>
      <CardHeader><CardTitle>{t("import.community.title")}</CardTitle></CardHeader>
      <CardContent className="grid min-w-0 gap-3">
        {repos === null ? (
          <Spinner label={t("import.community.reposLoading")} />
        ) : reposError ? (
          <Notice tone="danger" role="alert" title={t("import.community.reposFailed")}>{reposError}</Notice>
        ) : (
          <div className="grid gap-2 [grid-template-columns:repeat(auto-fit,minmax(min(220px,100%),1fr))]">
            {repos.map((card) => {
              const details = repoBrowses[card.repo];
              const tags = details?.state === "done" ? (details.result.tags ?? []).filter((tag) => !tag.upstream_gone) : [];
              const engines = [...new Set([card.engine, ...tags.map((tag) => tag.engine)].filter((value): value is string => Boolean(value)))];
              const frameworks = [...new Set([card.framework, ...tags.map((tag) => tag.framework)].filter((value): value is string => Boolean(value)))];
              return (
                <Card key={card.repo} className="border border-border">
                  <CardContent className="flex flex-col items-start gap-1 p-2">
                    {[card.repo, ...(card.siblings ?? [])].map((path) => (
                      <Button
                        key={path}
                        variant={activeRepo === path ? "secondary" : "link"}
                        aria-pressed={activeRepo === path}
                        size="sm"
                        className="h-auto min-h-control-sm max-w-full justify-start whitespace-normal text-left [overflow-wrap:anywhere]"
                        onClick={() => void openCard(path)}
                      >
                        {path}
                      </Button>
                    ))}
                    <div className="flex flex-wrap items-center gap-1">
                      {engines.map((engine) => <Badge key={engine} color="blue" size="sm">{engine}</Badge>)}
                      {frameworks.map((framework) => <Badge key={framework} status="neutral" size="sm">{framework}</Badge>)}
                      {details?.state === "loading" && <Spinner label={t("import.community.tagsLoading", { repo: card.repo })} />}
                    </div>
                    {details?.state === "error" && (
                      <span className="text-label text-fg-muted" title={details.message}>{t("import.community.tagsFailed", { repo: card.repo })}</span>
                    )}
                  </CardContent>
                </Card>
              );
            })}
          </div>
        )}
        <div className="flex items-center gap-2">
          <Input
            id="community-repository"
            name="community_repository"
            aria-label={t("import.community.otherRepo")}
            placeholder={t("import.community.otherRepoPlaceholder")}
            value={manualRepo}
            onChange={(event) => setManualRepo(event.target.value)}
            onKeyDown={event => {
              if (event.key !== "Enter" || event.nativeEvent.isComposing) return;
              event.preventDefault();
              void open(manualRepo, undefined, true);
            }}
          />
          <Button type="button" variant="secondary" onClick={() => void open(manualRepo, undefined, true)} disabled={!manualRepo.trim()}>
            {t("import.community.browse")}
          </Button>
        </div>
        {canConfigure && accessUnknown && <p className="text-body text-fg-muted">
          {t("import.community.accessUnknown")}{" "}
          <a className="underline" href="/settings#outbound-policy">{tCommon("outboundAccess.settings")}</a>
        </p>}
        <OutboundHostAccess access={access} />
        {browse.state === "loading" && <Spinner label={t("import.community.tagsLoading", { repo: browse.repo })} />}
        {browse.state === "error" && (
          <Notice tone="danger" role="alert" title={t("import.community.tagsFailed", { repo: browse.repo })}>
            {browse.message}
          </Notice>
        )}
        {browse.state === "done" && (
          <div className="grid min-w-0 gap-2">
            <p className="text-body">{t("import.community.tagCount", { repo: browse.repo, total: browse.result.tags?.length ?? 0 })}</p>
            <Input
              type="search"
              aria-label={t("import.community.search")}
              placeholder={t("import.community.searchPlaceholder")}
              value={query}
              onChange={event => { setQuery(event.target.value); setPage(1); }}
            />
            <Table variant="bordered" size="md" className="min-w-[560px] table-fixed">
              <TableHeader><TableRow>
                <TableHead className="w-[43%]">{t("import.community.column.tag")}</TableHead>
                <TableHead className="w-[27%]">{t("import.community.column.labels")}</TableHead>
                <TableHead>{t("import.community.column.lastUpdated")}</TableHead>
              </TableRow></TableHeader>
              <TableBody>
                {visible.slice((tagPage - 1) * TAGS_PER_PAGE, tagPage * TAGS_PER_PAGE).map(tag => {
                  const selected = picked === `${browse.result.repo || browse.repo}:${tag.tag}`;
                  return (
                    <TableRow key={tag.tag}>
                      <TableCell>
                        <Tooltip content={tag.tag}>
                          <Button
                            type="button" variant={selected ? "secondary" : "link"} size="sm"
                            aria-pressed={selected} className="max-w-full justify-start px-1"
                            labelClassName="truncate" onClick={() => pick(browse.result, tag)}
                          >{tag.tag}</Button>
                        </Tooltip>
                      </TableCell>
                      <TableCell><div className="flex flex-wrap items-center gap-1">
                        {tag.rolling_tag && <Badge size="sm" status="warning">{t("import.rolling")}</Badge>}
                        {tag.upstream_gone && <Badge size="sm" status="danger">{t("tag.upstreamGone")}</Badge>}
                        {tag.engine_version && <span className="text-fg-muted">{tag.engine_version}</span>}
                      </div></TableCell>
                      <TableCell className="text-fg-muted">{formatTime(tag.last_updated)}</TableCell>
                    </TableRow>
                  );
                })}
                {visible.length === 0 && <TableRow><TableCell colSpan={3}>
                  <EmptyState compact description={t(browse.result.tags?.length ? "import.community.noMatch" : "import.community.noTags")} />
                </TableCell></TableRow>}
              </TableBody>
            </Table>
            {visible.length > TAGS_PER_PAGE && <Pager page={tagPage} pageSize={TAGS_PER_PAGE} total={visible.length} onChange={setPage} />}
          </div>
        )}
      </CardContent>
      {canConfigure && approvalRepo && <CommunityBrowseApproval key={approvalRepo} repo={approvalRepo} address={addressFor(approvalRepo)}
        onBrowse={() => open(approvalRepo, cardFor(approvalRepo))} onClose={() => setApprovalRepo("")} />}
    </Card>
  );
}

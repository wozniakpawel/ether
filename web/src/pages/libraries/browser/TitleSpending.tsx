import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { createPortal } from "react-dom";
import { ErrorPanel } from "../../../components/feedback";
import { getLocale, t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { formatBytes, formatNumber } from "../../../lib/format";
import { useAsync } from "../../../lib/hooks";

type Cost = { resource: string; source?: string; amount: number };
type Entry = {
  id: string;
  started: number;
  kind: string;
  title?: string;
  release?: string;
  source?: string;
  result: string;
  releases?: { name: string; result: string }[];
  shared?: number;
  costs: Cost[];
};
type SpendingPage = { entries: Entry[]; more: boolean };

export function loadTitleSpending(titleKey: string, signal: AbortSignal, cursor?: Entry) {
  const query = new URLSearchParams({ view: "spending" });
  if (cursor) {
    query.set("before", String(cursor.started));
    query.set("beforeId", cursor.id);
  }
  return apiFetch<SpendingPage>(`/availability/title/${encodeURIComponent(titleKey)}?${query}`, {
    signal,
  });
}

function resultLabel(result: string): string {
  switch (result) {
    case "found":
      return t("Found releases");
    case "empty":
      return t("No releases found");
    case "verified":
      return t("Ready to play");
    case "cached":
      return t("Cached");
    case "uncached":
      return t("Not cached");
    case "unavailable":
      return t("Unavailable");
    case "budget":
      return t("Background allowance reached");
    case "canceled":
      return t("Cancelled");
    case "timeout":
      return t("Timed out");
    case "failed":
      return t("Failed");
    case "partial":
    case "mixed":
      return t("Mixed results");
    default:
      return t("Unknown");
  }
}

function costLabel(cost: Cost): string {
  switch (cost.resource) {
    case "bytes":
      return formatBytes(cost.amount);
    case "check":
      return `${t("Checks")} · ${formatNumber(cost.amount)}`;
    case "grab":
      return `${t("NZB grabs")} · ${formatNumber(cost.amount)}`;
    case "hit":
      return `${t("API requests")} · ${formatNumber(cost.amount)}`;
    case "account_add":
      return `${t("Requests to add to download account")} · ${formatNumber(cost.amount)}`;
    case "debrid":
      return `${t("Download service requests")} · ${formatNumber(cost.amount)}`;
    default:
      return `${t("Requests")} · ${formatNumber(cost.amount)}`;
  }
}

export function TitleSpending({
  initialPage,
  titleKey,
  title,
  footer,
}: {
  initialPage: SpendingPage;
  titleKey: string;
  title: string;
  footer: HTMLElement | null;
}) {
  const [earlier, setEarlier] = useState<Entry[]>([]);
  const [cursor, setCursor] = useState<Entry>();
  const state = useAsync(
    (signal) => (cursor ? loadTitleSpending(titleKey, signal, cursor) : Promise.resolve(null)),
    [titleKey],
    cursor?.id,
  );
  const page = cursor ? state.data : initialPage;
  const entries = cursor ? [...earlier, ...(page?.entries ?? [])] : initialPage.entries;
  const day = new Intl.DateTimeFormat(getLocale(), { dateStyle: "long" });
  const time = new Intl.DateTimeFormat(getLocale(), { timeStyle: "short" });
  return (
    <section aria-label={t("Release searches")} className="px-5 py-3">
      {state.error ? <ErrorPanel error={state.error} onRetry={() => void state.reload()} /> : null}
      {!entries.length && !state.error ? (
        <p className="py-4 text-sm text-fg-muted">
          {t("No searches recorded for this title yet.")}
        </p>
      ) : null}
      {entries.length > 0 ? (
        <ol className="m-0 list-none divide-y divide-border p-0">
          {entries.map((entry, index) => {
            const date = new Date(entry.started * 1000);
            const dateLabel = day.format(date);
            const prev = entries[index - 1];
            const newDay = !prev || dateLabel !== day.format(new Date(prev.started * 1000));
            const label =
              entry.kind === "search"
                ? t("Search")
                : entry.kind === "cache"
                  ? t("Cache check")
                  : t("Source check");
            return (
              <li key={entry.id} className="py-3">
                {newDay ? <h3 className="mb-3 mt-0 text-sm">{dateLabel}</h3> : null}
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="text-sm font-medium">{label}</span>
                  <time dateTime={date.toISOString()} className="text-xs text-fg-muted">
                    {time.format(date)}
                  </time>
                </div>
                {entry.title && entry.title !== title ? (
                  <p className="mt-1 text-sm">{entry.title}</p>
                ) : null}
                {entry.release || entry.source ? (
                  <p className="mt-1 break-words text-xs text-fg-muted">
                    {[entry.release, entry.source].filter(Boolean).join(" · ")}
                  </p>
                ) : null}
                {entry.releases?.map((release, i) => (
                  <p key={i} className="mt-1 break-words text-xs text-fg-muted">
                    {release.name} · {resultLabel(release.result)}
                  </p>
                ))}
                <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1">
                  <Badge variant="secondary">{resultLabel(entry.result)}</Badge>
                  {entry.costs.map((cost) => (
                    <span key={`${cost.resource}/${cost.source}`} className="text-xs text-fg-muted">
                      {[costLabel(cost), cost.source !== entry.source && cost.source]
                        .filter(Boolean)
                        .join(" · ")}
                    </span>
                  ))}
                  {entry.shared && entry.costs.length > 0 ? (
                    <span className="text-xs text-fg-muted">
                      {t("Shared across {count} releases", { count: entry.shared })}
                    </span>
                  ) : null}
                </div>
              </li>
            );
          })}
        </ol>
      ) : null}
      {footer && (page?.more ?? Boolean(cursor))
        ? createPortal(
            <Button
              size="sm"
              variant="outline"
              disabled={Boolean(cursor && (state.loading || state.error))}
              onClick={() => {
                setEarlier(entries);
                setCursor(entries.at(-1));
              }}
            >
              {t("Load more")}
            </Button>,
            footer,
          )
        : null}
    </section>
  );
}

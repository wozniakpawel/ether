import { Button } from "@braedonsaunders/appkit-ui";
import { ArrowUpRight } from "lucide-react";
import { t } from "../../../i18n";
import type { TitleDetail } from "../../../lib/contract";

export function tmdbHref(type: string, id: number | string) {
  return `https://www.themoviedb.org/${type === "show" ? "tv" : "movie"}/${encodeURIComponent(id)}`;
}

/** The title's own page on the sites whose id Ether has. */
export function titleSites(title: TitleDetail): { href: string; label: string }[] {
  const sites: { href: string; label: string }[] = [];
  if (title.type === "movie" || title.type === "show") {
    if (title.tmdbId)
      sites.push({ href: tmdbHref(title.type, title.tmdbId), label: t("Open in TMDB") });
    if (title.tvdbId)
      sites.push({
        href: `https://thetvdb.com/dereferrer/${title.type === "show" ? "series" : "movie"}/${title.tvdbId}`,
        label: t("Open in TheTVDB"),
      });
  }
  if (title.imdbId && /^tt\d+$/.test(title.imdbId))
    sites.push({ href: `https://www.imdb.com/title/${title.imdbId}/`, label: t("Open in IMDb") });
  return sites;
}

export function TitleSiteLinks({ title, onOpen }: { title: TitleDetail; onOpen: () => void }) {
  const sites = titleSites(title);
  if (!sites.length) return null;
  return (
    <div className="mt-0.5 grid gap-0.5 border-t border-border pt-1">
      {sites.map((site) => (
        <Button key={site.href} asChild variant="ghost" size="sm" className="justify-start">
          <a href={site.href} target="_blank" rel="noopener noreferrer" onClick={onOpen}>
            <ArrowUpRight size={15} aria-hidden />
            {site.label}
          </a>
        </Button>
      ))}
    </div>
  );
}

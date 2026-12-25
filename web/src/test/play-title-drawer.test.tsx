import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls } from "./harness";
import { renderAppWith } from "./routes";

const show = {
  key: "2000000000000100",
  title: "Harbor Lights",
  type: "show",
  tmdbId: 100,
  tvdbId: 4100,
  imdbId: "tt0000100",
};
const movie = {
  key: "1000000000000200",
  title: "Glass Orchard",
  type: "movie",
  tmdbId: 200,
  tvdbId: 4200,
  imdbId: "tt0000200",
};
const episode = {
  key: "4000000001000202",
  title: "Part 2",
  type: "episode",
  showTitle: show.title,
  showKey: show.key,
  season: 2,
  episode: 2,
};
const season = [1, 2, 3].map((number) => ({
  key: `400000000100020${number}`,
  season: 2,
  episode: number,
  title: `Part ${number}`,
  overview: `What happens in part ${number}`,
  airDate: "2024-03-01",
  aired: true,
}));

function renderPlay(
  title: { key: string; title: string },
  {
    gone = false,
    live = false,
    permissions,
  }: { gone?: boolean; live?: boolean; permissions?: string[] } = {},
) {
  return renderAppWith(
    "/activity/history?play=one",
    (_method, path) => {
      if (path === "/stats/plays/one")
        return {
          id: "one",
          username: "Sam",
          title: title.title,
          ratingKey: Number(title.key),
          device: "TV",
          decision: "directplay",
          started: 1_700_000_000,
          ended: 1_700_000_060,
          watchedMs: 60_000,
          bytes: 500_000,
          completed: true,
          ...(live ? { channelName: title.title } : {}),
        };
      if (path === `/catalog/title/${title.key}`)
        return gone
          ? Response.json({ error: { message: "Title not found" } }, { status: 404 })
          : title;
      if (path === `/catalog/title/${show.key}`) return show;
      if (path === `/catalog/title/${show.key}/schedule`)
        return {
          seasons: [{ season: 2, title: "Season 2", episodes: 3, aired: 3 }],
          episodes: season,
        };
      if (path === `/catalog/title/${show.key}/season/2`) return { season: 2, episodes: season };
      return undefined;
    },
    permissions
      ? {
          bootstrap: {
            admins: {
              id: 12,
              name: "Operator",
              role: { id: 2, name: "Operator", permissions, members: 1 },
            },
          },
        }
      : {},
  );
}

describe("title drawer from a play", () => {
  it("opens the film on top and brings the play back on the same tab", async () => {
    const { fake } = renderPlay(movie);
    const play = await screen.findByRole("dialog", { name: movie.title });
    fireEvent.click(within(play).getByRole("tab", { name: "Timeline" }));
    const link = await within(play).findByRole("button", { name: movie.title });
    const details = calls(fake, "POST", `/catalog/title/${movie.key}`).length;
    expect(calls(fake, "GET", `/catalog/title/${movie.key}/tags`)).toHaveLength(0);

    fireEvent.click(link);
    const overview = await screen.findByRole("tab", { name: "Releases" });
    const title = overview.closest<HTMLElement>('[role="dialog"]')!;
    expect(title).not.toBe(play);
    expect(calls(fake, "POST", `/catalog/title/${movie.key}`).length).toBe(details + 1);

    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(title).not.toBeInTheDocument());
    expect(play).toBeInTheDocument();
    expect(within(play).getByRole("tab", { name: "Timeline" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    await waitFor(() => expect(link).toHaveFocus());
  });

  it("opens an episode's show at that episode, from the poster too", async () => {
    renderPlay(episode);
    const play = await screen.findByRole("dialog", { name: episode.title });
    const links = await within(play).findAllByRole("button", { name: episode.title });
    expect(links).toHaveLength(2);
    fireEvent.click(links[1]!);
    const tab = await screen.findByRole("tab", { name: "Episodes" });
    expect(tab).toHaveAttribute("aria-selected", "true");
    const drawer = within(screen.getByRole("dialog", { name: show.title }));
    expect(await drawer.findByRole("button", { name: /Part 2/ })).toHaveAttribute(
      "aria-current",
      "true",
    );
    expect(drawer.getByRole("button", { name: /Part 1/ })).not.toHaveAttribute("aria-current");
  });

  it.each([
    ["Live TV", { live: true }],
    ["a deleted title", { gone: true }],
    ["an administrator without the libraries", { permissions: ["activity.view"] }],
  ])("shows plain text for %s", async (_name, options) => {
    renderPlay(movie, options);
    const play = await screen.findByRole("dialog", { name: movie.title });
    await within(play).findByText("Sam · TV");
    await waitFor(() => expect(screen.queryByText("Loading…")).toBeNull());
    expect(within(play).queryByRole("button", { name: movie.title })).toBeNull();
  });

  it.each([
    [
      movie,
      [
        ["Open in TMDB", "https://www.themoviedb.org/movie/200"],
        ["Open in TheTVDB", "https://thetvdb.com/dereferrer/movie/4200"],
        ["Open in IMDb", "https://www.imdb.com/title/tt0000200/"],
      ],
    ],
    [
      { ...show, imdbId: undefined },
      [
        ["Open in TMDB", "https://www.themoviedb.org/tv/100"],
        ["Open in TheTVDB", "https://thetvdb.com/dereferrer/series/4100"],
      ],
    ],
    [{ ...movie, tmdbId: undefined, tvdbId: undefined, imdbId: undefined }, []],
  ])("links the menu to the sites that Ether has an id for", async (title, sites) => {
    renderPlay(title);
    const play = await screen.findByRole("dialog", { name: title.title });
    fireEvent.click((await within(play).findAllByRole("button", { name: title.title }))[0]!);
    fireEvent.click(await screen.findByRole("button", { name: "Metadata" }));
    const menu = within(await screen.findByRole("dialog", { name: "Metadata" }));
    const links = menu.queryAllByRole("link");
    expect(links.map((link) => [link.textContent, link.getAttribute("href")])).toEqual(sites);
    for (const link of links) {
      expect(link).toHaveAttribute("target", "_blank");
      expect(link.getAttribute("rel")).toContain("noopener");
    }
  });
});

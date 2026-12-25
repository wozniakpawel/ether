import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { webPlayerPreferenceKey, type WebPlayerID } from "../lib/webPlayer";
import { renderApp } from "./harness";

const launchLabel = "Open the web player";
const episode = {
  key: "674",
  title: "The last light",
  type: "episode",
  showTitle: "Night Shift",
  season: 2,
  episode: 7,
};

const paths = {
  vela: "/vela/",
  jellyfin: "/jellyfin/web/ether-signin",
};

function renderPlay({
  offered = ["vela", "jellyfin"],
  resolvedKey = episode.key,
  live = false,
  delegated = false,
  launch,
}: {
  offered?: readonly WebPlayerID[];
  resolvedKey?: string | null;
  live?: boolean;
  delegated?: boolean;
  launch?: (id: WebPlayerID) => Response | Promise<Response>;
} = {}) {
  const issueCode = vi.fn((id: WebPlayerID) =>
    launch
      ? launch(id)
      : Response.json({ available: true, players: [{ id, url: paths[id] + "#code=test-code" }] }),
  );
  const discover = vi.fn(() =>
    Response.json({
      available: offered.length > 0,
      players: offered.map((id) => ({ id, url: paths[id] })),
    }),
  );
  const resolveTitle = vi.fn(() =>
    resolvedKey === null
      ? Response.json({ error: { message: "Title not found" } }, { status: 404 })
      : Response.json({ ...episode, key: resolvedKey }),
  );
  renderApp(
    "/activity/history?play=episode-play",
    delegated
      ? {
          bootstrap: {
            admins: {
              id: 12,
              name: "Operator",
              role: {
                id: 2,
                name: "Activity operator",
                permissions: ["activity.view"],
                members: 1,
              },
            },
          },
        }
      : {},
    (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const url = new URL(String(input), window.location.href);
        switch (url.pathname) {
          case "/ether/api/stats/plays/episode-play":
            return Response.json({
              id: "episode-play",
              username: "Sam",
              title: episode.title,
              ratingKey: Number(episode.key),
              device: "TV",
              decision: "directplay",
              started: 1_700_000_000,
              ended: 1_700_000_060,
              watchedMs: 60_000,
              bytes: 500_000,
              completed: true,
              ...(live ? { channelNumber: "9" } : {}),
            });
          case `/ether/api/catalog/title/${episode.key}`:
            return resolveTitle();
          case "/ether/api/web-player":
            return init?.method === "POST"
              ? issueCode(url.searchParams.get("app") as WebPlayerID)
              : discover();
          default:
            return fetch(input, init);
        }
      };
    },
  );
  return { issueCode, discover, resolveTitle };
}

function mockTab() {
  const tab = { opener: {}, location: { replace: vi.fn() }, close: vi.fn() };
  const open = vi.spyOn(window, "open").mockReturnValue(tab as unknown as Window);
  return { tab, open };
}

afterEach(() => {
  localStorage.removeItem(webPlayerPreferenceKey);
  vi.restoreAllMocks();
});

describe("Activity drawer web player", () => {
  it.each([
    ["jellyfin", ["vela", "jellyfin"], "jellyfin"],
    ["vela", ["jellyfin"], "jellyfin"],
  ] satisfies [WebPlayerID, WebPlayerID[], WebPlayerID][])(
    "opens the current episode with preference %s and offers %j",
    async (preferred, offered, selected) => {
      localStorage.setItem(webPlayerPreferenceKey, preferred);
      const { tab, open } = mockTab();
      const { issueCode } = renderPlay({ offered });
      const dialog = within(await screen.findByRole("dialog", { name: episode.title }));
      fireEvent.click(await dialog.findByRole("button", { name: launchLabel }));

      await waitFor(() => expect(tab.location.replace).toHaveBeenCalledOnce());
      expect(open).toHaveBeenCalledExactlyOnceWith("about:blank", "_blank");
      expect(issueCode).toHaveBeenCalledExactlyOnceWith(selected);
      expect(tab.opener).toBeNull();
      const target = new URL(tab.location.replace.mock.calls[0]![0] as string);
      expect(target.origin).toBe(window.location.origin);
      expect(target.pathname).toBe(paths[selected]);
      expect(Object.fromEntries(new URLSearchParams(target.hash.slice(1)))).toEqual({
        code: "test-code",
        console: window.location.origin + "/ether/",
        item: "000000000000000100000000000002a2",
      });
    },
  );

  it.each([
    ["delegated administrator", { delegated: true }],
    ["no players", { offered: [] }],
    ["selected Vela even with Jellyfin available", { offered: ["vela", "jellyfin"] }],
    ["Vela only", { offered: ["vela"] }],
    ["live channel even with a title key", { live: true }],
    ["missing title", { resolvedKey: null }],
    ["different resolved key", { resolvedKey: "675" }],
  ] as const)("shows no launch controls for %s", async (_name, options) => {
    const open = vi.spyOn(window, "open");
    const { discover, issueCode, resolveTitle } = renderPlay(options);
    const dialog = within(await screen.findByRole("dialog", { name: episode.title }));
    await dialog.findByText("Sam · TV");
    if ("delegated" in options) expect(discover).not.toHaveBeenCalled();
    else await waitFor(() => expect(discover).toHaveBeenCalled());
    if ("live" in options) expect(resolveTitle).not.toHaveBeenCalled();
    else await waitFor(() => expect(resolveTitle).toHaveBeenCalled());
    expect(dialog.queryByRole("button", { name: launchLabel })).toBeNull();
    expect(open).not.toHaveBeenCalled();
    expect(issueCode).not.toHaveBeenCalled();
  });

  it.each([
    ["a failed sign-in", Response.json({}, { status: 503 })],
    ["a non-HTTP destination", "javascript:void(0)"],
    ["a destination with credentials", "https://user:pass@example.test/player"],
  ] as const)("shows a failure and ignores repeat clicks for %s", async (_name, target) => {
    let finish: (response: Response) => void = () => {};
    const pending = new Promise<Response>((resolve) => {
      finish = resolve;
    });
    const { tab, open } = mockTab();
    const { issueCode } = renderPlay({ offered: ["jellyfin"], launch: () => pending });
    const dialog = within(await screen.findByRole("dialog", { name: episode.title }));
    const button = await dialog.findByRole("button", { name: launchLabel });
    fireEvent.click(button);
    expect(button).toBeDisabled();
    fireEvent.click(button);
    expect(open).toHaveBeenCalledOnce();
    expect(issueCode).toHaveBeenCalledOnce();

    finish(
      typeof target === "string"
        ? Response.json({ available: true, players: [{ id: "jellyfin", url: target }] })
        : target,
    );
    expect(await dialog.findByRole("alert")).toHaveTextContent(
      "Could not open the web player. Try again.",
    );
    expect(tab.close).toHaveBeenCalledOnce();
    expect(tab.location.replace).not.toHaveBeenCalled();
    expect(button).toBeEnabled();
  });
});

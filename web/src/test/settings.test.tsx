import { systemMessageKey, type MessageCatalog } from "@braedonsaunders/appkit-i18n";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeAll, afterEach, describe, expect, it, vi } from "vitest";
import { loadLocale } from "../i18n";
import de from "../i18n/locales/de.json";
import { calls, renderApp, openSection } from "./harness";
import { renderAppWith } from "./routes";

const german = (source: string) => {
  const entry = (de as MessageCatalog)[systemMessageKey(source)];
  if (typeof entry !== "string") throw new Error(`no German copy for ${source}`);
  return entry;
};

// Load the lazy route before DOM assertions start their timeout.
beforeAll(async () => {
  await import("../pages/settings/pages");
});

const WAIT = { timeout: 4000 };

afterEach(async () => {
  localStorage.clear();
  await loadLocale("en");
});

describe("Settings", () => {
  it("fills a proxy suggestion and tests the connection inline", async () => {
    const { fake } = renderApp("/server");
    fireEvent.click(await screen.findByLabelText("Send sources through a proxy", {}, WAIT));
    fireEvent.click(screen.getByRole("button", { name: "Common proxy setups" }));
    fireEvent.click(
      within(await screen.findByRole("listbox", { hidden: true })).getByText(
        "VPN container (Gluetun) on a shared Docker network",
      ),
    );
    expect(screen.getByLabelText("Proxy address")).toHaveValue("http://gluetun:8888");
    fireEvent.click(
      screen.getByRole("button", { name: "More options: How Ether reaches the internet" }),
    );
    fireEvent.click(screen.getByLabelText("Plex account services (plex.tv)"));
    fireEvent.click(screen.getByRole("button", { name: "Test connection" }));
    expect(await screen.findByText("Split tunnel working", {}, WAIT)).toBeVisible();
    expect(screen.getByText("Plex account services will use 198.51.100.20")).toBeVisible();
    expect(calls(fake, "POST", "/outbound/check")[0]?.body).toMatchObject({
      enabled: true,
      url: "http://gluetun:8888",
      plextv: true,
    });
  });
  it("keeps environment-owned outbound fields read-only", async () => {
    renderApp("/server", {}, (fake) => {
      fake.state.boot.locked = [
        "outbound.enabled",
        "outbound.url",
        "outbound.username",
        "outbound.password",
        "outbound.debrid",
        "outbound.plextv",
      ];
      fake.state.config.outbound = {
        ...fake.state.config.outbound!,
        enabled: true,
        url: "http://warp:40000",
        debrid: false,
        plextv: true,
      };
    });

    expect(await screen.findByLabelText("Send sources through a proxy", {}, WAIT)).toBeDisabled();
    expect(screen.getByText("Fixed by operator policy")).toBeVisible();
    expect(screen.getByLabelText("Proxy address")).toBeDisabled();
    fireEvent.click(
      screen.getByRole("button", { name: "More options: How Ether reaches the internet" }),
    );
    expect(screen.getByLabelText("Username")).toBeDisabled();
    expect(screen.getByLabelText("Password")).toBeDisabled();
    expect(screen.getByLabelText("Debrid services and streams")).toBeDisabled();
    expect(screen.getByLabelText("Plex account services (plex.tv)")).toBeDisabled();
    expect(screen.getByLabelText("Names that stay on this network")).toBeEnabled();
  });
  it("validates proxy rules and keeps environment rules masked and read-only", async () => {
    const { fake } = renderApp("/server", {}, (f) => {
      f.state.config.outbound = {
        enabled: false,
        url: "",
        indexers: true,
        stremio: true,
        liveTV: true,
        debrid: true,
        usenet: true,
        metadata: false,
        rules: [{ host: "plex.tv", proxy: "http://operator:%00@warp:8888" }],
      };
      f.state.boot.locked = ["outbound.rules.plex.tv"];
      f.state.boot.environmentLocks = { "outbound.rules.plex.tv": "ETHER_OUTBOUND_PROXY_RULES" };
    });
    expect(await screen.findByText("Set by the environment", {}, WAIT)).toBeVisible();
    expect(screen.getByText("http://operator:••••@warp:8888")).toBeVisible();
    expect(screen.queryByText(/%00/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Add rule" }));
    fireEvent.click(screen.getByRole("button", { name: "Save rule" }));
    expect(
      await screen.findByText("Enter a hostname or a domain starting with a dot."),
    ).toBeVisible();
    fireEvent.change(screen.getByLabelText("Host"), {
      target: { value: "https://addon.example:5678/path?query=value" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save rule" }));
    expect(await screen.findByText("addon.example")).toBeVisible();
    expect(fake.state.config.outbound?.rules).toContainEqual({
      host: "addon.example",
      proxy: "direct",
    });
  });

  it("removes How apps connect from General and saves dedicated app ports on the app page", async () => {
    const general = renderApp("/server", {}, (f) => {
      f.state.config.frontends = {
        plex: { enabled: true },
        jellyfin: { enabled: true },
        emby: { enabled: false },
      };
    });
    expect(await screen.findByLabelText("Server name", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "How apps connect" })).toBeNull();
    expect(screen.queryByLabelText("Jellyfin port")).toBeNull();
    expect(screen.queryByLabelText("Plex port")).toBeNull();
    general.unmount();

    const { fake } = renderApp("/apps/jellyfin", {}, (f) => {
      f.state.config.frontends = {
        plex: { enabled: true },
        jellyfin: { enabled: true },
        emby: { enabled: false },
      };
    });
    const port = await screen.findByRole("spinbutton", { name: "Port" }, WAIT);
    await waitFor(() => {
      expect(port).toBeEnabled();
      expect(port).toHaveValue(8096);
    }, WAIT);
    expect(screen.getByRole("link", { name: "http://192.168.1.20:8096" })).toBeVisible();
    expect(screen.getByText("Also reachable at")).toBeVisible();
    expect(screen.getByText("http://192.168.1.20:32400/jellyfin")).toBeVisible();
    expect(screen.getByText("https://jellyfin.example.com")).toBeVisible();
    fireEvent.change(port, { target: { value: "8098" } });
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(
      () =>
        expect(calls(fake, "PUT", "/frontends/jellyfin/settings")[0]?.body).toMatchObject({
          port: 8098,
        }),
      WAIT,
    );
  });

  it("shows server listener power options on General and secondary interface labels on app pages", async () => {
    const overview = renderApp("/server");
    expect(await screen.findByRole("heading", { name: "Server address" }, WAIT)).toBeVisible();
    expect(screen.queryByLabelText("Listen address")).toBeNull();
    fireEvent.click(
      await screen.findByRole("button", { name: "More options: Server address" }, WAIT),
    );
    expect(screen.getByLabelText("Listen address")).toBeInTheDocument();
    overview.unmount();

    renderAppWith("/apps/jellyfin", (method, path) => {
      if (method === "GET" && path === "/frontends") {
        return [
          {
            descriptor: { id: "jellyfin", name: "Jellyfin", defaultPort: 8096 },
            enabled: true,
            status: {
              connectUrls: [
                "http://192.168.1.65:32550/jellyfin",
                "http://192.168.1.65:8096",
                "http://100.65.221.123:8096",
                "http://[fd79:f184::1]:8096",
                "http://10.255.0.2:8096",
              ],
              addresses: ["http://192.168.1.65:8096"],
            },
          },
        ];
      }
      if (method === "GET" && path === "/frontends/jellyfin/settings") {
        return { port: 8096 };
      }
      return undefined;
    });

    expect(
      await screen.findByRole("link", { name: "http://192.168.1.65:8096" }, WAIT),
    ).toBeVisible();
    expect(screen.getByText("Also reachable at")).toBeVisible();
    expect(screen.getByText("Tailscale")).toBeVisible();
    expect(screen.getByText("LAN IPv6")).toBeVisible();
    expect(screen.getByText("Other network interface")).toBeVisible();
  });

  it("shows and filters client families reported by other protocols", async () => {
    renderApp("/playback/devices");
    expect(await screen.findByText("Stremio TV", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Protocol" }));
    fireEvent.click(
      within(await screen.findByRole("listbox", { hidden: true })).getByText("Stremio"),
    );
    expect(screen.getByText("Stremio TV")).toBeInTheDocument();
    expect(screen.queryByText("Jellyfin TV")).toBeNull();
  });
  it("saves automatic franchise visibility without changing other catalog settings", async () => {
    const { fake } = renderApp("/services/tmdb");
    const toggle = await screen.findByLabelText("Hide automatic franchise collections", {}, WAIT);
    expect(toggle).not.toBeChecked();
    const before = { ...fake.state.config.catalog };
    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/catalog")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/catalog")[0]!.body).toEqual({
      ...before,
      hideFranchiseCollections: true,
    });
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
    );
    fireEvent.click(screen.getByLabelText("Hide automatic franchise collections"));
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/catalog")).toHaveLength(2), WAIT);
    expect(calls(fake, "PUT", "/config/catalog")[1]!.body).toEqual({
      ...before,
      hideFranchiseCollections: false,
    });
  });

  it("round-trips redacted secrets and saves only the changed service", async () => {
    const { fake } = renderApp("/services/opensubtitles", {}, (f) => {
      f.state.config.openSubtitles = {
        enabled: true,
        apiKey: "••••",
        username: "sam",
        password: "••••",
      };
    });
    expect(await screen.findByRole("heading", { name: "Integrations" }, WAIT)).toBeInTheDocument();
    fireEvent.change(await screen.findByLabelText("Username", {}, WAIT), {
      target: { value: "sam.rivera" },
    });
    fireEvent.click(
      screen.getByRole("switch", {
        name: "Download a subtitle automatically when playback starts",
      }),
    );
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/opensubtitles")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/opensubtitles")[0]!.body).toEqual({
      enabled: true,
      apiKey: "••••",
      username: "sam.rivera",
      password: "••••",
      automaticPreferred: true,
    });
    expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(0);
    expect(calls(fake, "PUT", "/config/llm")).toHaveLength(0);
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
    );
  });

  it("offers the automatic download where SubDL is set up, as the same setting", async () => {
    const { fake } = renderApp("/services/subdl", {}, (f) => {
      f.state.config.subdl = { enabled: true, apiKey: "••••" };
    });
    fireEvent.click(
      await screen.findByRole(
        "switch",
        { name: "Download a subtitle automatically when playback starts" },
        WAIT,
      ),
    );
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/opensubtitles")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/opensubtitles")[0]!.body).toMatchObject({
      enabled: false,
      automaticPreferred: true,
    });
    expect(calls(fake, "PUT", "/config/subdl")).toHaveLength(0);
  });

  it("lists catalogue sources with TMDB first alongside other integrations", async () => {
    renderApp("/services");
    const required = await screen.findByRole("region", { name: "Catalogues" }, WAIT);
    expect(screen.queryByRole("region", { name: "Essentials" })).toBeNull();
    expect(within(required).getByRole("listitem", { name: "TMDB" })).toBeInTheDocument();
    expect(await screen.findByRole("link", { name: "Manage TMDB" }, WAIT)).toHaveAttribute(
      "href",
      "/services/tmdb",
    );
    const artwork = screen.getByRole("region", { name: "Metadata" });
    const posters = await within(artwork).findByRole("listitem", { name: "PostersPlus" }, WAIT);
    const ratings = within(artwork).getByRole("listitem", { name: "OMDb and MDBList" });
    expect(posters.parentElement).toBe(ratings.parentElement);
    for (const name of ["Debrid", "Prowlarr", "Plex"])
      expect(screen.queryByRole("listitem", { name })).toBeNull();
    for (const name of [/Catalog settings/, /Sources › Debrid/, /Sources › Indexers/])
      expect(screen.queryByRole("link", { name })).toBeNull();
    expect(screen.getByRole("link", { name: "Manage Language model" })).toHaveAttribute(
      "href",
      "/services/llm",
    );
    for (const card of ["Trakt", "OpenSubtitles", "OMDb and MDBList"]) {
      const item = screen.getByRole("listitem", { name: card });
      expect(within(item).getByRole("button", { name: `Set up ${card}` })).toBeInTheDocument();
      expect(within(item).getByRole("switch")).toBeInTheDocument();
    }
    expect(within(posters).getByRole("switch")).toBeInTheDocument();
    expect(
      within(screen.getByRole("listitem", { name: "Language model" })).getByText("No calls yet"),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "Test Trakt" })).toBeNull();
    expect(screen.getByRole("listitem", { name: "TheIntroDB" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save Simkl settings" })).toBeNull();
    expect(screen.queryByRole("switch", { name: "Prowlarr enabled" })).toBeNull();
    expect(screen.getByRole("switch", { name: "TMDB enabled" })).toBeChecked();
    expect(screen.getByRole("switch", { name: "TheTVDB enabled" })).not.toBeChecked();
  });

  it("keeps the TheIntroDB key, health and test on its integration tab", async () => {
    const { fake } = renderApp("/services/introdb", {}, (f) => {
      f.state.config.markers = { theIntroDb: true, apiKey: "" };
    });
    expect(await screen.findByLabelText("Optional TheIntroDB key", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Test TheIntroDB" })).toBeInTheDocument();
    expect(screen.getAllByText("Public lookup").length).toBeGreaterThan(0);
    fireEvent.change(screen.getByLabelText("Optional TheIntroDB key"), {
      target: { value: "intro-key" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Test TheIntroDB" }));
    await waitFor(() => expect(calls(fake, "POST", "/test/introdb")).toHaveLength(1), WAIT);
    expect(calls(fake, "POST", "/test/introdb")[0]!.body).toEqual({ apiKey: "intro-key" });
  });

  it("saves and tests the TMDB key from Integrations", async () => {
    const { fake } = renderApp("/services/overview");
    fireEvent.click(await screen.findByRole("link", { name: "Manage TMDB" }, WAIT));
    const keyField = await screen.findByLabelText("TMDB API key");
    expect(screen.getByRole("radio", { name: /On digital release/ })).toBeVisible();
    fireEvent.change(keyField, {
      target: { value: "tmdb-key" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Test" }));
    await waitFor(
      () => expect(calls(fake, "POST", "/test/tmdb")[0]?.body).toEqual({ key: "tmdb-key" }),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(
      () =>
        expect(calls(fake, "PUT", "/config/catalog")[0]?.body).toMatchObject({
          tmdbKey: "tmdb-key",
        }),
      WAIT,
    );
  });

  it("keeps a Trakt draft when another integration is toggled", async () => {
    const { fake } = renderApp("/services/trakt", {}, (f) => {
      f.state.config.trakt = { enabled: true, clientId: "old", clientSecret: "••••" };
      f.state.config.openSubtitles = {
        enabled: false,
        apiKey: "",
        username: "",
        password: "",
      };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "my-client" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    fireEvent.click(await screen.findByRole("switch", { name: "OpenSubtitles enabled" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "Save and enable" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/opensubtitles")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/opensubtitles")[0]!.body).toMatchObject({ enabled: true });
    expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(0);
    fireEvent.click(screen.getByRole("tab", { name: "Trakt" }));
    expect(await screen.findByLabelText("Client ID", {}, WAIT)).toHaveValue("my-client");
  });

  it("cancels setup without enabling the service or opening its tab", async () => {
    const { fake } = renderApp("/services");
    fireEvent.click(await screen.findByRole("switch", { name: "Trakt enabled" }, WAIT));
    const dialog = await screen.findByRole("dialog", { name: "Set up Trakt" }, WAIT);
    expect(within(dialog).getByLabelText("Client ID")).toHaveValue("");
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(0);
    expect(screen.getByRole("switch", { name: "Trakt enabled" })).not.toBeChecked();
    expect(screen.queryByRole("tab", { name: "Trakt" })).toBeNull();
  });

  it("enables a service only after setup saves the required field", async () => {
    const { fake } = renderApp("/services");
    fireEvent.click(await screen.findByRole("switch", { name: "Trakt enabled" }, WAIT));
    const dialog = await screen.findByRole("dialog", { name: "Set up Trakt" }, WAIT);
    fireEvent.change(within(dialog).getByLabelText("Client ID"), {
      target: { value: "cid" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save and enable" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/trakt")[0]!.body).toMatchObject({
      enabled: true,
      clientId: "cid",
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByRole("switch", { name: "Trakt enabled" })).toBeChecked();
    expect(screen.getByRole("tab", { name: "Trakt" })).toBeInTheDocument();
  });

  it("keeps the switch off when setup save is rejected", async () => {
    const { fake } = renderApp("/services", {}, (f) => {
      const orig = f.fetch;
      f.fetch = async (input, init) => {
        const url = new URL(String(input), "http://localhost");
        const path = url.pathname.replace(/^\/ether\/api/, "");
        const method = (init?.method ?? "GET").toUpperCase();
        if (method === "PUT" && path === "/config/trakt") {
          const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
          f.state.calls.push({ method, path, body });
          return new Response(
            JSON.stringify({
              error: {
                code: "validation",
                message: "configuration is invalid",
                fields: [{ field: "trakt.clientId", message: "looks malformed" }],
              },
            }),
            { status: 400 },
          );
        }
        return orig(input, init);
      };
    });
    fireEvent.click(await screen.findByRole("switch", { name: "Trakt enabled" }, WAIT));
    const dialog = await screen.findByRole("dialog", { name: "Set up Trakt" }, WAIT);
    fireEvent.change(within(dialog).getByLabelText("Client ID"), {
      target: { value: "bad id" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save and enable" }));
    expect((await screen.findAllByText("looks malformed", {}, WAIT)).length).toBeGreaterThan(0);
    expect(screen.getByRole("dialog", { name: "Set up Trakt" })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Trakt enabled", hidden: true })).not.toBeChecked();
    expect(screen.queryByRole("tab", { name: "Trakt" })).toBeNull();
    expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(1);
  });

  it("shows Overview when a disabled integration link is opened", async () => {
    renderApp("/services/trakt");
    expect(await screen.findByRole("button", { name: "Set up Trakt" }, WAIT)).toBeVisible();
    expect(await screen.findByRole("tab", { name: "Overview" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("turns a service off without sending its stored secrets", async () => {
    const { fake } = renderApp("/services", {}, (f) => {
      f.state.config.trakt = { enabled: true, clientId: "cid", clientSecret: "••••" };
    });
    fireEvent.click(await screen.findByRole("switch", { name: "Trakt enabled" }, WAIT));
    await waitFor(() => expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/trakt")[0]!.body).toEqual({ enabled: false });
  });

  it("gives each service its own tab with its connection test", async () => {
    const { fake } = renderApp("/services/trakt", { llmHealth: "failing" }, (f) => {
      f.state.config.llm.enabled = true;
      f.state.config.trakt = {
        enabled: true,
        clientId: "cid",
        clientSecret: "",
      };
    });
    expect(await screen.findByRole("button", { name: "Test Trakt" }, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Test endpoint" })).toBeNull();
    fireEvent.click(await screen.findByRole("tab", { name: "Language model" }, WAIT));
    expect(await screen.findByRole("button", { name: "Test endpoint" }, WAIT)).toBeInTheDocument();
    expect(await screen.findByRole("heading", { name: "Language features" }, WAIT)).toBeVisible();
    expect(
      (await screen.findAllByText("Calls failing")).some((badge) => !badge.closest("[hidden]")),
    ).toBe(true);
    expect(screen.getByText("The provider is unavailable.")).toBeVisible();
    expect(calls(fake, "POST", "/test/llm")).toHaveLength(0);
  });

  it("picks a language-model provider and a model from its live list", async () => {
    const { fake } = renderApp("/services/llm");
    fireEvent.click(await screen.findByRole("button", { name: "Provider" }, WAIT));
    fireEvent.click(await screen.findByRole("option", { name: /Anthropic — Claude/ }, WAIT));
    // Switching provider clears the old provider's model.
    expect(await screen.findByRole("button", { name: "Model" }, WAIT)).toHaveTextContent(
      "Choose a model",
    );
    fireEvent.change(screen.getByLabelText("API key"), { target: { value: "sk-ant-test" } });
    await waitFor(
      () =>
        expect(calls(fake, "POST", "/llm/models").at(-1)?.body).toMatchObject({
          provider: "anthropic",
          apiKey: "sk-ant-test",
        }),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Model" }));
    fireEvent.click(await screen.findByRole("option", { name: /claude-opus-5-5/ }, WAIT));
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/llm")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/llm")[0]!.body).toEqual({
      enabled: true,
      provider: "anthropic",
      baseUrl: "",
      apiKey: "sk-ant-test",
      model: "claude-opus-5-5",
    });
  });

  it("accepts a typed model ID and shows the provider's listing error", async () => {
    renderApp("/services/llm", {}, (f) => {
      f.state.config.llm = {
        enabled: true,
        provider: "openai",
        baseUrl: "",
        apiKey: "bad",
        model: "",
      };
    });
    fireEvent.click(await screen.findByRole("button", { name: "Model" }, WAIT));
    expect(
      await screen.findByText(/Couldn't load models: 401: invalid key/, {}, WAIT),
    ).toBeTruthy();
    fireEvent.change(screen.getByPlaceholderText("Search or type a model ID…"), {
      target: { value: "gpt-5-preview" },
    });
    fireEvent.click(await screen.findByRole("option", { name: /gpt-5-preview/ }, WAIT));
    expect(screen.getByRole("button", { name: "Model" })).toHaveTextContent("gpt-5-preview");
  });

  it("keeps unsaved edits across tabs and saves them together", async () => {
    const { fake } = renderApp("/services/trakt", {}, (f) => {
      f.state.config.trakt = { ...f.state.config.trakt, enabled: true };
      f.state.config.openSubtitles = { ...f.state.config.openSubtitles, enabled: true };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "my-client" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "OpenSubtitles" }));
    fireEvent.change(await screen.findByLabelText("Username", {}, WAIT), {
      target: { value: "sam" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "Trakt" }));
    expect(await screen.findByLabelText("Client ID", {}, WAIT)).toHaveValue("my-client");
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/opensubtitles")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/trakt")[0]!.body).toMatchObject({ clientId: "my-client" });
  });

  it("jumps to the tab holding a field the server rejected", async () => {
    renderApp("/services/trakt", {}, (f) => {
      f.state.config.trakt = {
        enabled: true,
        clientId: "old",
        clientSecret: "",
      };
      const orig = f.fetch;
      f.fetch = async (input, init) => {
        const url = new URL(String(input), "http://localhost");
        const path = url.pathname.replace(/^\/ether\/api/, "");
        const method = (init?.method ?? "GET").toUpperCase();
        if (method === "PUT" && path === "/config/trakt") {
          return new Response(
            JSON.stringify({
              error: {
                code: "validation",
                message: "configuration is invalid",
                fields: [{ field: "trakt.clientId", message: "looks malformed" }],
              },
            }),
            { status: 400 },
          );
        }
        return orig(input, init);
      };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "bad id" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    await screen.findByRole("region", { name: "Watch tracking" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(
      () =>
        expect(screen.getByRole("tab", { name: "Trakt" })).toHaveAttribute("aria-selected", "true"),
      WAIT,
    );
    expect(await screen.findByLabelText("Client ID", {}, WAIT)).toHaveValue("bad id");
    expect(screen.getAllByText("looks malformed").length).toBeGreaterThan(0);
    expect(screen.getByRole("region", { name: "Unsaved changes" })).toBeInTheDocument();
  });

  it("shows server validation errors next to the field", async () => {
    const { fake } = renderApp("/server");
    const name = await screen.findByLabelText("Server name", {}, WAIT);
    expect(screen.queryByRole("button", { name: /^Edit / })).toBeNull();
    const original = fake.fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input).endsWith("/config/server") && init?.method === "PUT") {
          return new Response(
            JSON.stringify({
              error: {
                code: "validation",
                message: "configuration is invalid",
                fields: [{ field: "server.friendlyName", message: "is required" }],
              },
            }),
            { status: 400 },
          );
        }
        return original(input, init);
      }),
    );
    fireEvent.change(name, { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    expect(
      (await screen.findAllByText("Please fix the highlighted fields", {}, WAIT)).length,
    ).toBeGreaterThan(0);
    expect(screen.getAllByText("is required").length).toBeGreaterThan(0);
  });

  it("keeps General one page with no tabs for simkl, availability or shared cache", async () => {
    renderApp("/server", {}, (f) => {
      f.state.config = {
        ...f.state.config,
        simkl: { enabled: true, clientId: "id", clientSecret: "••••" },
        sharedCache: { dir: "/nas", budgetBytes: 1 },
      } as never;
    });
    expect(await screen.findByLabelText("Server name", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("tablist")).not.toBeInTheDocument();
    for (const name of ["Server", "Simkl", "Availability", "Shared Cache", "Downloads"])
      expect(screen.queryByRole("tab", { name })).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "How Ether reaches the internet" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Run setup wizard" })).toBeVisible();
  });

  it("keeps unknown config off General and tucks power options under More options", async () => {
    renderApp("/server", {}, (f) => {
      f.state.config = {
        ...f.state.config,
        experiments: { enabled: true, explore: 0.2 },
      } as never;
    });
    expect(await screen.findByLabelText("Server name", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByText(/ready for viewers/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "How apps connect" })).not.toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Experiments" })).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Listen address")).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Advanced" })).not.toBeInTheDocument();
    // Moved off General: logging to Maintenance › Logs, stream limits to Playback.
    expect(screen.queryByLabelText("Log level")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "More options: Who can watch at once" }),
    ).not.toBeInTheDocument();
  });

  it("does not keep a General poster alias", async () => {
    renderApp("/server/posters");
    expect((await screen.findAllByRole("link", { name: "Overview" }, WAIT)).length).toBeGreaterThan(
      0,
    );
    expect(screen.queryByRole("heading", { name: "General" })).not.toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "Ether posters" })).not.toBeInTheDocument();
  });

  it("keeps a Plex remote edit while Downloads saves from its Plex sub-tab", async () => {
    const { fake } = renderApp("/apps/plex/remote");
    const remote = await screen.findByLabelText("Allow remote access", {}, WAIT);
    const before = (remote as HTMLInputElement).checked;
    fireEvent.click(remote);
    await openSection("Downloads", "Plex settings");
    fireEvent.click(await screen.findByLabelText("Friends can download", {}, WAIT));
    expect(screen.queryByLabelText("Allow remote access")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/plex")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).toMatchObject({ remoteAccess: !before });
    type Saved = { plex: { remoteAccess: boolean }; downloads: { allowFriends: boolean } };
    const live = () => fake.state.config as unknown as Saved;
    // Each form saves its own section, so neither save can undo the other.
    await waitFor(() => expect(live().downloads.allowFriends).toBe(true), WAIT);
    expect(live().plex.remoteAccess).toBe(!before);
  });

  it("saves trailers on Pre-rolls and up-next picks on Extras together", async () => {
    const { fake } = renderApp("/playback/prerolls");
    type Saved = { extras: { enabled: boolean }; personalize: { postPlay: boolean } };
    const live = () => fake.state.config as unknown as Saved;
    const trailers = Boolean(live().extras?.enabled);
    const upNext = Boolean(live().personalize?.postPlay);
    fireEvent.click(await screen.findByLabelText("Trailers and Cinema Trailers", {}, WAIT));
    fireEvent.click(screen.getByRole("tab", { name: "Extras" }));
    fireEvent.click(await screen.findByLabelText("Personal “up next” picks", {}, WAIT));
    expect(screen.getByRole("switch", { name: "Skip intro" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    // Each form saves its own section, so neither save undoes the other.
    await waitFor(() => expect(live().extras.enabled).toBe(!trailers), WAIT);
    expect(live().personalize.postPlay).toBe(!upNext);
  });

  it("opens title detail settings from the old Personal touches link", async () => {
    renderApp("/viewers/personal-touches");
    expect(
      await screen.findByLabelText("Match and finish time on details", {}, WAIT),
    ).toBeVisible();
    expect(screen.getByLabelText("Finish time format")).toBeVisible();
    expect(screen.queryByLabelText("Adapt Home to tonight's browsing")).toBeNull();
  });

  it("keeps Plex account and connection settings inside its enabled app tab", async () => {
    renderApp("/apps/plex");
    expect(await screen.findByRole("button", { name: "Sign out of Plex" }, WAIT)).toBeVisible();
    expect(screen.getAllByText("Claimed by Plex account Morgan").length).toBeGreaterThan(0);
    expect(screen.queryByRole("switch", { name: "Claimed" })).toBeNull();
    expect(screen.queryByLabelText("Owner token")).toBeNull();
    expect(screen.queryByLabelText("Allow remote access")).toBeNull();
    await openSection("Remote access", "Plex settings");
    expect(await screen.findByRole("heading", { name: "Connection checks" }, WAIT)).toBeVisible();
    expect(screen.getByLabelText("Allow remote access")).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Secure connections" })).toBeNull();
  });

  it("offers to trust a reverse proxy that forwards visitor addresses, saving only on Save", async () => {
    const { fake } = renderApp("/apps/overview", { untrustedProxy: true });
    expect(
      await screen.findByText("A reverse proxy is not trusted yet", {}, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByText(/npm \(172\.18\.0\.2\) is forwarding visitor addresses/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Trust npm" }));
    await waitFor(() =>
      expect(screen.queryByText("A reverse proxy is not trusted yet")).toBeNull(),
    );
    expect(calls(fake, "PUT", "/config/server")).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/server")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/server")[0]!.body).toMatchObject({
      trustedProxyCIDRs: ["npm"],
    });
  });

  it("saves and reloads Home networks from Away from home", async () => {
    const { fake } = renderApp("/apps/overview");
    const input = await screen.findByLabelText("Home networks", {}, WAIT);
    fireEvent.change(input, { target: { value: "203.0.113.8, home.example.com" } });
    expect(calls(fake, "PUT", "/config/server")).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => {
      expect(calls(fake, "PUT", "/config/server")[0]?.body).toMatchObject({
        homeNetworks: ["203.0.113.8", "home.example.com"],
      });
      expect(fake.state.config.server.homeNetworks).toEqual(["203.0.113.8", "home.example.com"]);
    }, WAIT);
  });

  it("saves the custom address while keeping a rejected Home networks edit for correction", async () => {
    const { fake } = renderApp("/apps/overview");
    vi.mocked(fetch).mockImplementation((input, init) => {
      if (init?.method === "PUT" && String(input).endsWith("/config/server")) {
        return Promise.resolve(
          Response.json(
            {
              error: {
                code: "validation",
                fields: [
                  {
                    field: "server.homeNetworks",
                    message:
                      "Enter a specific address, such as 192.168.7.129, 192.168.7.0/24, or home.example.com.",
                  },
                ],
              },
            },
            { status: 400 },
          ),
        );
      }
      return fake.fetch(input, init);
    });
    const home = await screen.findByLabelText("Home networks", {}, WAIT);
    const custom = await screen.findByLabelText("Custom server URLs", {}, WAIT);
    fireEvent.change(home, { target: { value: "::/0" } });
    fireEvent.change(custom, { target: { value: "http://192.168.7.129:3400/" } });
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => {
      expect(fake.state.config.plex.customUrls).toEqual(["http://192.168.7.129:3400/"]);
      expect(home).toHaveValue("::/0");
      expect(home).toHaveAttribute("aria-invalid", "true");
    }, WAIT);
  });

  it("rejects non-URL junk in Custom server URLs with a translated message while accepting Tailscale CGNAT URLs", async () => {
    const { fake } = renderApp("/apps/overview");
    fireEvent.click(
      await screen.findByRole("button", { name: "More options: Away from home" }, WAIT),
    );
    const input = await screen.findByLabelText("Custom server URLs", {}, WAIT);
    fireEvent.change(input, {
      target: { value: "[http://10.20.30.40:32450](http://10.20.30.40:32450/)" },
    });
    expect(
      (
        await screen.findAllByText(
          "Enter full http:// or https:// server URLs, separated by commas.",
          {},
          WAIT,
        )
      ).length,
    ).toBeGreaterThan(0);

    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    expect(calls(fake, "PUT", "/config/plex")).toHaveLength(0);

    fireEvent.click(screen.getAllByRole("button", { name: "Display language" })[0]!);
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /Deutsch/ }, WAIT));
    expect(
      (
        await screen.findAllByText(
          german("Enter full http:// or https:// server URLs, separated by commas."),
          {},
          WAIT,
        )
      ).length,
    ).toBeGreaterThan(0);

    fireEvent.change(await screen.findByLabelText(german("Custom server URLs"), {}, WAIT), {
      target: {
        value:
          "http://192.168.7.129:3400/, http://192.168.7.129:3400, http://192.168.7.129/, https://192.168.7.129:3400/, http://example.com:3400/, http://100.100.1.2:32400, https://plex.example.com:8443",
      },
    });
    expect(
      screen.queryByText(
        german("Enter full http:// or https:// server URLs, separated by commas."),
      ),
    ).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: new RegExp(german("Save changes")) }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/plex")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).toMatchObject({
      customUrls: [
        "http://192.168.7.129:3400/",
        "http://192.168.7.129:3400",
        "http://192.168.7.129/",
        "https://192.168.7.129:3400/",
        "http://example.com:3400/",
        "http://100.100.1.2:32400",
        "https://plex.example.com:8443",
      ],
    });
    // Only the away-from-home keys, so a Plex tab edit is never undone.
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).not.toHaveProperty("remoteAccess");
  });

  it("opens disabled Plex settings without changing the saved account", async () => {
    const { fake } = renderApp("/apps/plex", {}, (f) => {
      f.state.config.frontends = { plex: { enabled: false } };
    });
    const accountBefore = JSON.stringify(fake.state.config.plex);
    expect(await screen.findByRole("switch", { name: "Plex enabled" }, WAIT)).not.toBeChecked();
    expect(screen.getByText("Off")).toBeVisible();
    expect(screen.queryByRole("heading", { name: "Connection checks" })).toBeNull();
    expect(calls(fake, "PUT", "/config")).toHaveLength(0);
    expect(JSON.stringify(fake.state.config.plex)).toBe(accountBefore);
  });

  it("keeps an unsaved app setting while switching tabs", async () => {
    renderApp("/apps/jellyfin", {}, (f) => {
      f.state.config.frontends = { jellyfin: { enabled: true }, silo: { enabled: true } };
    });
    const quick = await screen.findByRole("switch", { name: "Quick Connect" }, WAIT);
    const before = (quick as HTMLInputElement).checked;
    fireEvent.click(quick);
    fireEvent.click(screen.getByRole("tab", { name: "Silo" }));
    fireEvent.click(await screen.findByRole("tab", { name: "Jellyfin" }, WAIT));
    expect(
      ((await screen.findByRole("switch", { name: "Quick Connect" }, WAIT)) as HTMLInputElement)
        .checked,
    ).toBe(!before);
    expect(screen.getByRole("spinbutton", { name: "Port" })).toHaveValue(8096);
    expect(screen.queryByRole("textbox", { name: "Server name" })).not.toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Unsaved changes" })).toBeVisible();
  });

  it("lets the owner opt in to the Jellyfin public viewer picker", async () => {
    const { fake } = renderApp("/apps/jellyfin", {}, (f) => {
      f.state.config.frontends = { jellyfin: { enabled: true } };
    });
    fireEvent.click(
      await screen.findByRole("button", { name: "More options: Find this server" }, WAIT),
    );
    const picker = await screen.findByLabelText(
      "Show local viewer names on the sign-in screen",
      {},
      WAIT,
    );
    expect(picker).not.toBeChecked();
    fireEvent.click(picker);
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(
      () => expect(calls(fake, "PUT", "/frontends/jellyfin/settings")).toHaveLength(1),
      WAIT,
    );
    expect(calls(fake, "PUT", "/frontends/jellyfin/settings")[0]!.body).toMatchObject({
      publicViewerPicker: true,
    });
  });

  it.each(["jellyfin", "emby"])("leaves %s Home row settings to Recommendations", async (app) => {
    renderApp(`/apps/${app}`, {}, (f) => {
      f.state.config.frontends = { [app]: { enabled: true } };
    });
    await screen.findByRole("button", { name: "More options: Find this server" }, WAIT);
    expect(screen.queryByRole("switch", { name: "Personalized rows" })).toBeNull();
    expect(screen.queryByRole("spinbutton", { name: "Home rows shown" })).toBeNull();
  });

  it("does not keep the old Connectivity URL", async () => {
    renderApp("/remote-access/secure");
    expect(await screen.findByRole("link", { name: "Home Screens" }, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Apps" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Connectivity" })).not.toBeInTheDocument();
  });

  it("puts every server page in the main sidebar, with no separate settings menu", async () => {
    renderApp("/server");
    await screen.findByRole("heading", { name: "General" }, WAIT);
    const sidebar = (name: string) => screen.queryAllByRole("link", { name });
    for (const name of ["General", "Apps", "Integrations", "Notifications", "Maintenance"])
      expect(sidebar(name).length).toBeGreaterThan(0);
    for (const name of ["Backups", "Updates", "Troubleshooting", "Logs"])
      expect(sidebar(name)).toHaveLength(0);
    expect(sidebar("Settings")).toHaveLength(0);
    // Config keys owned by other pages never show up as extra sections here.
    for (const name of ["Usenet", "Indexers", "Cache", "Resolver", "Quality", "Catalog", "Markers"])
      expect(screen.queryByRole("heading", { name })).toBeNull();
  });

  it("persists off and keeps an unsaved Simkl client id", async () => {
    const { fake } = renderApp("/services/simkl", {}, (f) => {
      f.state.config.simkl = { enabled: true, clientId: "app-id", clientSecret: "" };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "draft-client" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    const simklSwitch = () => screen.getByRole("switch", { name: "Simkl enabled" });
    fireEvent.click(await screen.findByRole("switch", { name: "Simkl enabled" }, WAIT));
    await waitFor(() => expect(calls(fake, "PUT", "/config/simkl")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/simkl")[0]!.body).toEqual({ enabled: false });
    await waitFor(() => expect(simklSwitch()).not.toBeChecked(), WAIT);
    await waitFor(() => expect(simklSwitch()).toBeEnabled(), WAIT);
    expect(screen.queryByRole("tab", { name: "Simkl" })).toBeNull();
    fireEvent.click(simklSwitch());
    await waitFor(() => expect(calls(fake, "PUT", "/config/simkl")).toHaveLength(2), WAIT);
    expect(calls(fake, "PUT", "/config/simkl")[1]!.body).toEqual({ enabled: true });
    await waitFor(() => expect(simklSwitch()).toBeChecked(), WAIT);
    fireEvent.click(await screen.findByRole("tab", { name: "Simkl" }, WAIT));
    expect(await screen.findByLabelText("Client ID")).toHaveValue("draft-client");
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/config/simkl")[2]?.body).toMatchObject({
        enabled: true,
        clientId: "draft-client",
      }),
    );
  });

  it("reflects Simkl enabled after setup and keeps the ratings key on its own tab", async () => {
    const { fake } = renderApp("/services");
    fireEvent.click(await screen.findByRole("switch", { name: "Simkl enabled" }, WAIT));
    const simkl = await screen.findByRole("dialog", { name: "Set up Simkl" }, WAIT);
    fireEvent.change(within(simkl).getByLabelText("Client ID"), {
      target: { value: "app-id" },
    });
    fireEvent.click(within(simkl).getByRole("button", { name: "Save and enable" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/simkl")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/simkl")[0]!.body).toMatchObject({
      enabled: true,
      clientId: "app-id",
    });
    expect(screen.getByRole("switch", { name: "Simkl enabled" })).toBeChecked();
    expect(await screen.findByRole("tab", { name: "Simkl" }, WAIT)).toBeInTheDocument();

    expect(screen.getByRole("switch", { name: "OMDb and MDBList enabled" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up OMDb and MDBList" }));
    const ratingsSetup = await screen.findByRole("dialog", { name: "Set up OMDb and MDBList" });
    fireEvent.change(within(ratingsSetup).getByLabelText("API key"), {
      target: { value: "first-key" },
    });
    fireEvent.click(within(ratingsSetup).getByRole("button", { name: "Save and enable" }));
    // The setup drawer renders the same settings; let it close first.
    await waitFor(
      () => expect(screen.queryByRole("dialog", { name: "Set up OMDb and MDBList" })).toBeNull(),
      WAIT,
    );
    fireEvent.click(await screen.findByRole("link", { name: "Manage OMDb and MDBList" }));
    fireEvent.change(await screen.findByLabelText("API key", {}, WAIT), {
      target: { value: "omdb-key" },
    });
    expect(screen.queryByRole("switch", { name: "External ratings" })).toBeNull();
    expect(screen.queryByLabelText("Plex rating")).toBeNull();
    expect(screen.queryByRole("link", { name: /Metadata › Ratings/ })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(
      () => expect(calls(fake, "PUT", "/discovery/ratings/settings")).toHaveLength(2),
      WAIT,
    );
    expect(calls(fake, "PUT", "/discovery/ratings/settings")[1]!.body).toMatchObject({
      apiKey: "omdb-key",
    });
    expect(screen.getByText("Connected")).toBeInTheDocument();
  });

  it("shows ratings status on its card and keeps score choices off Integrations", async () => {
    const ratings = {
      enabled: true,
      provider: "omdb",
      apiKey: "secret",
      critic: "tomatoes",
      audience: "imdb",
      cacheHours: 168,
    };
    const { fake } = renderAppWith("/services/ratings", (_method, path) =>
      path === "/discovery/ratings/settings" ? ratings : undefined,
    );
    expect(await screen.findByRole("button", { name: "Provider" }, WAIT)).toHaveTextContent("OMDb");
    expect(screen.getByLabelText("API key")).toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "External ratings" })).toBeNull();
    expect(screen.queryByLabelText("Keep scores for")).toBeNull();
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    const card = await screen.findByRole("listitem", { name: "OMDb and MDBList" }, WAIT);
    expect(within(card).getByText("Configured")).toBeInTheDocument();
    expect(within(card).getByRole("switch")).toBeInTheDocument();
    expect(calls(fake, "PUT", "/discovery/ratings/settings")).toHaveLength(0);
  });

  it("translates integration tabs when the locale changes and keeps the draft", async () => {
    renderApp("/services/trakt", {}, (f) => {
      f.state.config.trakt = { enabled: true, clientId: "old", clientSecret: "" };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "keep-me" },
    });
    fireEvent.click(screen.getAllByRole("button", { name: "Display language" })[0]!);
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /Deutsch/ }));
    expect(await screen.findByLabelText(german("Client ID"), {}, WAIT)).toHaveValue("keep-me");
    expect(
      await screen.findByRole("tab", { name: german("Language model") }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: german("Overview") })).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Language model" })).toBeNull();
  });

  it("adopts a redacted save response and still keeps an unrelated draft", async () => {
    let release: (body: unknown) => void = () => {};
    const { fake } = renderApp("/services/trakt", {}, (f) => {
      f.state.config.openSubtitles = {
        enabled: true,
        apiKey: "••••",
        username: "sam",
        password: "••••",
      };
      f.state.config.trakt = { enabled: true, clientId: "old", clientSecret: "••••" };
      const orig = f.fetch;
      f.fetch = async (input, init) => {
        const url = new URL(String(input), "http://localhost");
        const path = url.pathname.replace(/^\/ether\/api/, "");
        const method = (init?.method ?? "GET").toUpperCase();
        if (method === "PUT" && path === "/config/opensubtitles") {
          const sent = JSON.parse(String(init?.body)) as Record<string, unknown>;
          f.state.calls.push({ method, path, body: sent });
          const value = await new Promise<unknown>((resolve) => {
            release = resolve;
          });
          return new Response(JSON.stringify(value), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        return orig(input, init);
      };
    });
    fireEvent.click(await screen.findByRole("tab", { name: "OpenSubtitles" }, WAIT));
    fireEvent.change(await screen.findByLabelText("Password", {}, WAIT), {
      target: { value: "new-secret" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/opensubtitles")).toHaveLength(1), WAIT);
    fireEvent.click(screen.getByRole("tab", { name: "Trakt" }));
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "dirty-trakt" },
    });
    await act(async () => {
      release({
        section: "openSubtitles",
        value: {
          enabled: true,
          apiKey: "••••",
          username: "sam",
          password: "••••",
        },
      });
    });
    expect(calls(fake, "PUT", "/config/opensubtitles")[0]!.body).toMatchObject({
      password: "new-secret",
    });
    expect(calls(fake, "PUT", "/config/trakt")).toHaveLength(0);
    fireEvent.click(screen.getByRole("tab", { name: "OpenSubtitles" }));
    const password = await screen.findByLabelText("Password", {}, WAIT);
    expect(password).toHaveValue("");
    expect(password).toHaveAttribute("placeholder", "••••••••");
    fireEvent.click(screen.getByRole("tab", { name: "Trakt" }));
    expect(await screen.findByLabelText("Client ID", {}, WAIT)).toHaveValue("dirty-trakt");
    expect(screen.getByRole("region", { name: "Unsaved changes" })).toBeInTheDocument();
  });

  it("does not let a slow save undo a later card toggle", async () => {
    const releases: Array<(body: unknown) => void> = [];
    const seen: unknown[] = [];
    renderApp("/services/trakt", {}, (f) => {
      f.state.config.trakt = { enabled: true, clientId: "cid", clientSecret: "••••" };
      const orig = f.fetch;
      f.fetch = async (input, init) => {
        const url = new URL(String(input), "http://localhost");
        const path = url.pathname.replace(/^\/ether\/api/, "");
        const method = (init?.method ?? "GET").toUpperCase();
        if (method === "PUT" && path === "/config/trakt") {
          const body = JSON.parse(String(init?.body));
          seen.push(body);
          f.state.calls.push({ method, path, body });
          const value = await new Promise<unknown>((resolve) => {
            releases.push(resolve);
          });
          return new Response(JSON.stringify(value), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        return orig(input, init);
      };
    });
    fireEvent.change(await screen.findByLabelText("Client ID", {}, WAIT), {
      target: { value: "new-id" },
    });
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    await screen.findByRole("switch", { name: "Trakt enabled" }, WAIT);
    await act(async () => {
      screen.getByRole("button", { name: /Save changes/ }).click();
      screen.getByRole("switch", { name: "Trakt enabled" }).click();
    });
    await waitFor(() => expect(seen).toHaveLength(1), WAIT);
    expect(seen[0]).toMatchObject({ enabled: true, clientId: "new-id", clientSecret: "••••" });
    await act(async () => {
      releases[0]!({
        section: "trakt",
        value: { enabled: true, clientId: "new-id", clientSecret: "••••" },
      });
    });
    await waitFor(() => expect(seen).toHaveLength(2), WAIT);
    expect(seen[1]).toEqual({ enabled: false });
    await act(async () => {
      releases[1]!({
        section: "trakt",
        value: { enabled: false, clientId: "new-id", clientSecret: "••••" },
      });
    });
    await waitFor(
      () => expect(screen.getByRole("switch", { name: "Trakt enabled" })).not.toBeChecked(),
      WAIT,
    );
    expect(seen).toHaveLength(2);
  });

  it("runs the setup wizard from General with normal navigation and an Exit setup control", async () => {
    const { fake } = renderApp("/server");
    fireEvent.click(await screen.findByRole("button", { name: "Run setup wizard" }, WAIT));
    expect(await screen.findByRole("heading", { name: "Set up Ether" }, WAIT)).toBeInTheDocument();
    expect(calls(fake, "POST", "/setup/reopen")).toHaveLength(1);
    expect(calls(fake, "POST", "/setup/complete")).toHaveLength(0);
    expect(fake.state.config.setupComplete).toBe(true);
    expect(fake.state.config.server.friendlyName).toBe("Living Room Ether");
    expect(calls(fake, "PUT", "/config")).toHaveLength(0);
    expect(screen.getAllByRole("link", { name: "Overview" }).length).toBeGreaterThan(0);
    fireEvent.click(screen.getByRole("button", { name: "Exit setup" }));
    expect(await screen.findByLabelText("Server name", {}, WAIT)).toBeInTheDocument();
  });

  it("links unfinished setup to the wizard without calling reopen", async () => {
    const { fake } = renderApp("/server", { bootstrap: { setupComplete: false } });
    const link = await screen.findByRole("link", { name: "Run setup wizard" }, WAIT);
    expect(link).toHaveAttribute("href", "/setup");
    expect(screen.queryByRole("button", { name: "Run setup wizard" })).toBeNull();
    fireEvent.click(link);
    expect(await screen.findByRole("heading", { name: "Set up Ether" }, WAIT)).toBeInTheDocument();
    expect(calls(fake, "POST", "/setup/reopen")).toHaveLength(0);
    expect(fake.state.config.setupComplete).toBe(true);
  });

  it("keeps local file playback and crash watching in Problems › Server checks", async () => {
    renderApp("/problems?checks=1");
    expect(await screen.findByRole("heading", { name: "Crash watcher" }, WAIT)).toBeVisible();
    expect(
      await screen.findByRole("heading", { name: "Test playback with a local file" }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Test files")).toBeInTheDocument();
  });

  it("configures the dedicated owner console port via the drawer on Server › General", async () => {
    const { fake } = renderApp("/server");
    const setBtn = await screen.findByRole("button", { name: "Set port" }, WAIT);
    await waitFor(() => expect(setBtn).toBeEnabled(), WAIT);
    fireEvent.click(setBtn);

    const dialog = await screen.findByRole("dialog", { name: "Owner console port" }, WAIT);
    fireEvent.click(within(dialog).getByRole("switch", { name: "Dedicated console port" }));
    const portInput = within(dialog).getByLabelText("Port");
    expect(portInput).toHaveValue(8099);

    // Reject matching Ether's main port.
    fireEvent.change(portInput, { target: { value: String(fake.state.config.server.port) } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent(
      String(fake.state.config.server.port),
    );

    // Save dedicated port 8099 with /ether turned off on the main port.
    fireEvent.change(portInput, { target: { value: "8099" } });
    fireEvent.click(
      within(dialog).getByRole("switch", { name: "Serve /ether on Ether's main port" }),
    );
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const puts = calls(fake, "PUT", "/config/server");
      expect(puts).toHaveLength(1);
      expect(puts[0]!.body).toEqual({
        consolePort: 8099,
        disableConsoleOnMainPort: true,
      });
    }, WAIT);

    expect(
      await screen.findByText(
        "Listening on dedicated port 8099. /ether is turned off on Ether's main port.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
  });

  it("surfaces a bind-failure fallback warning when the dedicated console port could not bind", async () => {
    renderApp("/server", {}, (fake) => {
      fake.state.config.server.consolePort = 8099;
      fake.state.config.server.disableConsoleOnMainPort = true;
      const orig = fake.fetch;
      fake.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === "string" ? input : input.toString();
        if (url.endsWith("/server/console-listener")) {
          return new Response(
            JSON.stringify({
              configuredPort: 8099,
              activePort: 0,
              mainPort: 32400,
              onMainPort: true,
              fallback: true,
              error: "address already in use",
            }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        return orig(input, init);
      };
    });

    expect(
      await screen.findByText(
        /Port 8099 couldn't bind, so Ether kept the console on port 32400 to prevent lockout/,
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
  });
});

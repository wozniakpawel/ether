import { fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderApp } from "./harness";

/** Follow the header pill to Problems, then open the full health detail from its status line. */
async function openHealthDetail(status: string): Promise<HTMLElement> {
  fireEvent.click(await screen.findByRole("link", { name: `Server health: ${status}` }));
  // A label that counts health items opens them at once.
  if (!/^\d/.test(status))
    fireEvent.click(await screen.findByRole("button", { name: `Server health: ${status}` }));
  return screen.findByRole("dialog");
}

describe("health reporting", () => {
  it.each(["/", "/problems"])(
    "keeps hosted policy notices out of attention at %s",
    async (path) => {
      const notice =
        "Video encoding is disabled by operator policy. Hardware acceleration probing was skipped.";
      renderApp(path, { hostedHealth: true, hwaccel: { notice, noticeInformational: true } });
      if (path === "/") {
        await screen.findByRole("link", { name: "Server health: All healthy" });
        const health = (await screen.findByText("Health")).closest("section")!;
        expect(within(health).getByText("All healthy")).toBeInTheDocument();
        expect(within(health).getByText("Not needed")).toBeInTheDocument();
      }
      const detail = await openHealthDetail("All healthy");
      expect(within(detail).queryByRole("region", { name: "Needs attention" })).toBeNull();
      expect(within(detail).getByText(notice)).toBeInTheDocument();
      expect(within(detail).getByText("Off")).toBeInTheDocument();
      expect(within(detail).getAllByText("Not needed").length).toBeGreaterThan(0);
      expect(screen.queryByText("Certificate reissue pending")).toBeNull();
    },
  );

  it("shows a verified plex.direct certificate as valid", async () => {
    renderApp("/");
    const trigger = await screen.findByRole("link", {
      name: "Server health: All healthy",
    });
    const health = (await screen.findByText("Health")).closest("section")!;
    expect(within(health).getByText("Valid")).toBeInTheDocument();
    expect(within(health).getByText("plex.direct")).toBeInTheDocument();
    expect(within(health).getByText("All healthy")).toBeInTheDocument();
    expect(within(health).queryByText("Operational")).toBeNull();
    expect(screen.queryByText("Status incomplete")).toBeNull();
    // The header pill and the Overview pill give the same verdict.
    expect(trigger).toHaveTextContent("All healthy");
    const detail = await openHealthDetail("All healthy");
    expect(within(detail).getByText("Server health")).toBeInTheDocument();
    const certificate = within(detail).getByText("plex.direct").closest("a")!;
    expect(within(certificate).getByText("Valid")).toBeInTheDocument();
    expect(within(certificate).getByText("Trusted by Plex apps")).toBeInTheDocument();
    expect(within(certificate).queryByText("Healthy")).toBeNull();
    expect(within(certificate).getByText(/^Expires /)).toBeInTheDocument();
    expect(
      within(certificate).queryByText(
        "Expiry alone does not verify certificate trust or device association.",
      ),
    ).toBeNull();
    expect(screen.queryByRole("link", { name: "Server health: Checking…" })).toBeNull();
  });

  it("reports an open problem on Overview even when the live checks are healthy", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) =>
        String(input).endsWith("/problems/summary")
          ? Response.json({ open: 1, critical: 1 })
          : original(input, init);
    });
    expect(
      await screen.findByRole("link", { name: "Server health: 1 problem" }),
    ).toBeInTheDocument();
    const health = (await screen.findByText("Health")).closest("section")!;
    fireEvent.click(within(health).getByRole("button", { name: "1 problem" }));
    const detail = await screen.findByRole("dialog", { name: "Server health" });
    expect(within(detail).getByRole("link", { name: "Problems" })).toHaveAttribute(
      "href",
      "/problems",
    );
  });

  it("shows Checking only until the initial dashboard response arrives", async () => {
    let release!: () => void;
    const pending = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        if (String(input).endsWith("/dashboard")) await pending;
        return original(input, init);
      };
    });
    try {
      expect(
        await screen.findByRole("link", { name: "Server health: Checking…" }),
      ).toBeInTheDocument();
    } finally {
      release();
    }
    expect(
      await screen.findByRole("link", { name: "Server health: All healthy" }),
    ).toBeInTheDocument();
  });

  it("reports a failed dashboard request instead of continuing to check", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) =>
        String(input).endsWith("/dashboard")
          ? new Response(JSON.stringify({ error: { message: "offline" } }), { status: 503 })
          : original(input, init);
    });
    expect(await screen.findByRole("link", { name: "Server health: Problem" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Server health: Checking…" })).toBeNull();
  });

  it("still reports expired certificates as a problem", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections.remote.cert.notAfter = "2020-01-01T00:00:00Z";
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    expect(
      await screen.findByRole("link", { name: "Server health: 1 to fix" }),
    ).toBeInTheDocument();
    expect(screen.getByText("Certificate expired")).toBeInTheDocument();
  });

  it("shows a published custom route without claiming it is reachable", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        const uri = "https://plex.example.com:443";
        body.sections.remote.remoteAccess = false;
        body.sections.remote.publishedUris = [uri];
        body.sections.remote.connections = [{ uri, custom: true, protocol: "https" }];
        delete body.sections.remote.plexReachable;
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const detail = await openHealthDetail("All healthy");
    expect(within(detail).getByText("Custom connection published")).toBeInTheDocument();
    expect(within(detail).getByText("Valid")).toBeInTheDocument();
    expect(screen.queryByText("Local network only")).toBeNull();
    expect(screen.queryByText("Reachable outside your network")).toBeNull();
  });

  it("keeps intentional LAN-only from reading as incomplete", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections.remote.remoteAccess = false;
        body.sections.remote.publishedUris = ["http://192.168.1.20:32400"];
        body.sections.remote.connections = [
          { uri: "http://192.168.1.20:32400", local: true, protocol: "http" },
        ];
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const detail = await openHealthDetail("All healthy");
    expect(within(detail).getByText("Local network only")).toBeInTheDocument();
    expect(screen.queryByText("Status incomplete")).toBeNull();
  });

  it("stays incomplete when required status is unreported", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections = {};
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    expect(
      await screen.findByRole("link", { name: "Server health: Status incomplete" }),
    ).toBeInTheDocument();
    expect(screen.getAllByText("Not reported").length).toBeGreaterThan(0);
  });

  it("still reports a rejected sign-in as a problem", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections.remote.tokenRejected = true;
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    expect(
      await screen.findByRole("link", { name: "Server health: 1 to fix" }),
    ).toBeInTheDocument();
    expect(screen.getByText("plex.tv rejects this server's sign-in")).toBeInTheDocument();
  });

  it("does not treat a published https name as a custom route without Connection.Custom", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections.remote.remoteAccess = false;
        body.sections.remote.publishedUris = ["https://plex.example.com"];
        body.sections.remote.connections = [
          { uri: "https://plex.example.com", custom: false, protocol: "https" },
        ];
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const detail = await openHealthDetail("All healthy");
    expect(within(detail).getByText("Local network only")).toBeInTheDocument();
    expect(screen.queryByText("Custom connection published")).toBeNull();
  });

  it("keeps incomplete certificate dates in the overall status", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        delete body.sections.remote.cert.notBefore;
        delete body.sections.remote.cert.notAfter;
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    expect(
      await screen.findByRole("link", { name: "Server health: Status incomplete" }),
    ).toBeInTheDocument();
    expect(screen.getByText("Certificate dates are incomplete")).toBeInTheDocument();
    expect(screen.queryByText("Not verified")).toBeNull();
    expect(screen.queryByText("Operational")).toBeNull();
  });

  it("warns when the certificate is not valid yet", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.sections.remote.cert.notBefore = "2999-01-01T00:00:00Z";
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    expect(
      await screen.findByRole("link", { name: "Server health: 1 to fix" }),
    ).toBeInTheDocument();
    expect(screen.getByText("Certificate is not valid yet")).toBeInTheDocument();
    expect(screen.queryByText("Not verified")).toBeNull();
  });

  it("treats a new server's missing sources and catalogue as setup, not a failure", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return response;
        const body = await response.json();
        body.plexEnabled = false;
        body.sections.providers = [];
        body.sections.debrid = { enabled: false };
        body.sections.indexers = [{ indexer: "Torrentio", enabled: true, hitsLimit: 0 }];
        body.sections.catalog = { movies: 0, shows: 0 };
        body.sections.cache = { used: 0, budget: 32 * 1024 ** 3 };
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const detail = await openHealthDetail("2 things to set up");
    const setUp = within(detail).getByRole("region", { name: "To set up" });
    expect(within(setUp).getAllByRole("link")).toHaveLength(2);
    expect(screen.queryByRole("link", { name: "Server health: Problem" })).toBeNull();
    // An item closes the detail and leads to its own page.
    fireEvent.click(within(setUp).getByRole("link", { name: /Catalog/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "Libraries" })).toBeInTheDocument();
  });
});

import { fireEvent, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { databaseApi } from "../../lib/database";
import { calls, renderApp } from "../../test/harness";

it("disables the database maintenance task alongside Check again during an upgrade", async () => {
  renderApp("/maintenance/database", { upgradingDatabase: true, upgradeProgress: true });
  expect(
    await screen.findByText("About 45% complete · About 23 min left for this step"),
  ).toBeVisible();
  expect(await screen.findByRole("button", { name: "Check again" })).toBeDisabled();
  expect(await screen.findByRole("button", { name: "Run now" })).toBeDisabled();
});

it("offers database maintenance when there is no upgrade", async () => {
  renderApp("/maintenance/database");
  expect(await screen.findByRole("button", { name: "Run now" })).toBeEnabled();
});

it("shows queued database maintenance as waiting", async () => {
  let queued = false;
  const { fake } = renderApp("/maintenance/database", {}, (server) => {
    const original = server.fetch;
    server.fetch = async (input, init) => {
      if (String(input).endsWith("/maintenance/database") && init?.method === "POST") {
        queued = true;
      }
      if (String(input).endsWith("/maintenance")) {
        return Response.json({ canRun: true, tasks: [{ id: "database", running: false, queued }] });
      }
      return original(input, init);
    };
  });
  fireEvent.click(await screen.findByRole("button", { name: "Run now" }));
  expect(await screen.findByText("Waiting")).toBeVisible();
  expect(screen.getByRole("button", { name: "Run now" })).toBeDisabled();
  expect(calls(fake, "POST", "/maintenance/database")).toHaveLength(1);
});

it("refreshes the measured file size while upgrade work still defers the check", async () => {
  const load = databaseApi.status;
  const status = vi.spyOn(databaseApi, "status");
  status.mockImplementationOnce(async (signal) => ({
    ...(await load(signal)),
    sizeBytes: 12 * 2 ** 30,
  }));
  status.mockImplementation(async (signal) => ({
    ...(await load(signal)),
    sizeBytes: 9 * 2 ** 30,
  }));
  try {
    renderApp("/maintenance/database", { upgradingDatabase: true, upgradeProgress: true });
    expect(await screen.findByText("12.0 GiB")).toBeVisible();
    expect(await screen.findByText("9.0 GiB", {}, { timeout: 5000 })).toBeVisible();
    expect(screen.getByRole("button", { name: "Check again" })).toBeDisabled();
  } finally {
    status.mockRestore();
  }
});

it("offers the move to PostgreSQL once an update has finished", async () => {
  renderApp("/maintenance/database", { upgradingDatabase: true, upgradeProgress: true });
  expect(await screen.findByRole("button", { name: "Move after the update" })).toBeDisabled();
  expect(screen.queryByRole("button", { name: "Move to PostgreSQL" })).toBeNull();
});

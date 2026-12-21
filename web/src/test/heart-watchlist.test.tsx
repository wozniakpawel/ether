import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { HeartWatchlist } from "../pages/me/HeartWatchlist";

const WAIT = { timeout: 4000 };

it("turns the heart-is-watchlist choice on, off by default", async () => {
  const save = vi.fn(async () => ({}));
  render(<HeartWatchlist load={async () => ({ enabled: false })} save={save} />);
  const toggle = await screen.findByRole("switch", { name: "My heart is my watchlist" });
  await waitFor(() => expect(toggle).not.toBeDisabled());
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(save).toHaveBeenCalledWith(true);
});

it("lets an owner set a viewer's heart on the Watchlist tab", async () => {
  const { renderApp } = await import("./harness");
  const { fake } = renderApp("/viewers/2/lists");
  const toggle = await screen.findByRole("switch", { name: "My heart is my watchlist" }, WAIT);
  await waitFor(() => expect(toggle).not.toBeDisabled());
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(
    fake.state.calls.some(
      (call) =>
        call.method === "POST" &&
        call.path === "/viewers/2/heart-watchlist" &&
        (call.body as { enabled: boolean }).enabled === true,
    ),
  ).toBe(true);
  expect(screen.queryByText("Trakt watchlist sync")).toBeNull();
  expect(screen.queryByText("Your Trakt watchlist is full. Changes are kept in Ether.")).toBeNull();
});

it("says plainly on the Watchlist tab when the viewer's Trakt watchlist is full", async () => {
  const { renderApp } = await import("./harness");
  renderApp("/viewers/2/lists", {}, (fake) => fake.state.traktWatchlistFull.add(2));
  expect(
    await screen.findByText("Your Trakt watchlist is full. Changes are kept in Ether.", {}, WAIT),
  ).toBeInTheDocument();
});

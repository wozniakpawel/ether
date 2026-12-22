import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { MetadataLanguage } from "../pages/viewers/MetadataLanguage";

const name = "Titles and descriptions in";

it("names the server's language while nothing is chosen, and saves a choice", async () => {
  const save = vi.fn(async (language: string) => ({ language, serverLanguage: "en-US" }));
  const load = async () => ({ language: "", serverLanguage: "en-US" });
  render(<MetadataLanguage load={load} save={save} />);
  const picker = await screen.findByRole("button", { name });
  await waitFor(() => expect(picker).toHaveTextContent("Server default: English (United States)"));
  fireEvent.click(picker);
  fireEvent.click(await screen.findByRole("option", { name: /^Polish/ }));
  await waitFor(() => expect(save).toHaveBeenCalledWith("pl-PL"));
  await waitFor(() => expect(picker).toHaveTextContent("Polish"));
});

it("returns to the server's language with an empty choice", async () => {
  const save = vi.fn(async (language: string) => ({ language, serverLanguage: "en-US" }));
  const load = async () => ({ language: "pl-PL", serverLanguage: "en-US" });
  render(<MetadataLanguage load={load} save={save} />);
  const picker = await screen.findByRole("button", { name });
  await waitFor(() => expect(picker).toHaveTextContent("Polish"));
  fireEvent.click(picker);
  fireEvent.click(await screen.findByRole("option", { name: /^Server default/ }));
  await waitFor(() => expect(save).toHaveBeenCalledWith(""));
});

it("keeps the old choice and says so when saving fails", async () => {
  const load = async () => ({ language: "", serverLanguage: "en-US" });
  const save = async () => {
    throw new Error("503");
  };
  render(<MetadataLanguage load={load} save={save} />);
  const picker = await screen.findByRole("button", { name });
  await waitFor(() => expect(picker).toBeEnabled());
  fireEvent.click(picker);
  fireEvent.click(await screen.findByRole("option", { name: /^Polish/ }));
  expect(await screen.findByRole("alert")).toBeVisible();
  expect(picker).toHaveTextContent("Server default");
});

it("lets the owner set a viewer's language", async () => {
  const { renderApp } = await import("./harness");
  const { fake } = renderApp("/viewers/2/playback");
  const picker = await screen.findByRole("button", { name });
  await waitFor(() => expect(picker).toBeEnabled());
  fireEvent.click(picker);
  fireEvent.click(await screen.findByRole("option", { name: /^Polish/ }));
  await waitFor(() =>
    expect(
      fake.state.calls.some(
        (call) =>
          call.method === "PUT" &&
          call.path === "/viewers/2/metadata-language" &&
          (call.body as { language: string }).language === "pl-PL",
      ),
    ).toBe(true),
  );
});

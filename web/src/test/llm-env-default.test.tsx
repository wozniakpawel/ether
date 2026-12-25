import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { renderApp } from "./harness";

afterEach(cleanup);

it("shows unused health alongside the built-in provider on both integration views", async () => {
  renderApp("/services/overview", { envBuiltInAI: true });

  const toggle = await screen.findByRole("switch", { name: "Language model enabled" });
  expect(toggle).toBeChecked();
  expect(await screen.findByText("No calls yet")).toBeVisible();
  expect(screen.getByText("Built in")).toBeVisible();

  cleanup();
  renderApp("/services/llm", { envBuiltInAI: true });

  expect(
    await screen.findByText(
      "Using the built-in language model. Choose a provider to use your own.",
    ),
  ).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Provider" })).toHaveTextContent("Built in");
  expect(await screen.findAllByText("No calls yet")).toHaveLength(2);
  expect(screen.getByRole("switch", { name: "Language model account enabled" })).toBeChecked();
  expect(screen.queryByLabelText("Endpoint URL")).toBeNull();
  expect(screen.queryByLabelText("API key")).toBeNull();
  expect(screen.queryByRole("button", { name: "Model" })).toBeNull();
  expect(screen.queryByText(/Configure a language model/i)).toBeNull();
});

it("clears Built in when the owner switches the language model off", async () => {
  const { fake } = renderApp("/services/llm", { envBuiltInAI: true });

  const toggle = await screen.findByRole("switch", { name: "Language model account enabled" });
  expect(toggle).toBeChecked();
  expect(
    await screen.findByText(
      "Using the built-in language model. Choose a provider to use your own.",
    ),
  ).toBeInTheDocument();

  fireEvent.click(toggle);

  await waitFor(() => expect(fake.state.config.llm.enabled).toBe(false));
  expect(fake.state.config.llm.builtIn).toBeUndefined();
  await waitFor(() =>
    expect(
      screen.queryByText("Using the built-in language model. Choose a provider to use your own."),
    ).toBeNull(),
  );
  expect(screen.queryByText("Built in")).toBeNull();
});

it("switches from Built in to an owner-chosen provider and saves it", async () => {
  const { fake } = renderApp("/services/llm", { envBuiltInAI: true });

  const providerTrigger = await screen.findByRole("button", { name: "Provider" });
  expect(providerTrigger).toHaveTextContent("Built in");
  fireEvent.click(providerTrigger);
  fireEvent.click(await screen.findByRole("option", { name: /Anthropic — Claude/ }));

  const keyInput = await screen.findByLabelText("API key");
  fireEvent.change(keyInput, { target: { value: "sk-ant-owner" } });
  fireEvent.click(await screen.findByRole("button", { name: "Model" }));
  fireEvent.click(await screen.findByRole("option", { name: /claude-opus-5-5/ }));

  fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));

  await waitFor(() => expect(fake.state.config.llm.provider).toBe("anthropic"));
  expect(fake.state.config.llm.model).toBe("claude-opus-5-5");
  expect(fake.state.config.llm.builtIn).toBeUndefined();
  await waitFor(() => expect(screen.queryByText("Built in")).toBeNull());
});

it("limits the tokens of one answer, for the built-in model too", async () => {
  const { fake } = renderApp("/services/llm", { envBuiltInAI: true });

  fireEvent.click(await screen.findByRole("button", { name: "More options: Language model" }));
  const field = await screen.findByLabelText("Token limit per answer");
  expect(field).toHaveValue(null);
  expect(field).toHaveAttribute("placeholder", "No limit");
  fireEvent.change(field, { target: { value: "8000" } });
  fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
  await waitFor(() => expect(fake.state.config.llm.answerTokens).toBe(8000));
  expect(fake.state.config.llm.builtIn).toBe(true);

  fireEvent.change(field, { target: { value: "" } });
  fireEvent.click(await screen.findByRole("button", { name: /Save changes/ }));
  await waitFor(() => expect(fake.state.config.llm.answerTokens).toBe(0));
});

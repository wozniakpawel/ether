import { useAppOptional } from "../../app-context";
import { Input, SearchSelect, SettingsSection } from "@braedonsaunders/appkit-ui";
import { MoreOptions } from "../../components/ConfigSection";
import type { ReactNode } from "react";
import { ErrorPanel } from "../../components/feedback";
import { SchemaField } from "./SchemaForm";
import { t } from "../../i18n";
import {
  findProvider,
  ModelPicker,
  providerOptions,
  useLLMProviders,
  withProvider,
} from "../../components/llm";
import { SettingsRow } from "../../components/SettingsRow";
import type { EtherConfig } from "../../lib/types";

type LLMConfig = EtherConfig["llm"];

function FieldError({ error }: { error?: string }) {
  return error ? (
    <span className="mt-1 block text-xs text-danger" role="alert">
      {error}
    </span>
  ) : null;
}

/**
 * Settings › Integrations › Language model: pick a provider, give it
 * a key (or a local endpoint), then choose from the models it offers.
 */
export function LanguageModelSettings({
  value,
  saved,
  onChange,
  errors,
  footer,
}: {
  value: LLMConfig;
  saved: LLMConfig | undefined;
  onChange: (next: LLMConfig) => void;
  /** Field errors keyed by dotted path ("llm.model"). */
  errors: Record<string, string>;
  footer?: ReactNode;
}) {
  const keyLocked = Boolean(useAppOptional()?.boot.environmentLocks?.["llm.apiKey"]);
  const { providers, error } = useLLMProviders();
  if (error) return <ErrorPanel error={error} />;
  const usingBuiltIn = Boolean(
    value.builtIn && !value.provider && !value.baseUrl && !value.apiKey && !value.model,
  );
  const provider = usingBuiltIn ? undefined : findProvider(providers, value.provider);
  const set = (patch: Partial<LLMConfig>) => onChange({ ...value, ...patch });
  return (
    <>
      <div id="language-model">
        <SettingsSection title={undefined} footer={footer}>
          <SettingsRow
            setting="llm-provider"
            title={t("Provider")}
            description={
              <>
                {usingBuiltIn ? (
                  <span>
                    {t("Using the built-in language model. Choose a provider to use your own.")}
                  </span>
                ) : null}
                <FieldError error={errors["llm.provider"]} />
              </>
            }
            control={
              <div className="sm:w-72">
                <SearchSelect
                  value={value.provider}
                  onChange={(id) => {
                    const next = withProvider(value, saved, id);
                    if (keyLocked) next.apiKey = value.apiKey;
                    delete next.builtIn;
                    onChange(next);
                  }}
                  options={providerOptions(providers)}
                  ariaLabel={t("Provider")}
                  placeholder={
                    usingBuiltIn
                      ? t("Built in")
                      : providers
                        ? t("Choose a provider")
                        : t("Loading…")
                  }
                  searchable
                  searchPlaceholder={t("Search…")}
                  noMatchesLabel={t("No matches")}
                  selectLabel={t("Select")}
                  closeLabel={t("Close")}
                />
              </div>
            }
          />
          {provider || keyLocked ? (
            <SchemaField
              def={{
                key: "apiKey",
                label: t("API key"),
                kind: "secret",
                help:
                  provider && !provider.needsKey
                    ? t("Not needed for most local servers.")
                    : undefined,
                placeholder: provider?.keyHint,
              }}
              value={value.apiKey}
              path="llm.apiKey"
              error={errors["llm.apiKey"]}
              onChange={(key) => set({ apiKey: String(key) })}
            />
          ) : null}
          {provider ? (
            <>
              {provider.local ? (
                <SettingsRow
                  setting="llm-endpoint-url"
                  stacked
                  title={<label htmlFor="llm-base-url">{t("Endpoint URL")}</label>}
                  description={
                    <>
                      {provider.requiresBaseUrl
                        ? provider.modelHint
                        : t("Leave empty to use {url}.", { url: provider.baseUrl })}
                      <FieldError error={errors["llm.baseUrl"]} />
                    </>
                  }
                >
                  <Input
                    id="llm-base-url"
                    aria-label={t("Endpoint URL")}
                    aria-invalid={errors["llm.baseUrl"] ? true : undefined}
                    value={value.baseUrl}
                    placeholder={provider.baseUrl || "https://example.com/v1"}
                    onChange={(e) => set({ baseUrl: e.currentTarget.value })}
                    spellCheck={false}
                  />
                </SettingsRow>
              ) : null}
              <SettingsRow
                setting="llm-model"
                stacked
                title={<label htmlFor="llm-model">{t("Model")}</label>}
                description={
                  <>
                    {provider.requiresBaseUrl ? null : provider.modelHint}
                    <FieldError error={errors["llm.model"]} />
                  </>
                }
              >
                <ModelPicker
                  id="llm-model"
                  cfg={value}
                  provider={provider}
                  value={value.model}
                  onChange={(model) => set({ model })}
                  invalid={Boolean(errors["llm.model"])}
                />
              </SettingsRow>
            </>
          ) : null}
          {provider || usingBuiltIn ? (
            <MoreOptions
              label={t("More options: {title}", { title: t("Language model") })}
              hasError={Boolean(errors["llm.answerTokens"])}
            >
              <SchemaField
                def={{
                  key: "answerTokens",
                  label: t("Token limit per answer"),
                  kind: "number",
                  emptyLabel: t("No limit"),
                }}
                value={value.answerTokens}
                path="llm.answerTokens"
                error={errors["llm.answerTokens"]}
                onChange={(n) => set({ answerTokens: Number(n) })}
              />
            </MoreOptions>
          ) : null}
        </SettingsSection>
      </div>
      <div id="speech-to-text">
        <SettingsSection
          title={t("Speech-to-text")}
          description={t(
            "Writes timed subtitles from the audio when a viewer asks. Needs a Whisper-compatible server.",
          )}
        >
          <MoreOptions
            label={t("More options: {title}", { title: t("Speech-to-text") })}
            hasError={Boolean(errors["llm.speechBaseUrl"] || errors["llm.speechModel"])}
          >
            <SettingsRow
              setting="llm-speech-endpoint"
              stacked
              title={<label htmlFor="speech-base-url">{t("Speech-to-text endpoint")}</label>}
            >
              <Input
                id="speech-base-url"
                aria-label={t("Speech-to-text endpoint")}
                value={value.speechBaseUrl ?? ""}
                placeholder="http://192.168.1.50:1234/v1"
                onChange={(e) => set({ speechBaseUrl: e.currentTarget.value })}
                spellCheck={false}
              />
            </SettingsRow>
            <SettingsRow
              setting="llm-speech-model"
              stacked
              title={<label htmlFor="speech-model">{t("Speech-to-text model")}</label>}
              description={t("The transcription model that server offers, such as whisper-1.")}
            >
              <Input
                id="speech-model"
                aria-label={t("Speech-to-text model")}
                value={value.speechModel ?? ""}
                placeholder="whisper-1"
                onChange={(e) => set({ speechModel: e.currentTarget.value })}
                spellCheck={false}
              />
            </SettingsRow>
            <SchemaField
              def={{
                key: "speechApiKey",
                label: t("Speech-to-text API key"),
                kind: "secret",
                help: t("Leave empty when the server does not ask for one."),
                placeholder: "",
              }}
              value={value.speechApiKey}
              path="llm.speechApiKey"
              error={errors["llm.speechApiKey"]}
              onChange={(key) => set({ speechApiKey: String(key) })}
            />
          </MoreOptions>
        </SettingsSection>
      </div>
    </>
  );
}

/** A saved language model can translate and answer search. */
export function languageModelReady(section: Record<string, unknown> | undefined): boolean {
  if (section?.enabled !== true) return false;
  if (section.builtIn === true) return true;
  if (typeof section.model !== "string" || !section.model.trim()) return false;
  return (
    (typeof section.baseUrl === "string" && Boolean(section.baseUrl.trim())) ||
    (typeof section.provider === "string" &&
      section.provider !== "" &&
      section.provider !== "custom")
  );
}

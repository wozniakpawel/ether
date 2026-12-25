import {
  Alert,
  AlertDescription,
  Button,
  Input,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { ArrowRight, Database } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import {
  DatabaseMoveProgress,
  databaseMoveCleanup,
  databaseMoveStageLabel,
} from "../../components/DatabaseMoveProgress";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field } from "../../components/fields";
import {
  blankPostgresConnection,
  PostgresConnectionForm,
  postgresConnectionLabel,
  postgresConnectionUrl,
  postgresConnectionValid,
} from "../../components/PostgresConnectionForm";
import { LevelBadge, UpgradeStepLine } from "../../components/status";
import { t } from "../../i18n";
import { ApiError, errorMessage } from "../../lib/api";
import { databaseApi, type DatabaseAttempt } from "../../lib/database";
import { formatBytes } from "../../lib/format";
import { databaseShrink } from "../../lib/health";
import { useAsync, useInterval } from "../../lib/hooks";
import { startupStatus } from "../../lib/ops";
import { DatabaseMaintenanceTask } from "./MaintenanceSchedule";
import { DatabaseCheck, databaseStatusHealth, useDatabaseStatus } from "./DatabaseRecovery";

type Phase = "connection" | "review" | "progress";

export function DatabaseSettings() {
  const status = useAsync(databaseApi.status, []);
  // The database check below reads this too, so the card and the check say the same.
  const databaseStatus = useDatabaseStatus();
  const checked = databaseStatusHealth(databaseStatus.data?.value);
  const shrink = databaseShrink(databaseStatus.data?.value);
  const [live, setLive] = useState<DatabaseAttempt>();
  const [open, setOpen] = useState<boolean>();
  const [phase, setPhase] = useState<Phase>();
  const [details, setDetails] = useState(blankPostgresConnection);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const attempt = live ?? status.data?.move;
  // A restore can make SQLite active again while the previous move is still recorded.
  const move =
    attempt?.kind === "move" && !(attempt.state === "complete" && status.data?.moveAvailable)
      ? attempt
      : undefined;
  const running = move?.state === "running";
  const shownPhase = phase ?? (move ? "progress" : "connection");
  const wasDeferred = useRef(false);
  useEffect(() => {
    if (wasDeferred.current && !checked.checkDeferred) void status.reload();
    wasDeferred.current = checked.checkDeferred;
  }, [checked.checkDeferred, status.reload]);
  useInterval(() => status.reloadIfIdle(), checked.checkDeferred && !running ? 3000 : null);

  useInterval(
    () => {
      void databaseApi.status().then(
        (data) => {
          status.setData(data);
          if (busy && data.move.state !== "running") return;
          setLive(undefined);
          if (data.move.state === "idle" || data.move.kind !== "move") {
            setPhase("review");
            setError(t("Ether could not start the move. Test the connection and try again."));
          }
        },
        async (err: unknown) => {
          if (!(err instanceof ApiError) || err.status !== 503) return;
          const work = await startupStatus().then(
            (s) => s.databaseMove,
            () => undefined,
          );
          if (work?.kind === "move") setLive({ ...work, state: "running" });
        },
      );
    },
    running ? 1200 : null,
  );

  const valid = postgresConnectionValid(details);
  const connection = postgresConnectionUrl(details);

  const start = () => {
    setPhase("connection");
    setDetails(blankPostgresConnection());
    setError("");
    setOpen(true);
  };

  const submit = async (apply: boolean) => {
    setBusy(true);
    setError("");
    if (apply) {
      setPhase("progress");
      setLive({ kind: "move", state: "running", stage: "prepare" });
    }
    try {
      if (apply) {
        await databaseApi.move(connection);
        setDetails(blankPostgresConnection());
      } else {
        await databaseApi.check(connection);
        setPhase("review");
      }
    } catch (err) {
      if (apply && err instanceof ApiError && (err.status === 0 || err.status === 503)) return;
      setError(errorMessage(err));
      if (apply) {
        setLive(undefined);
        setPhase("review");
        const data = await databaseApi.status().catch(() => undefined);
        if (data) {
          status.setData(data);
          if (data.move.state === "failed" && data.move.stage === "prepare") setPhase("progress");
        }
      }
    } finally {
      setBusy(false);
    }
  };

  const data = status.data;
  if (!data)
    return status.error ? (
      <ErrorPanel error={status.error} onRetry={status.reload} />
    ) : (
      <LoadingRows rows={2} />
    );
  const health =
    data.health === "ok" ? t("Healthy") : data.health ? t("Needs attention") : t("Not reported");
  // An update still finishing, or a step of one that did not work, reads as it
  // does in the health drawer.
  const updateBadge = checked.updateStuck || checked.updateFinishing ? checked.health : null;
  const moveStatus =
    move?.state === "running"
      ? t("Moving to PostgreSQL · {stage}", {
          stage:
            move.stage === "copy" && move.total
              ? t("Copying {done}/{total}", { done: move.tables ?? 0, total: move.total })
              : databaseMoveStageLabel(move.stage, move.kind),
        })
      : move?.state === "failed"
        ? move.message
          ? t("Last move failed: {reason}", { reason: t(move.message, move.params) })
          : t("Last move failed")
        : move?.state === "complete"
          ? databaseMoveCleanup(move)
          : undefined;

  return (
    <div className="space-y-6">
      <SettingsSection title={t("Database")}>
        <div className="flex flex-wrap items-center justify-between gap-4 px-5 py-4">
          <div className="min-w-0 flex-1 space-y-2">
            <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
              <div className="flex items-center gap-3">
                <div className="grid size-9 place-items-center rounded-lg bg-bg-subtle text-fg-muted">
                  <Database size={18} aria-hidden />
                </div>
                <span className="text-sm font-semibold">
                  {data.engine === "postgres" ? "PostgreSQL" : "SQLite"}
                </span>
              </div>
              <div className="flex items-baseline gap-2 text-sm">
                <span className="text-fg-muted">{t("Size")}</span>
                <span className="tabular-nums">
                  {data.sizeBytes == null ? t("Not reported") : formatBytes(data.sizeBytes)}
                </span>
              </div>
              {!running &&
                (updateBadge ? (
                  <LevelBadge level={updateBadge.level} label={updateBadge.statusLabel} />
                ) : (
                  <LevelBadge level={data.health === "ok" ? "ok" : "warn"} label={health} />
                ))}
            </div>
            {!running && updateBadge?.step ? <UpgradeStepLine step={updateBadge.step} /> : null}
            {!running && shrink ? (
              <p className="text-pretty text-sm text-fg-muted">{shrink}</p>
            ) : null}
            {moveStatus && (
              <p
                role="status"
                className={`break-words text-sm font-medium ${move?.state === "failed" ? "text-danger" : "text-fg"}`}
              >
                {moveStatus}
              </p>
            )}
          </div>
          {move ? (
            <Button
              variant="outline"
              size="sm"
              onClick={() => {
                setPhase("progress");
                setOpen(true);
              }}
            >
              {running
                ? t("View progress")
                : move.state === "failed"
                  ? t("View failed move")
                  : t("View completed move")}
            </Button>
          ) : data.moveAvailable ? (
            <Button variant="outline" size="sm" onClick={start} disabled={Boolean(updateBadge)}>
              {updateBadge ? (
                t("Move after the update")
              ) : (
                <>
                  {t("Move to PostgreSQL")} <ArrowRight size={15} aria-hidden />
                </>
              )}
            </Button>
          ) : null}
        </div>
        {data.environmentUrl && (
          <div className="space-y-2 border-t border-border px-4 py-3">
            <Field
              label="ETHER_DATABASE_URL"
              htmlFor="effective-database-url"
              hint={t("Set by your environment. The password is hidden.")}
            >
              <Input id="effective-database-url" value={data.environmentUrl} readOnly />
            </Field>
          </div>
        )}
      </SettingsSection>
      <DatabaseCheck status={databaseStatus} />
      <DatabaseMaintenanceTask deferred={checked.checkDeferred} />
      <Drawer
        open={open ?? Boolean(move)}
        onClose={() => setOpen(false)}
        title={t("Move to PostgreSQL")}
        size="md"
        bodyClassName={
          shownPhase === "progress"
            ? "overflow-y-auto [scrollbar-gutter:stable_both-edges]"
            : undefined
        }
        footer={
          <div className="flex w-full flex-wrap items-center justify-end gap-2">
            {running && (
              <p className="mr-auto text-sm text-fg-muted">
                {t("The move continues in the background.")}
              </p>
            )}
            <Button variant="outline" onClick={() => setOpen(false)}>
              {shownPhase === "progress" ? t("Close") : t("Cancel")}
            </Button>
            {shownPhase === "connection" && (
              <Button disabled={!valid || busy} onClick={() => void submit(false)}>
                {busy ? t("Checking…") : t("Test connection")}
              </Button>
            )}
            {shownPhase === "review" && (
              <Button disabled={busy} onClick={() => void submit(true)}>
                {t("Move to PostgreSQL")}
              </Button>
            )}
            {shownPhase === "progress" && move?.state === "failed" && data.moveAvailable && (
              <Button onClick={start} disabled={Boolean(updateBadge)}>
                {updateBadge ? t("Move after the update") : t("Try again")}
              </Button>
            )}
          </div>
        }
      >
        {error && shownPhase !== "progress" && (
          <Alert className="mb-4" variant="destructive" role="alert">
            <AlertDescription>{t(error)}</AlertDescription>
          </Alert>
        )}
        {shownPhase === "connection" && (
          <PostgresConnectionForm
            idPrefix="move-db"
            allowLink
            value={details}
            onChange={setDetails}
          />
        )}

        {shownPhase === "review" && (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <LevelBadge level="ok" label={t("The database is reachable and empty.")} />
              <Button size="sm" variant="outline" onClick={() => setPhase("connection")}>
                {t("Edit")}
              </Button>
            </div>
            <p className="break-all text-sm font-medium">{postgresConnectionLabel(details)}</p>
            <p className="text-sm text-fg-muted">
              {t(
                "Ether keeps working while it copies your data. At the end, apps wait a few seconds while Ether switches to PostgreSQL.",
              )}
            </p>
          </div>
        )}

        {shownPhase === "progress" && move && <DatabaseMoveProgress {...move} />}
      </Drawer>
    </div>
  );
}

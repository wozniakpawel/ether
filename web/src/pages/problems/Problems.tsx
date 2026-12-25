import { Button, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { CheckCheck, CircleDot, HeartPulse, ShieldCheck } from "lucide-react";
import { useCallback, useState } from "react";
import { Navigate, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { useMediaQuery } from "../../lib/hooks";
import { ActionMenu } from "../../components/ActionMenu";
import { DomainPage, useRouteTab } from "../../components/layout";
import type { PageTab } from "../../components/PageHeader";
import { t, tc, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import {
  canReadProblems,
  problemsApi,
  refreshProblemSummary,
  useProblemCounts,
  type ProblemList as Counts,
} from "../../lib/problems";
import AuditLog from "../AuditLog";
import Logs from "../Logs";
import { ProblemList, type ProblemFilters } from "./ProblemList";
import { RecordProblem } from "./RecordProblem";
import { ServerChecksDrawer } from "./ServerChecks";
import { HealthDrawer, HealthPill, useServerVerdict } from "../../components/HealthPill";

type ProblemsTab = "open" | "resolved" | "logs" | "audit-log";

/**
 * Problems: what Ether noticed going wrong, one entry per cause, open or
 * resolved, plus the live server logs.
 */
export default function Problems() {
  const { boot, health } = useApp();
  const isPhone = useMediaQuery("(max-width: 767px)");
  const admins = boot.admins;
  const owner = !admins;
  const canList = canReadProblems(admins);
  const canChange =
    !admins || admins.role.fullAccess || admins.role.permissions.includes("server.manage");
  const canReadLogs =
    !admins || admins.role.fullAccess || admins.role.permissions.includes("logs.view");
  const summary = useProblemCounts(canList);
  const [counts, setCounts] = useState<Counts["counts"] | null>(null);
  const onCounts = useCallback((next: Counts["counts"]) => setCounts(next), []);
  const open = counts?.open ?? summary?.open;
  const tabs: PageTab[] = [
    ...(canList
      ? [
          { key: "open", label: tc("problems tab", "Open"), count: open || undefined },
          { key: "resolved", label: tc("problems tab", "Resolved") },
        ]
      : []),
    ...(canReadLogs
      ? [
          { key: "logs", label: t("Logs") },
          { key: "audit-log", label: t("Audit log") },
        ]
      : []),
  ];
  const routeTabs = tabs as { key: ProblemsTab }[];
  const tab = useRouteTab(routeTabs, routeTabs[0]?.key ?? "open");
  const [params, setParams] = useSearchParams();
  const navigate = useNavigate();
  const checksOpen = owner && params.get("checks") === "1";
  const recordOpen = canReadLogs && params.get("record") === "1";
  const verdict = useServerVerdict();
  const healthOpen = owner && params.get("health") === "1";
  const [listRevision, setListRevision] = useState(0);
  const [resolveRevision, setResolveRevision] = useState(0);
  const [filters, setFilters] = useState<ProblemFilters>({});
  const [resolvingAll, setResolvingAll] = useState(false);
  const canResolveAll = tab === "open" && canChange && (open ?? 0) > 0;
  const resolveAll = async () => {
    setResolvingAll(true);
    try {
      const filtered = Boolean(filters.q || filters.severity || filters.area);
      if (
        !(await confirmDialog({
          title: filtered ? t("Resolve the matching problems?") : t("Resolve all open problems?"),
          message: t("They move to Resolved. If one happens again, Ether reopens it."),
          confirmLabel: t("Resolve all"),
        }))
      )
        return;
      const r = await problemsApi.resolveAll(filters);
      toast.success(tn(r.resolved, "{count} problem resolved", "{count} problems resolved"));
      setResolveRevision((revision) => revision + 1);
      void refreshProblemSummary();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setResolvingAll(false);
    }
  };
  const setFlag = (key: "checks" | "record" | "health", on: boolean) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (on) next.set(key, "1");
        else next.delete(key);
        return next;
      },
      { preventScrollReset: true },
    );
  const setChecks = (on: boolean) => setFlag("checks", on);
  if (tabs.length === 0) return <Navigate to="/" replace />;
  return (
    <DomainPage
      title={t("Problems")}
      base="/problems"
      tabs={tabs}
      active={tab}
      actions={
        canReadLogs || owner || canResolveAll ? (
          <>
            {owner && !isPhone ? (
              <HealthPill
                items={health}
                verdict={{ ...verdict, label: t("Services: {status}", { status: verdict.label }) }}
                label={() => t("Server health: {status}", { status: verdict.label })}
              />
            ) : null}
            {canReadLogs ? (
              <Button
                variant="outline"
                size="sm"
                aria-haspopup="dialog"
                onClick={() => setFlag("record", true)}
              >
                <CircleDot size={14} /> {t("Record a problem")}
              </Button>
            ) : null}
            {owner && !isPhone ? (
              <Button
                variant="outline"
                size="sm"
                aria-haspopup="dialog"
                onClick={() => setChecks(true)}
              >
                <ShieldCheck size={14} /> {t("Server checks")}
              </Button>
            ) : null}
            {(owner && isPhone) || canResolveAll ? (
              <ActionMenu
                label={t("More actions")}
                variant="outline"
                size={isPhone ? "icon" : "sm"}
                className={isPhone ? "size-10" : undefined}
                items={[
                  ...(owner && isPhone
                    ? [
                        {
                          key: "health",
                          label: t("Server health"),
                          icon: HeartPulse,
                          onSelect: () => setFlag("health", true),
                        },
                        {
                          key: "checks",
                          label: t("Server checks"),
                          icon: ShieldCheck,
                          onSelect: () => setChecks(true),
                        },
                      ]
                    : []),
                  ...(canResolveAll
                    ? [
                        {
                          key: "resolve-all",
                          label: t("Resolve all"),
                          icon: CheckCheck,
                          disabled: resolvingAll,
                          onSelect: () => void resolveAll(),
                        },
                      ]
                    : []),
                ]}
              />
            ) : null}
          </>
        ) : undefined
      }
    >
      {tab === "open" || tab === "resolved" ? (
        <ProblemList
          key={`${tab}-${listRevision}`}
          status={tab}
          canChange={canChange}
          onCounts={onCounts}
          onFilters={tab === "open" ? setFilters : undefined}
          revision={resolveRevision}
        />
      ) : null}
      {tab === "logs" ? <Logs /> : null}
      {tab === "audit-log" ? <AuditLog /> : null}
      <HealthDrawer
        open={healthOpen}
        onClose={() => setFlag("health", false)}
        items={health}
        verdict={verdict}
      />
      {owner ? <ServerChecksDrawer open={checksOpen} onClose={() => setChecks(false)} /> : null}
      {canReadLogs ? (
        <RecordProblem
          open={recordOpen}
          onClose={() => setFlag("record", false)}
          onRecorded={() => {
            setListRevision((r) => r + 1);
            void refreshProblemSummary();
          }}
          onOpenProblem={
            canList
              ? (id) =>
                  navigate(`/problems/open?problem=${encodeURIComponent(id)}`, {
                    preventScrollReset: true,
                  })
              : undefined
          }
        />
      ) : null}
    </DomainPage>
  );
}

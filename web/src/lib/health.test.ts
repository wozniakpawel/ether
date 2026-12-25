import { describe, expect, it } from "vitest";
import { databaseHealth, databaseShrink, upgradeStep, usenetProblem } from "./health";
import { formatClockTime } from "./format";

describe("usenetProblem timeout classification", () => {
  it("reports TCP dial timeouts as connection timeouts even when wrapped in nntp:", () => {
    expect(usenetProblem("backoff", "nntp: dial tcp 192.0.2.1:563: i/o timeout")).toBe(
      "Connection timed out. Check the host and port.",
    );
  });

  it("reports NNTP command read timeouts distinctly from TCP dial timeouts", () => {
    expect(
      usenetProblem("backoff", "nntp: read tcp 10.0.0.2:41234->192.0.2.1:563: i/o timeout"),
    ).toBe("Provider timed out responding to NNTP commands.");
    expect(usenetProblem("backoff", "stat pipeline timed out")).toBe(
      "Provider timed out responding to NNTP commands.",
    );
  });
});

describe("databaseHealth while an update finishes in the background", () => {
  it("shows measured rows, qualified totals and a per-step ETA", () => {
    const backfill = { activity: "backfill", migration: "catalog_search_rank/2" };
    const progress = { rowsDone: 16384, estimatedRows: 80000, etaSeconds: 240 };
    expect(upgradeStep({ ...backfill, progress })).toMatchObject({
      percent: "About 20% complete",
      progress: "16,384 of about 80,000 rows processed",
      timing: "About 4 min left for this step",
    });
    expect(upgradeStep({ ...backfill, waitingWAL: true, progress })?.timing).toBe(
      "Waiting for database writes to settle",
    );
    expect(
      upgradeStep({ ...backfill, progress: { rowsDone: 16384, sinceOpen: true } })?.progress,
    ).toBe("16,384 rows processed since startup");
    expect(upgradeStep({ activity: "index", elapsedSeconds: 300 })).toEqual({
      label: "Building a lookup index",
      timing: "Current work started 5 min ago",
    });
  });

  it("keeps the longest measured step visible when the writer takes another turn", () => {
    const longestEstimate = {
      activity: "backfill",
      migration: "catalog_search_rank/2",
      progress: { rowsDone: 182400, estimatedRows: 405000, etaSeconds: 1380 },
    };
    for (const activity of ["table_rebuild", "index", "backfill"]) {
      expect(
        databaseHealth({
          engine: "sqlite",
          upgrade: { steps: 57, done: 36, step: { activity }, longestEstimate },
        })?.step,
      ).toMatchObject({
        label: "Longest estimated step",
        name: "catalog_search_rank/2",
        percent: "About 45% complete",
      });
    }
  });

  it("says that an index waits for viewers, and until when, before any estimate", () => {
    const waitingViewersUntil = "2026-12-24T09:10:00Z";
    const step = { activity: "index", index: "titles" };
    const longestEstimate = {
      activity: "backfill",
      migration: "catalog_search_rank/2",
      progress: { rowsDone: 1, estimatedRows: 2, etaSeconds: 1380 },
    };
    expect(
      databaseHealth({
        engine: "sqlite",
        upgrade: { steps: 14, done: 3, step: { ...step, waitingViewersUntil }, longestEstimate },
      })?.step,
    ).toEqual({
      label: `Waits until nobody is watching, ${formatClockTime(waitingViewersUntil)} at the latest`,
    });
  });

  it("says how far the update is on a database with nothing else to report", () => {
    expect(databaseHealth({ engine: "sqlite", upgrade: { steps: 12, done: 3 } })).toMatchObject({
      id: "database",
      level: "ok",
      statusLabel: "Finishing update · 3 of 12",
      href: "/maintenance/database",
    });
    expect(databaseHealth({ engine: "sqlite", upgrade: { steps: 0, done: 0 } })).toMatchObject({
      level: "ok",
      statusLabel: "Finishing update",
    });
  });

  it("names what the update is doing now, in plain words with the technical name", () => {
    const step = (v: unknown) =>
      databaseHealth({ engine: "sqlite", upgrade: { steps: 27, done: 7, step: v } })?.step;
    expect(
      step({
        activity: "index",
        migration: "catalog_stored_search_lexicon/1",
        index: "catalog_search_root_release_scope",
      }),
    ).toEqual({ label: "Building a lookup index", name: "catalog_search_root_release_scope" });
    expect(step({ activity: "backfill", migration: "catalog_person_credit_order/1" })).toEqual({
      label: "Updating stored data",
      name: "catalog_person_credit_order/1",
    });
    expect(
      step({
        activity: "table_rebuild",
        migration: "catalog_person_credit_order/1",
        table: "catalog_person_title_rank",
      }),
    ).toEqual({ label: "Rebuilding a large table", name: "catalog_person_title_rank" });
    expect(step({ activity: "snapshot" })).toEqual({
      label: "Saving a copy of the database from before the update",
    });
    expect(step({ activity: "waiting_backup" })).toEqual({
      label: "Waiting for the backup to finish",
    });
    expect(step({ activity: "constructor" })).toBeUndefined();
    expect(step(undefined)).toBeUndefined();
    // A step that did not work still says what the update is doing.
    expect(
      databaseHealth({
        engine: "sqlite",
        upgrade: {
          steps: 27,
          done: 7,
          failed: ["catalog/10: no"],
          step: { activity: "repair", migration: "catalog/10" },
        },
      }),
    ).toMatchObject({
      level: "warn",
      step: { label: "Tidying up after the update", name: "catalog/10" },
    });
  });

  it("keeps the line of a database that reports a problem", () => {
    const damaged = databaseHealth({
      engine: "sqlite",
      upgrade: { steps: 12, done: 3 },
      integrity: { ok: false, checked: new Date().toISOString(), findings: ["page 7"] },
    });
    expect(damaged?.level).toBe("error");
    expect(damaged?.statusLabel).toBeUndefined();
  });

  it("warns when a step of the update did not work, with what the server reported", () => {
    const failed = ["catalog/10: index catalog_titles_episode_aired already exists"];
    const stuck = databaseHealth({ engine: "sqlite", upgrade: { steps: 12, done: 3, failed } });
    expect(stuck).toMatchObject({
      id: "database",
      level: "warn",
      statusLabel: "Update not finished · 3 of 12",
      href: "/maintenance/database",
      details: failed,
    });
    expect(stuck?.summary).toContain("Ether keeps trying");
    // PostgreSQL can list a step it could not count, beside what else it reports.
    expect(
      databaseHealth({
        engine: "postgres",
        reachable: true,
        state: "ok",
        upgrade: { steps: 0, done: 0, failed },
      }),
    ).toMatchObject({
      level: "warn",
      statusLabel: "Update not finished",
      details: [...failed, "PostgreSQL is reachable"],
    });
    // A database that was never checked says less than an update that is stuck.
    expect(
      databaseHealth({
        engine: "sqlite",
        upgrade: { steps: 12, done: 3, failed },
        integrity: { skipped: true },
      }),
    ).toMatchObject({ level: "warn", details: [...failed, "Not checked"] });
  });

  it("keeps the line of a damaged database over a step that did not work", () => {
    const damaged = databaseHealth({
      engine: "sqlite",
      upgrade: { steps: 12, done: 3, failed: ["catalog/10: no"] },
      integrity: { ok: false, checked: new Date().toISOString(), findings: ["page 7"] },
    });
    expect(damaged?.level).toBe("error");
    expect(damaged?.statusLabel).toBeUndefined();
  });

  it("reports a live index mismatch separately from the last completed check", () => {
    const checked = "2026-12-21T20:00:00Z";
    const failed = ["catalog_search_rank_order/1: SQLite reported an index mismatch"];
    const status = {
      engine: "sqlite",
      upgrade: { steps: 12, done: 3, failed, indexMismatch: failed[0] },
    };
    expect(databaseHealth(status)).toMatchObject({ level: "warn", details: failed });

    const clean = { ok: true, checked };
    expect(databaseHealth({ ...status, integrity: clean })).toMatchObject({
      level: "warn",
      details: failed,
    });
    expect(clean).toEqual({ ok: true, checked });

    const previous = { ok: false, checked, findings: ["page 7"] };
    expect(databaseHealth({ ...status, integrity: previous })).toMatchObject({
      level: "error",
      details: [...failed, "The last database check found an issue", "page 7"],
    });
    expect(previous).toEqual({ ok: false, checked, findings: ["page 7"] });
  });

  it("goes back to the progress line once the step works", () => {
    expect(
      databaseHealth({ engine: "sqlite", upgrade: { steps: 12, done: 4, failed: [] } }),
    ).toMatchObject({ level: "ok", statusLabel: "Finishing update · 4 of 12" });
  });

  it("reports nothing once the update is finished and nothing was checked", () => {
    expect(databaseHealth({ engine: "sqlite" })).toBeNull();
  });
});

describe("databaseShrink", () => {
  const shrink = (state: string) =>
    databaseShrink({
      shrink: { state, reclaimableBytes: 33 * 2 ** 30, needBytes: 8 * 2 ** 30, days: 3 },
    });

  it("says what an old database file waits for", () => {
    expect(shrink("disk")).toBe(
      "This file could be 33.0 GiB smaller. Ether needs 8.0 GiB free on this drive for that, and then does it by itself.",
    );
    expect(shrink("temp")).toContain("8.0 GiB free in the temporary folder");
    expect(shrink("busy")).toContain("has tried on 3 nights");
    expect(shrink("waiting")).toContain("at night when nobody uses the server");
    expect(databaseShrink({})).toBe("");
  });
});

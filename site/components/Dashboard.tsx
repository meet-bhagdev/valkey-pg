"use client";

import { useEffect, useMemo, useState } from "react";
import { isLiveFeed, rdsReplicas, type LiveFeed, type SideKey } from "@/lib/feed";
import {
  PAUSED_AFTER_MS,
  SMOOTH_MS,
  STALE_CAP_MS,
  computeNow,
  fmtAgo,
  fmtDuration,
  fmtDurationText,
  fmtInt,
  fmtStamp,
  highlights,
  sharedMax,
  type FeedNow,
  type Formatted,
  type MetricKey,
} from "@/lib/metrics";
import {
  PRIMARY_MONTHLY,
  VALKEY_TIER,
  VALKEY_TIER_HA_MONTHLY,
  VALKEY_TIER_HOURLY,
  VALKEY_TIER_MONTHLY,
  costPerMillionReads,
  fmtUsd,
  fmtUsdHourly,
  rdsTier,
  rdsTierHourly,
  rdsTierMonthly,
  valkeyHaSavingsPct,
  valkeySavingsPct,
  type CostLine,
} from "@/lib/cost";
import { Sparkline, type Hover } from "./Sparkline";
import { useTween } from "./useTween";

const POLL_MS = 2000;
const MAX_BACKOFF_MS = 15_000;
/** The screen-reader summary changes at most this often. */
const SUMMARY_HOLD_MS = 10_000;
const WORDS = ["zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"];
const word = (n: number) => WORDS[n] ?? String(n);

type Conn = "connecting" | "ok" | "error";

function usePolledFeed() {
  const [feed, setFeed] = useState<LiveFeed | null>(null);
  const [conn, setConn] = useState<Conn>("connecting");
  // Server clock minus browser clock, so a wrong laptop clock cannot make
  // live data look paused (or old data look live).
  const [offsetMs, setOffsetMs] = useState(0);

  useEffect(() => {
    let stopped = false;
    let busy = false;
    let failures = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;

    const schedule = () => {
      if (stopped) return;
      const delay = failures ? Math.min(POLL_MS * 2 ** (failures - 1), MAX_BACKOFF_MS) : POLL_MS;
      timer = setTimeout(tick, delay);
    };

    const tick = async () => {
      if (stopped || busy) return;
      if (document.hidden) return; // resumes on visibilitychange
      busy = true;
      try {
        const res = await fetch("/api/live", {
          headers: { accept: "application/json" },
          signal: AbortSignal.timeout(8000),
        });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const data: unknown = await res.json();
        if (!isLiveFeed(data)) throw new Error("unexpected feed shape");
        const date = Date.parse(res.headers.get("date") ?? "");
        if (Number.isFinite(date)) {
          const age = Number(res.headers.get("age") ?? "0");
          const server = date + (Number.isFinite(age) ? age * 1000 : 0) + 500;
          const off = server - Date.now();
          setOffsetMs(Math.abs(off) > 5000 ? off : 0);
        }
        // Edge copies can arrive out of order; never step backwards.
        setFeed((prev) => (prev && prev.generated_at > data.generated_at ? prev : data));
        failures = 0;
        setConn("ok");
      } catch {
        failures++;
        setConn("error");
      } finally {
        busy = false;
        schedule();
      }
    };

    const onVisible = () => {
      if (!document.hidden) {
        clearTimeout(timer);
        void tick();
      }
    };

    void tick();
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      stopped = true;
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, []);

  return { feed, conn, offsetMs };
}

function useNow(offsetMs: number): number {
  const [now, setNow] = useState(0);
  useEffect(() => {
    setNow(Date.now() + offsetMs);
    const id = setInterval(() => setNow(Date.now() + offsetMs), 1000);
    return () => clearInterval(id);
  }, [offsetMs]);
  return now;
}

function meanLast(xs: number[], t: number[], windowMs: number): number | null {
  if (!t.length) return null;
  const newest = t[t.length - 1];
  let s = 0;
  let c = 0;
  for (let i = t.length - 1; i >= 0 && t[i] > newest - windowMs; i--) {
    s += xs[i];
    c++;
  }
  return c ? s / c : null;
}

const asIs =
  (fmt: (v: number) => string) =>
  (v: number): Formatted => ({ value: fmt(v), unit: "" });

/** A number that eases between updates, as a big value and a small unit. */
function Figure({
  value,
  mode = "",
  format,
  className = "num",
}: {
  value: number | null;
  mode?: string;
  format: (v: number) => Formatted;
  className?: string;
}) {
  const shown = useTween(value, mode);
  if (shown === null) return <span className={className}>{"…"}</span>;
  const f = format(shown);
  return (
    <>
      <span className={className}>{f.value}</span>
      {f.unit && <span className="unit">{f.unit}</span>}
    </>
  );
}

function displayNow(feed: LiveFeed, now: FeedNow, side: SideKey): FeedNow["rds"] {
  // During a stall p99 is the oldest open read's age: show the newest value
  // as a lower bound rather than a smoothed one.
  const s = now[side];
  if (!s.stalled) return s;
  const arr = feed.series[side].p99_ms;
  return { ...s, p99Ms: Math.max(s.p99Ms ?? 0, arr[arr.length - 1]) };
}

interface RowDef {
  key: string;
  label: string;
  metric?: MetricKey;
  live: boolean;
  value: (k: SideKey) => number | null;
  mode?: (k: SideKey) => string;
  format: (k: SideKey) => (v: number) => Formatted;
  note?: (k: SideKey) => string;
}

export function Dashboard() {
  const { feed, conn, offsetMs } = usePolledFeed();
  const nowMs = useNow(offsetMs);
  const [hover, setHover] = useState<Hover | null>(null);

  const n = rdsReplicas(feed);
  const hasLag = !!feed?.series.rds.replica_lag_ms?.some((v) => v !== null);
  const sideNames: Record<SideKey, string> = {
    rds: n === 1 ? "RDS read replica" : "RDS read replicas",
    valkey: "Valkey replica",
  };
  const tierHourly: Record<SideKey, number> = { rds: rdsTierHourly(n), valkey: VALKEY_TIER_HOURLY };
  const tierMonthly: Record<SideKey, number> = { rds: rdsTierMonthly(n), valkey: VALKEY_TIER_MONTHLY };

  const now = useMemo(() => (feed ? computeNow(feed) : null), [feed]);
  const maxes = useMemo(
    () =>
      feed
        ? {
            reads: sharedMax(feed, "reads"),
            p99: sharedMax(feed, "p99"),
            errors: sharedMax(feed, "errors"),
            stale: sharedMax(feed, "stale"),
          }
        : null,
    [feed],
  );

  const ageMs = feed && nowMs ? nowMs - feed.generated_at : null;
  const live = ageMs !== null && ageMs <= PAUSED_AFTER_MS;
  const offered = feed?.offered_reads_ps ?? 300;
  const writes = feed ? meanLast(feed.series.writes_ps, feed.series.t, SMOOTH_MS) : null;
  const sideNow = (k: SideKey) => (feed && now ? displayNow(feed, now, k) : null);
  const perMillion = (k: SideKey) => costPerMillionReads(tierHourly[k], sideNow(k)?.readsPs ?? null);

  const hl = highlights(now, live, offered, writes, feed?.max_staleness_ms ?? 2000, n, {
    savingsPct: valkeySavingsPct(n),
    perMillion: { rds: perMillion("rds"), valkey: perMillion("valkey") },
    fmtUsd,
  });

  // Screen-reader summary of the highlights, refreshed once per 10 s of feed time.
  const summaryEpoch = feed ? Math.floor(feed.generated_at / SUMMARY_HOLD_MS) : -1;
  const summaryLive = hl
    .map((h) => {
      const f = h.format(h.value);
      return `${f.value}${f.unit ? ` ${f.unit}` : ""} ${h.caption}`;
    })
    .join(". ");
  const summary = useMemo(
    () =>
      !feed
        ? "Waiting for the first live numbers."
        : !live
          ? "The live feed is paused. The numbers shown are the last ones received."
          : `Valkey replica compared with ${sideNames.rds}. ${summaryLive}.`,
    // Only the epoch and the live state should refresh it.
    [summaryEpoch, live, feed === null],
  );

  let pill: { cls: string; label: string; detail: string };
  if (!feed || ageMs === null) {
    pill = { cls: "pill", label: conn === "error" ? "Waiting for data" : "Connecting", detail: "" };
  } else if (live) {
    pill = { cls: "pill live", label: "Live", detail: fmtAgo(ageMs) };
  } else {
    pill = { cls: "pill paused", label: "Paused", detail: `since ${fmtStamp(feed.generated_at, ageMs)}` };
  }

  const staleOf = (k: SideKey) => (v: number): Formatted => {
    const capped = sideNow(k)?.staleSource !== "lag";
    return capped && v >= STALE_CAP_MS - 0.5 ? { value: "> 10", unit: "s" } : fmtDuration(v);
  };

  const fmtPoint = (metric: MetricKey) => (v: number, i: number, side: SideKey) => {
    if (!feed || !Number.isFinite(v)) return "n/a";
    switch (metric) {
      case "reads":
        return `${fmtInt(v)} reads/s`;
      case "p99":
        return `${feed.series[side].stalled[i] ? "≥ " : ""}${fmtDurationText(v)}`;
      case "errors":
        return `${fmtInt(v)} errors/s`;
      case "stale": {
        const f = staleOf(side)(v);
        return `${f.value} ${f.unit}`;
      }
    }
  };

  const rows: RowDef[] = [
    {
      key: "reads",
      label: `Reads served, of ${fmtInt(offered)} offered`,
      metric: "reads",
      live: true,
      value: (k) => sideNow(k)?.readsPs ?? null,
      format: () => (v) => ({ value: fmtInt(v), unit: "reads/s" }),
    },
    {
      key: "p99",
      label: "p99 read latency",
      metric: "p99",
      live: true,
      value: (k) => sideNow(k)?.p99Ms ?? null,
      mode: (k) => (sideNow(k)?.stalled ? "stalled" : ""),
      format: (k) => (v) => {
        const f = fmtDuration(v);
        return sideNow(k)?.stalled ? { value: `≥ ${f.value}`, unit: f.unit } : f;
      },
    },
    {
      key: "errors",
      label: "Errors per minute",
      metric: "errors",
      live: true,
      value: (k) => sideNow(k)?.errorsPerMin ?? null,
      format: () => asIs(fmtInt),
    },
    {
      key: "stale",
      label: "Freshness, time behind the primary",
      metric: "stale",
      live: true,
      value: (k) => sideNow(k)?.staleMs ?? null,
      mode: (k) => sideNow(k)?.staleSource ?? "",
      format: (k) => staleOf(k),
    },
    {
      key: "cpm",
      label: "Cost per million reads served",
      live: true,
      value: (k) => perMillion(k),
      format: () => asIs(fmtUsd),
    },
    {
      key: "monthly",
      label: "Read-tier cost per month",
      live: false,
      value: (k) => tierMonthly[k],
      format: () => asIs(fmtUsd),
      note: (k) => `${fmtUsdHourly(tierHourly[k])} an hour`,
    },
  ];

  const products: { key: SideKey; desc: string; config: string }[] = [
    {
      key: "rds",
      desc:
        n === 1
          ? "Reads go to a standard RDS for PostgreSQL read replica."
          : `Reads are spread across ${n} standard RDS for PostgreSQL read replicas.`,
      config: n === 1 ? "db.r8g.2xlarge with 400 GB gp3" : `${n} × db.r8g.2xlarge with 400 GB gp3 each`,
    },
    {
      key: "valkey",
      desc: "Reads go through the valkey-pg proxy, which answers repeated queries from Valkey.",
      config: "c8g.2xlarge proxy with ElastiCache for Valkey 9.2 on cache.r8g.xlarge",
    },
  ];

  const hit = now?.hitRatePct ?? null;
  const prim = now?.primaryReadsPs ?? null;
  const haPct = valkeyHaSavingsPct(n);

  return (
    <>
      <header className="bar">
        <div className="barIn">
          <span className="mark">valkey-pg</span>
          <p className={pill.cls}>
            <span className="dot" aria-hidden="true" />
            <span className="pillLabel">{pill.label}</span>
            {pill.detail && <span className="pillDetail">{pill.detail}</span>}
          </p>
        </div>
      </header>

      <main className={feed && !live ? "isStale" : undefined}>
        <section className="hero">
          <p className="eyebrow">{feed && !live ? "From us-east-1" : "Live from us-east-1"}</p>
          <h1>Same Postgres. Same traffic.</h1>
          <p className="sub">Two ways to scale reads on one RDS for PostgreSQL primary, measured side by side right now.</p>
        </section>

        <section className="highlights" aria-labelledby="hl-title">
          <h2 id="hl-title" className="kicker">
            The Valkey replica, compared with {n === 1 ? "an RDS read replica" : `${n} RDS read replicas`}
          </h2>
          <ul className={hl.length === 3 ? "three" : undefined}>
            {hl.map((h) => (
              <li key={h.key} className={h.key === "cost" ? undefined : "liveCell"}>
                <span className="hlNum">
                  <Figure value={h.value} mode={h.mode} format={h.format} className="hlValue" />
                </span>
                <span className="hlCap">{h.caption}</span>
              </li>
            ))}
          </ul>
          <p className="sr-only" aria-live="polite">
            {summary}
          </p>
        </section>

        <section className="compare" aria-labelledby="cmp-title">
          <h2 id="cmp-title" className="title">
            Side by side.
          </h2>
          <p className="lead">
            Both run at once, each offered the same {fmtInt(offered)} reads/s, while the shared primary takes 50
            writes/s. Charts show the last 5 minutes on one scale per row.
          </p>

          <div className="cmpGrid">
            {products.map((p) => (
              <div key={p.key} className={`prod ${p.key}`}>
                <h3>
                  <span className="dot" aria-hidden="true" />
                  {sideNames[p.key]}
                </h3>
                <p className="prodDesc">{p.desc}</p>
                <p className="prodConfig">{p.config}</p>
              </div>
            ))}

            {rows.map((row) => (
              <div
                key={row.key}
                className={`cmpRow${row.live ? " liveCell" : ""}`}
                role="group"
                aria-labelledby={`row-${row.key}`}
              >
                <h4 id={`row-${row.key}`} className="rowLabel">
                  {row.label}
                </h4>
                {products.map((p) => (
                  <div key={p.key} className={`cell ${p.key}`}>
                    <p className="fig">
                      <span className="sr-only">{sideNames[p.key]} </span>
                      <Figure value={row.value(p.key)} mode={row.mode?.(p.key)} format={row.format(p.key)} />
                    </p>
                    {row.note && <p className="cellNote">{row.note(p.key)}</p>}
                    {row.metric && feed && maxes ? (
                      <Sparkline
                        feed={feed}
                        side={p.key}
                        metric={row.metric}
                        max={maxes[row.metric]}
                        hover={hover}
                        setHover={setHover}
                        label={`${sideNames[p.key]}, ${row.label.toLowerCase()}`}
                        formatValue={fmtPoint(row.metric)}
                        sideNames={sideNames}
                        nowMs={nowMs}
                      />
                    ) : row.metric ? (
                      <div className="spark" aria-hidden="true" />
                    ) : null}
                  </div>
                ))}
              </div>
            ))}
          </div>

          {feed && now && (
            <TableView
              feed={feed}
              now={now}
              names={sideNames}
              perMillion={perMillion}
              tierMonthly={tierMonthly}
              staleOf={staleOf}
            />
          )}
        </section>

        <section className="cost" aria-labelledby="cost-title">
          <h2 id="cost-title" className="title">
            What each read tier costs.
          </h2>
          <p className="lead">
            On-demand list prices in us-east-1 at 730 hours a month. The shared primary is the same in both setups, so
            it is in neither read tier.
          </p>

          <div className="costGrid">
            <CostTile side="rds" name={sideNames.rds} lines={rdsTier(n)} total={tierMonthly.rds} hourly={tierHourly.rds} />
            <CostTile
              side="valkey"
              name={sideNames.valkey}
              lines={VALKEY_TIER}
              total={tierMonthly.valkey}
              hourly={tierHourly.valkey}
            />
          </div>

          <div className="primaryTile">
            <div>
              <h3>Shared primary</h3>
              <p className="prodConfig">RDS for PostgreSQL 18.7 on db.r8g.2xlarge with 400 GB gp3</p>
            </div>
            <p className="primaryCost">
              {fmtUsd(PRIMARY_MONTHLY)}
              <span className="unit">a month, in both setups</span>
            </p>
            {(prim !== null || hit !== null) && (
              <p className="primaryLive liveCell">
                {prim !== null && (
                  <>Right now the Valkey replica sends {fmtInt(prim)} queries/s to the primary for its cache misses and refreshes. </>
                )}
                {hit !== null && <>Its cache hit rate is at least {fmtInt(hit)}%.</>}
              </p>
            )}
          </div>

          <div className="fine">
            <p>
              These are on-demand list prices. Data transfer, backups, snapshots and discounts such as Savings Plans or
              reserved instances are excluded.
            </p>
            {n > 1 ? (
              <p>
                The left side already runs {n} replicas. The right side is a single proxy host and a single cache node.
                Adding a second proxy host and a cache replica for availability would bring it to{" "}
                {fmtUsd(VALKEY_TIER_HA_MONTHLY)} a month{haPct > 0 ? `, still ${fmtInt(haPct)}% below the left` : ""}.
              </p>
            ) : (
              <p>
                Both read tiers are single nodes. For availability, two RDS read replicas would cost{" "}
                {fmtUsd(2 * rdsTierMonthly(1))} a month, and two proxy hosts plus a cache replica{" "}
                {fmtUsd(VALKEY_TIER_HA_MONTHLY)} a month.
              </p>
            )}
            <p>
              The Valkey replica sends its misses and refreshes to the primary, so the primary needs CPU headroom. In
              the full benchmark primary CPU rose from 1% to between 18% and 51% with the Valkey replica.
            </p>
          </div>
        </section>
      </main>

      <footer className="foot">
        <div className="footIn">
          <section aria-labelledby="f-how">
            <h2 id="f-how">How it works</h2>
            <p>
              Both setups share one RDS for PostgreSQL primary. On the left,{" "}
              {n === 1
                ? "reads go to one RDS read replica, which replays every write from the primary."
                : `reads are spread across ${word(n)} RDS read replicas, and each replays every write from the primary.`}{" "}
              On the right, reads go through the valkey-pg proxy, which answers repeated queries from ElastiCache for
              Valkey and refreshes each table&apos;s cached results at most once every 2 seconds after that table
              changes.
            </p>
            {hasLag ? (
              <p>
                Freshness on the left is the replicas&apos; replay lag as the primary reports it, the worst of the{" "}
                {word(n)}. On the right it is how long a fresh commit takes to show up through the cache, which includes
                the 2 second window.
              </p>
            ) : (
              <p>
                Freshness is the p99 time for a new commit on the primary to show up on each side, over the last 10
                seconds. On the right it includes the 2 second window.
              </p>
            )}
          </section>

          <section aria-labelledby="f-setup">
            <h2 id="f-setup">Setup</h2>
            <p>
              The primary is RDS for PostgreSQL 18.7 on db.r8g.2xlarge and takes 50 writes/s.{" "}
              {n === 1
                ? "The RDS read replica is also a db.r8g.2xlarge."
                : `The left side is ${word(n)} RDS read replicas, each a db.r8g.2xlarge with hot_standby_feedback on.`}{" "}
              The right side is the valkey-pg proxy on one c8g.2xlarge with ElastiCache for Valkey 9.2 on
              cache.r8g.xlarge.
            </p>
            <p>
              Everything runs in one Availability Zone in us-east-1. Both setups run at the same time, and each is
              offered the same 300 reads/s from a dashboard read mix of 10% heavy reports with few distinct results and
              90% entity lookups.
            </p>
          </section>

          <section aria-labelledby="f-caveats">
            <h2 id="f-caveats">Caveats</h2>
            <p>Results on the Valkey side can be up to 2 seconds old by design.</p>
            <p>The Valkey replica&apos;s cache misses and refreshes run on the primary, which adds load there.</p>
            <p>
              It does not help cheap primary key lookups. In the full benchmark an RDS read replica served 174,499
              uniform primary key lookups per second, against 45,294 through the Valkey replica.
            </p>
            <p>
              Reads that would wait more than 10 seconds are dropped, as a timed-out dashboard request would be, and
              count as not served.
            </p>
            <p>valkey-pg is a proof of concept, not an AWS service.</p>
          </section>

          <section aria-labelledby="f-pricing">
            <h2 id="f-pricing">Pricing notes</h2>
            <p>
              Prices are on-demand list prices for us-east-1 from the AWS Price List API on December 29, 2026, at 730
              hours a month.
            </p>
            <p>
              A read tier is the instances that serve reads. The shared primary, {fmtUsd(PRIMARY_MONTHLY)} a month, is
              the same in both setups and is counted in neither.
            </p>
            <p>
              Cost per million reads served divides a read tier&apos;s hourly cost by the reads it would serve in an
              hour at the rate of the last 10 seconds.
            </p>
          </section>
        </div>
      </footer>
    </>
  );
}

function CostTile({
  side,
  name,
  lines,
  total,
  hourly,
}: {
  side: SideKey;
  name: string;
  lines: CostLine[];
  total: number;
  hourly: number;
}) {
  return (
    <div className={`costTile ${side}`}>
      <h3>
        <span className="dot" aria-hidden="true" />
        {name}
      </h3>
      <p className="costTotal">
        {fmtUsd(total)}
        <span className="unit">a month</span>
      </p>
      <p className="prodConfig">{fmtUsdHourly(hourly)} an hour</p>
      <ul className="lines">
        {lines.map((l) => (
          <li key={l.item}>
            <span className="lineItem">
              {l.item}
              <span className="lineDetail">{l.detail}</span>
            </span>
            <span className="lineAmt">{fmtUsd(l.monthly)}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

function range(xs: number[]): [number, number] | null {
  let lo = Infinity;
  let hi = -Infinity;
  for (const x of xs) {
    if (!Number.isFinite(x)) continue;
    if (x < lo) lo = x;
    if (x > hi) hi = x;
  }
  return lo === Infinity ? null : [lo, hi];
}

function TableView({
  feed,
  now,
  names,
  perMillion,
  tierMonthly,
  staleOf,
}: {
  feed: LiveFeed;
  now: FeedNow;
  names: Record<SideKey, string>;
  perMillion: (k: SideKey) => number | null;
  tierMonthly: Record<SideKey, number>;
  staleOf: (k: SideKey) => (v: number) => Formatted;
}) {
  const stale = (k: SideKey, v: number) => {
    const f = staleOf(k)(v);
    return `${f.value} ${f.unit}`;
  };
  const staleSeries = (k: SideKey) => {
    const lag = feed.series[k].replica_lag_ms;
    if (lag && lag.some((v) => v !== null)) return lag.map((v) => (v === null ? NaN : v));
    return feed.series[k].stale_p99_ms.map((v) => Math.min(v, STALE_CAP_MS));
  };
  const rows: { name: string; cur: (k: SideKey) => string; rng: (k: SideKey) => string }[] = [
    {
      name: "Reads served, reads/s",
      cur: (k) => (now[k].readsPs === null ? "" : fmtInt(now[k].readsPs!)),
      rng: (k) => {
        const r = range(feed.series[k].reads_ps);
        return r ? `${fmtInt(r[0])} to ${fmtInt(r[1])}` : "";
      },
    },
    {
      name: "p99 read latency",
      cur: (k) => (now[k].p99Ms === null ? "" : fmtDurationText(now[k].p99Ms!)),
      rng: (k) => {
        const r = range(feed.series[k].p99_ms);
        return r ? `${fmtDurationText(r[0])} to ${fmtDurationText(r[1])}` : "";
      },
    },
    {
      name: "Errors",
      cur: (k) => (now[k].errorsPerMin === null ? "" : `${fmtInt(now[k].errorsPerMin!)} per min`),
      rng: (k) => {
        const r = range(feed.series[k].errors);
        return r ? `${fmtInt(r[0])} to ${fmtInt(r[1])} per second` : "";
      },
    },
    {
      name: "Behind the primary",
      cur: (k) => (now[k].staleMs === null ? "" : stale(k, now[k].staleMs!)),
      rng: (k) => {
        const r = range(staleSeries(k));
        return r ? `${stale(k, r[0])} to ${stale(k, r[1])}` : "";
      },
    },
    {
      name: "Cost per million reads served",
      cur: (k) => {
        const c = perMillion(k);
        return c === null ? "n/a" : fmtUsd(c);
      },
      rng: () => "",
    },
    { name: "Read-tier cost per month", cur: (k) => fmtUsd(tierMonthly[k]), rng: () => "" },
  ];
  return (
    <details className="tableView">
      <summary>Show these numbers as a table</summary>
      <div className="scroll">
        <table>
          <caption className="sr-only">Current values and the range over the last 5 minutes for each side</caption>
          <thead>
            <tr>
              <th scope="col">Metric</th>
              <th scope="col">{names.rds}, now</th>
              <th scope="col">Last 5 min</th>
              <th scope="col">{names.valkey}, now</th>
              <th scope="col">Last 5 min</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.name}>
                <th scope="row">{r.name}</th>
                <td>{r.cur("rds")}</td>
                <td>{r.rng("rds")}</td>
                <td>{r.cur("valkey")}</td>
                <td>{r.rng("valkey")}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </details>
  );
}

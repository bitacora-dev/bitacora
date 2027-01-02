import { useId, useMemo, type CSSProperties, type ReactNode } from "react";
import { containersShare, CONTAINERS_MINOR_SHARE, consumerLabel, hasFigures, middleEllipsis, type ConsumerRow, type ConsumerView } from "../cpuConsumers";
import { useTranslation } from "../i18n";
import type { Dictionary } from "../i18n/types";
import { formatAge, instantMillis } from "../relativeTime";
import { CPU_METER_TRANSITION_MS, severity } from "./CPUCorePanel";

// "Who is using the CPU" (ADR-0033): the processor panel's answer to the
// question its bars raise. It sits above the per-core rows because those
// say *that* the host is busy, and this says *who*.
//
// Every row is measured in cores, the unit the containers panel already
// uses, and every bar is drawn against the same ceiling: the host's online
// CPUs. So a bar is a share of the machine, the bars together match the
// total-load bar above them, and a consumer holding thirty of thirty-two
// cores looks exactly as full as the machine does.
//
// What this section never does:
// - recompute the hub's verdict. "stale" is drawn as old data with its time,
//   and a snapshot from a host whose clock runs ahead says so;
// - print a zero nobody measured: the three states without a snapshot are
//   sentences, not empty lists;
// - treat an id or a name as markup, a link or a path. They are customer
//   data and untrusted input, so they are React text children only;
// - offer any action on a consumer (ADR-0012).

interface Props {
  view: ConsumerView;
  // Sum of the containers' current CPU, from the containers panel's own
  // series, or null when the host reports none. It lets the section say in
  // words whether containers explain the load.
  containersCores: number | null;
  now?: number;
}

const timeFormat = (intlTag: string) => new Intl.DateTimeFormat(intlTag, { hour: "2-digit", minute: "2-digit", second: "2-digit" });

function meterWidth(cores: number, ceiling: number | null): string {
  if (ceiling === null || !(ceiling > 0)) return "0%";
  return `${Math.max(0, Math.min(1, cores / ceiling)) * 100}%`;
}

function rowName(t: Dictionary, row: ConsumerRow): { name: string; context: string; unnamed: boolean } {
  if (row.type === "other") return { name: t.cpuConsumersOther, context: t.cpuConsumersOtherHint, unnamed: false };
  if (row.type === "unattributed") return { name: t.cpuConsumersUnattributed, context: t.cpuConsumersUnattributedHint, unnamed: false };
  const consumer = row.consumer!;
  const label = consumerLabel(consumer);
  const kind = t.cpuConsumerKind(consumer.kind);
  if (consumer.residual) return { name: t.cpuConsumerResidual(label.name), context: t.cpuConsumerResidualHint, unnamed: false };
  if (label.unnamed) return { name: t.cpuConsumerUnnamedContainer, context: [label.name, kind].join(" · "), unnamed: true };
  return { name: label.name, context: label.parent === "" ? kind : `${kind} · ${label.parent}`, unnamed: false };
}

// ConsumerName cuts a name in the middle: the head shrinks behind an
// ellipsis, the tail always shows. A family of units shares its head and
// differs in its tail, so an end ellipsis would draw eight identical lines.
// Both parts are text children; the full id rides in the title.
export function ConsumerName({ name, title, className }: { name: string; title?: string; className: string }) {
  const [head, tail] = middleEllipsis(name);
  return <span className={`consumer-name ${className}`} title={title}>
    <span className="consumer-name-head">{head}</span>
    {tail !== "" && <span className="consumer-name-tail">{tail}</span>}
  </span>;
}

export default function CPUConsumersSection({ view, containersCores, now = Date.now() }: Props) {
  const { t, intlTag } = useTranslation();
  const headingID = useId();
  const cores = useMemo(() => new Intl.NumberFormat(intlTag, { minimumFractionDigits: 2, maximumFractionDigits: 2 }), [intlTag]);
  const share = useMemo(() => new Intl.NumberFormat(intlTag, { style: "percent", maximumFractionDigits: 0 }), [intlTag]);
  const clock = useMemo(() => timeFormat(intlTag), [intlTag]);
  const online = view.onlineCPUs === null ? null : String(view.onlineCPUs);
  const busy = view.hostBusyCores;
  // The ceiling every bar shares: the whole machine. Without online_cpus the
  // busy total is the next honest reference, never an invented capacity.
  const ceiling = view.onlineCPUs ?? busy;

  const endMillis = instantMillis(view.windowEnd);
  const clockAhead = view.state === "stale" && endMillis !== null && endMillis > now;
  const time = (value: string | null) => {
    const millis = instantMillis(value);
    return millis === null ? null : clock.format(millis);
  };
  const endTime = time(view.windowEnd);
  const startTime = time(view.windowStart);
  const age = clockAhead ? null : formatAge(view.windowEnd, intlTag, now);

  const header = <div className="cpu-consumers-head">
    <h3 id={headingID}>{t.cpuConsumersTitle}</h3>
    {busy !== null && view.distribution !== "idle" && <span className="cpu-consumers-busy">
      {online === null ? t.cpuConsumersBusy(cores.format(busy)) : t.cpuConsumersBusyOf(cores.format(busy), online)}
    </span>}
  </div>;

  const section = (body: ReactNode) => <section className={`cpu-consumers cpu-consumers--${view.state}`} aria-labelledby={headingID}>
    {header}
    {body}
  </section>;

  if (view.state === "not_declared") return section(<p className="cpu-consumers-message">{t.cpuConsumersNotDeclared}</p>);
  if (view.state === "unavailable") return section(<p className="cpu-consumers-message">{view.reason === null ? t.cpuConsumersUnavailableNoReason : t.cpuConsumersUnavailable(view.reason)}</p>);
  if (view.state === "no_data" || view.state !== "current" && view.state !== "stale") return section(<p className="cpu-consumers-message">{t.cpuConsumersNoData(view.intervalSeconds)}</p>);

  const staleNote = view.state === "stale" && endTime !== null && <p className="cpu-consumers-stale">
    {clockAhead ? t.cpuConsumersClockAhead(endTime) : t.cpuConsumersStale(endTime, age ?? "")}
  </p>;

  // A snapshot with no usable figure is no data, not an idle host: nobody
  // measured that zero.
  if (!hasFigures(view)) return section(<>
    {staleNote}
    <p className="cpu-consumers-message">{t.cpuConsumersNoFigures}</p>
  </>);

  const top = view.rows.find((row) => row.type === "consumer") ?? null;
  const topShare = top !== null && busy !== null && busy > 0 ? top.cores / busy : null;
  // Only against a current snapshot: an old one compared with the
  // containers' live figures would join two different moments.
  const containers = view.distribution === "idle" || view.state !== "current" ? null : containersShare(containersCores, busy);

  return section(<>
    {/* Said first and in words, in gold: an old snapshot must never be read
        as the current load, and colour alone would not say it. */}
    {staleNote}

    {/* The machine as one strip: each consumer a segment of its share of
        the online CPUs, in list order, the remainders in the neutral fill.
        Eight runner segments filling it say "a family took the host"
        before any name is read. Decoration only: every figure is in the
        rows below, in words. */}
    {view.distribution !== "idle" && ceiling !== null && ceiling > 0 && <div className="consumer-stack" aria-hidden="true">
      {view.rows.map((row) => <span
        key={row.key}
        className={`consumer-stack-segment consumer-stack-segment--${row.type}`}
        style={{ width: meterWidth(row.cores, ceiling) }}
      />)}
    </div>}

    {view.distribution === "idle" ? (
      <p className="cpu-consumers-idle">{t.cpuConsumersIdle(cores.format(busy ?? view.rows.reduce((total, row) => total + row.cores, 0)), online)}</p>
    ) : (
      <ol className="consumer-rows" aria-label={t.cpuConsumersListLabel}>
        {view.rows.map((row) => {
          const { name, context, unnamed } = rowName(t, row);
          const value = t.cpuConsumerCores(cores.format(row.cores));
          const dominant = row === top && view.distribution === "dominant";
          const tone = row.type === "consumer" && view.onlineCPUs !== null ? severity(row.cores / view.onlineCPUs) : "low";
          const meter = <span
            className={`cpu-meter consumer-meter cpu-meter--${tone}${row.type === "consumer" ? "" : " consumer-meter--remainder"}${row.cores > 0 ? " consumer-meter--nonzero" : ""}`}
            role="img"
            aria-label={t.cpuConsumerMeterLabel(name, cores.format(row.cores), online)}
          >
            <span className="cpu-meter-fill" style={{ width: meterWidth(row.cores, ceiling), transitionDuration: `${CPU_METER_TRANSITION_MS}ms` } as CSSProperties} />
          </span>;
          const lines = <>
            <span className="consumer-row-line">
              {row.type === "consumer" && !unnamed
                ? <ConsumerName className="consumer-row-name" name={name} title={row.consumer?.id} />
                : <span className={`consumer-row-name${unnamed ? " consumer-row-name--unnamed" : ""}`} title={row.consumer?.id}>{name}</span>}
              <strong className="consumer-row-value">{value}</strong>
            </span>
            <span className="consumer-row-line consumer-row-line--meta">
              {meter}
              <span className="consumer-row-context">{context}</span>
            </span>
            {dominant && topShare !== null && <span className="consumer-row-share">{t.cpuConsumersDominant(share.format(topShare))}</span>}
          </>;

          if (row.consumer === null) return <li className={`consumer-row consumer-row--${row.type}`} key={row.key}>{lines}</li>;

          const consumer = row.consumer;
          return <li className={`consumer-row consumer-row--consumer${dominant ? " consumer-row--dominant" : ""}`} key={row.key}>
            {/* A whole-row disclosure, like events and jobs: the name is cut
                to one line, and the full id is one tap away on a phone,
                where a title tooltip does not exist. */}
            <details>
              <summary>{lines}</summary>
              <dl className="consumer-row-detail">
                <div><dt>{t.cpuConsumerDetailID}</dt><dd><code className="consumer-row-id">{consumer.id}</code></dd></div>
                <div><dt>{t.cpuConsumerDetailKind}</dt><dd>{t.cpuConsumerKind(consumer.kind)}</dd></div>
                <div><dt>{t.cpuConsumerDetailSplit}</dt><dd>{t.cpuConsumerDetailSplitValue(cores.format(consumer.user_cores), cores.format(consumer.system_cores))}</dd></div>
                {consumer.uid !== undefined && <div><dt>{t.cpuConsumerDetailUser}</dt><dd>{consumer.uid}</dd></div>}
                {consumer.container_id !== undefined && <div><dt>{t.cpuConsumerDetailContainer}</dt><dd><code>{consumer.container_id}</code></dd></div>}
              </dl>
            </details>
          </li>;
        })}
      </ol>
    )}

    {view.distribution === "spread" && top !== null && <p className="cpu-consumers-note">{t.cpuConsumersSpread(cores.format(top.cores))}</p>}
    {containers !== null && busy !== null && containersCores !== null && <p className="cpu-consumers-note cpu-consumers-containers">
      {containers <= CONTAINERS_MINOR_SHARE
        ? t.cpuConsumersContainersMinor(cores.format(containersCores), cores.format(busy))
        : t.cpuConsumersContainersShare(cores.format(containersCores), cores.format(busy))}
    </p>}
    {view.coverage === "truncated" && <p className="cpu-consumers-note cpu-consumers-coverage">{t.cpuConsumersTruncated(t.cpuConsumersCoverageReason(view.coverageReason ?? "cgroup_limit"))}</p>}
    {view.coverage === "partial" && <p className="cpu-consumers-note cpu-consumers-coverage">{t.cpuConsumersCoveragePartial(t.cpuConsumersCoverageReason(view.coverageReason ?? ""))}</p>}

    {startTime !== null && endTime !== null && <p className="cpu-consumers-window">
      {t.cpuConsumersWindow(startTime, endTime)}
      {age !== null && view.state === "current" && <> · {age}</>}
    </p>}
  </>);
}

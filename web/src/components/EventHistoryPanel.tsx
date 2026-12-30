import type { BitacoraEvent } from "../api";
import { HubRequestError } from "../api";
import { useTranslation } from "../i18n";
import type { LogRefTarget } from "../logrefs";
import EventsList from "./EventsList";

export const HISTORY_PAGE_SIZE = 50;

// What is wrong with a from/to pair, before asking the hub anything:
// "invalid" when a field is empty or not a date, "reversed" when "to" is not
// strictly after "from" (the hub answers 400 to both).
export type HistoryRangeProblem = "invalid" | "reversed";

export function historyRangeProblem(from: string, to: string): HistoryRangeProblem | null {
  const start = from === "" ? Number.NaN : new Date(from).getTime();
  const end = to === "" ? Number.NaN : new Date(to).getTime();
  if (Number.isNaN(start) || Number.isNaN(end)) return "invalid";
  return end > start ? null : "reversed";
}

// A request that failed. Only the status is kept: an error's message can
// carry the request URL and with it the host id, and the hub's body is an
// untranslated diagnostic.
export interface HistoryFailure {
  status: number | null;
}

export function historyFailureFrom(err: unknown): HistoryFailure {
  return { status: err instanceof HubRequestError ? err.status : null };
}

interface Props {
  from: string;
  to: string;
  severity: BitacoraEvent["severity"] | "";
  type: string;
  rangeProblem: HistoryRangeProblem | null;
  failure: HistoryFailure | null;
  events: BitacoraEvent[];
  total: number;
  offset: number;
  onFromChange: (value: string) => void;
  onToChange: (value: string) => void;
  onSeverityChange: (value: BitacoraEvent["severity"] | "") => void;
  onTypeChange: (value: string) => void;
  onPrevious: () => void;
  onNext: () => void;
  onShowLogs: (event: BitacoraEvent, target: LogRefTarget) => void;
}

// EventHistoryPanel renders the explicit-range event history. It tells three
// outcomes apart that used to look alike: a range the hub would reject
// (explained inline, nothing requested), a request that failed (a failure,
// never the empty state) and a range that really holds no events.
export default function EventHistoryPanel(props: Props) {
  const { t } = useTranslation();
  const { from, to, severity, type, rangeProblem, failure, events, total, offset } = props;
  const rangeMessage = rangeProblem === "invalid" ? t.eventsRangeInvalid : rangeProblem === "reversed" ? t.eventsRangeReversed : null;
  const rangeMessageID = "events-history-range-problem";
  const fieldProps = rangeMessage === null ? {} : { "aria-invalid": true, "aria-describedby": rangeMessageID };

  return <article className="control-panel events-history-panel">
    <div className="panel-title-row"><h2>{t.eventsHistoryHeading}</h2></div>
    <p>{t.eventsHistoryIntro}</p>
    <p className="events-retention-notice">{t.eventsRetentionNotice}</p>
    <div className="events-history-filters">
      <label>{t.eventsFromLabel}<input type="datetime-local" value={from} onChange={(e) => props.onFromChange(e.target.value)} {...fieldProps} /></label>
      <label>{t.eventsToLabel}<input type="datetime-local" value={to} onChange={(e) => props.onToChange(e.target.value)} {...fieldProps} /></label>
      <label>{t.eventsSeverityLabel}<select value={severity} onChange={(e) => props.onSeverityChange(e.target.value as BitacoraEvent["severity"] | "")}><option value="">{t.eventsAnySeverity}</option>{Object.entries(t.severity).map(([value, label]) => <option key={value} value={value}>{label}</option>)}</select></label>
      <label>{t.eventsTypeLabel}<input value={type} onChange={(e) => props.onTypeChange(e.target.value)} /></label>
      {rangeMessage !== null && <p className="events-history-range-problem" id={rangeMessageID} role="alert">{rangeMessage}</p>}
    </div>
    {rangeMessage !== null ? null : failure !== null ? (
      <div className="error-panel events-history-failure" role="alert">
        <h3>{t.eventsHistoryFailedHeading}</h3>
        <p>{t.eventsHistoryFailedBody(failure.status)}</p>
      </div>
    ) : <>
      <EventsList events={events} emptyHeading={t.eventsHistoryEmptyHeading} emptyBody={t.eventsHistoryEmptyBody} onShowLogs={props.onShowLogs} />
      <div className="events-history-pagination">
        <button type="button" className="link-button" disabled={offset === 0} onClick={props.onPrevious}>{t.eventsPreviousPage}</button>
        <span>{t.eventsPage(total === 0 ? 0 : offset + 1, Math.min(offset + events.length, total), total)}</span>
        <button type="button" className="link-button" disabled={offset + events.length >= total} onClick={props.onNext}>{t.eventsNextPage}</button>
      </div>
    </>}
  </article>;
}

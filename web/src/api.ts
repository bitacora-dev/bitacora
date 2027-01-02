// Types mirror internal/hubapi.Summary exactly. Keep them in sync by hand;
// the shape is intentionally small enough that a generator would be noise.
// A field the hub sends and this file omits is dropped silently, with no
// compile error to catch it — declare what arrives even before it is rendered.

// Go's `omitempty` does not apply to time.Time, so a timestamp the producer
// never set arrives as the zero instant rather than being absent.
const ZERO_INSTANT_PREFIX = "0001-01-01";

export function hasInstant(value: string | null | undefined): value is string {
  return typeof value === "string" && value !== "" && !value.startsWith(ZERO_INSTANT_PREFIX);
}

export interface SeriesPoint {
  ts: string;
  value: number;
}

export interface CPUSeries {
  cpu: string;
  points: SeriesPoint[];
}

export interface TemperatureSeries {
  chip: string;
  sensor: string;
  points: SeriesPoint[];
}

// SensorSeries mirrors hubapi.SensorSeries: one non-CPU hwmon sensor (a
// board, chipset, NVMe or NIC temperature, or a fan in rpm). `device` is the
// kernel device behind the chip and is "" for a virtual chip without one; it
// tells apart two drives that both report chip "nvme" and sensor "composite".
export interface SensorSeries {
  chip: string;
  device: string;
  sensor: string;
  points: SeriesPoint[];
}

// PublicSurface mirrors hubapi.PublicSurface: the signals the public_surface
// collector reports on internet-facing hosts.
//
// Read every field as "a series that may be empty", never as a number that
// may be zero. The collector only runs where the operator declared the host
// publicly exposed, so an empty series is the ordinary state, and drawing it
// as 0 would claim nobody is knocking — a reassurance nothing here supports.
export interface PublicSurface {
  // Cumulative failed-login count in the current auth log. It drops back on
  // logrotate, so it is context rather than an answer.
  ssh_failed_logins_total: SeriesPoint[];
  // The same counter differentiated by the hub: how fast attempts arrive.
  // This is what answers "am I being attacked right now".
  ssh_failed_logins_per_minute: SeriesPoint[];
  fail2ban_jails_total: SeriesPoint[];
  fail2ban_banned_total: SeriesPoint[];
  firewall_rules_total: SeriesPoint[];
  ovh_traffic_used_ratio: SeriesPoint[];
}

// ContainerSeries mirrors hubapi.ContainerSeries: one Docker container's own
// series, never flattened into a shared list. cpu_cores_used is already a rate
// in fractions of one logical CPU (0.5 = half a core), differentiated by the
// hub inside this container's series; the frontend must not differentiate it
// again, and must not sum raw counters of its own.
//
// Fewer points means the container was not running, not that it was idle.
export interface ContainerSeries {
  container_id: string;
  container_name: string;
  cpu_cores_used: SeriesPoint[];
  memory_bytes: SeriesPoint[];
}

// ContainerState is Docker's own lifecycle vocabulary, as the agent reads
// it from docker-socket-proxy and puts it in the "docker_container"
// inventory's `state` attr.
//
// The union stays open on purpose: a newer Docker can report a state this
// build has no word for, and the panel has to print it rather than
// silently reclassify it as something it recognises.
export type ContainerState = "created" | "running" | "paused" | "restarting" | "removing" | "exited" | "dead" | (string & {});

// ContainerHealth only exists for an image that declares a healthcheck.
// Its absence is "this image has no healthcheck", which is not the same
// claim as "healthy" and must never be drawn as one.
export type ContainerHealth = "starting" | "healthy" | "unhealthy" | (string & {});
// VMSeries mirrors hubapi.VMSeries: one libvirt domain's own CPU series,
// already differentiated per domain by the hub (ADR-0015).
//
// cpu_cores_used is a rate in fractions of one logical CPU, the same unit
// ContainerSeries uses — not a percentage. The percentage the panel shows is
// this value against the domain's vCPU count, which arrives in the `vm`
// Inventory rather than here.
//
// Only running domains appear. A shut-off VM has no series at all and is
// listed from the inventory alone, which is why the panel joins the two
// instead of rendering either on its own.
export interface VMSeries {
  uuid: string;
  name: string;
  cpu_cores_used: SeriesPoint[];
}

export interface EventSubject {
  kind: string;
  name: string;
  pid?: number;
}

// LogRef mirrors schema.LogRef: the log block and zero-based line an Event was
// derived from. logstore names each durable line "<block_id>:<line>", so a ref
// resolves to a single entry id without a second lookup.
export interface LogRef {
  block_id: string;
  line: number;
}

// JobLogRef mirrors schema.JobLogRef: the inclusive line range a Job's run
// produced inside one durable block.
export interface JobLogRef {
  block_id: string;
  from: number;
  to: number;
}

export interface BitacoraEvent {
  id: string;
  ts: string;
  // Go serializes time.Time even under `omitempty`, so an event the hub never
  // stamped arrives as the zero instant. Read it through hasInstant.
  ts_received?: string;
  host_id: string;
  source: string;
  type: string;
  severity: "debug" | "info" | "notice" | "warn" | "error" | "critical";
  title: string;
  subject?: EventSubject;
  attrs?: Record<string, unknown>;
  fingerprint?: string;
  log_refs?: LogRef[];
  schema?: number;
}

export interface DiskIOSeries {
  device: string;
  read_bytes_per_second: SeriesPoint[];
  written_bytes_per_second: SeriesPoint[];
}

export interface Summary {
  host_id: string;
  generated_at: string;
  window_secs: number;
  cpu: SeriesPoint[];
  cpu_cores: CPUSeries[];
  temperatures: TemperatureSeries[];
  // Optional so a hub predating the hwmon fan/sensor series still renders:
  // absent and empty both mean "no such sensor", never a zero reading.
  sensor_temperatures?: SensorSeries[];
  fans?: SensorSeries[];
  memory: SeriesPoint[];
  memory_total_bytes: SeriesPoint[];
  memory_available_bytes: SeriesPoint[];
  memory_used_bytes: SeriesPoint[];
  memory_swap_total_bytes: SeriesPoint[];
  memory_swap_free_bytes: SeriesPoint[];
  network_rx_bytes_per_second: SeriesPoint[];
  network_tx_bytes_per_second: SeriesPoint[];
  // Host-wide disk throughput over the physical devices the agent reports.
  // An empty series is "not reported", never an idle disk.
  disk_read_bytes_per_second: SeriesPoint[];
  disk_written_bytes_per_second: SeriesPoint[];
  disk_io: DiskIOSeries[];
  uptime_seconds: SeriesPoint[];
  load_average_1m: SeriesPoint[];
  load_average_5m: SeriesPoint[];
  load_average_15m: SeriesPoint[];
  // Reclaimable cache (Buffers + Cached - Shmem + SReclaimable), tmpfs and
  // shared memory, and the ZFS ARC size (only on hosts with ZFS).
  memory_cache_bytes: SeriesPoint[];
  memory_shmem_bytes: SeriesPoint[];
  memory_zfs_arc_bytes: SeriesPoint[];
  public_surface: PublicSurface;
  containers: ContainerSeries[];
  vms: VMSeries[];
  events: BitacoraEvent[];
  jobs: Job[];
  // The hub's ADR-0030 evaluation of the host's declared jobs, most urgent
  // first. Empty (or absent, from an older hub) means the host declares no
  // scheduled job: the panel is then not drawn at all. The UI renders this
  // verdict and never recomputes lateness itself.
  scheduled_jobs?: ScheduledJobEvaluation[];
  // The Unraid User Scripts source (ADR-0034 section 4): which of its
  // states the host is in. The scripts themselves are in scheduled_jobs with
  // source "unraid_user_scripts". Absent from an older hub.
  unraid_user_scripts?: UnraidUserScriptsSummary;
  // Discovered systemd services visible by default (ADR-0031). Not rendered
  // yet; typed so the contract is explicit.
  services?: ServiceSummary[];
  runners?: RunnerSummary[];
  // Collectors the agent stopped while running (ADR-0007: disabled after
  // the third consecutive timeout) that have not reported or recovered
  // since. Absent from an older hub, which reads as "no known stop".
  collector_stops?: CollectorStop[];
  // Who consumed the CPU over the last window (ADR-0033): the hub's state
  // plus, with a snapshot, at most three consumers and the other and
  // unattributed remainders. Absent from a hub older than ADR-0033.
  cpu_consumers?: CPUConsumersSummary;
}

// The states of CPUConsumersSummary, in the order the hub decides them
// (internal/hubapi/cpu_consumers.go). The panel renders the hub's verdict
// and never recomputes freshness itself.
export type CPUConsumersState = "not_declared" | "unavailable" | "no_data" | "stale" | "current";

// The kinds ADR-0033 section 2 closes the list to. A kind this build does
// not know is still printed verbatim, so the type stays open.
export type CPUConsumerKind = "systemd_unit" | "systemd_slice" | "user_slice" | "container" | "vm" | "cgroup" | (string & {});

// One row of the extract. Figures are cores (fractions of one logical
// CPU), never percentages. id is a cgroup path and customer data: render it
// as text only, never as HTML, a link or a path.
export interface CPUConsumer {
  id: string;
  kind: CPUConsumerKind;
  residual?: boolean;
  uid?: string;
  user_name?: string;
  container_id?: string;
  container_name?: string;
  cores: number;
  user_cores: number;
  system_cores: number;
}

// The fixed-size cpu_consumers extract of GET /v1/summary. The header fields
// are present only in states stale and current; without a snapshot nothing
// is sent instead of zeros. host_busy_cores = sum(top.cores) + other_cores +
// unattributed_cores.
export interface CPUConsumersSummary {
  state: CPUConsumersState;
  reason?: string;
  interval_seconds: number;
  reported_at?: string;
  window_start?: string;
  window_end?: string;
  online_cpus?: number;
  host_busy_cores?: number;
  other_cores?: number;
  unattributed_cores?: number;
  coverage?: string;
  coverage_reason?: string;
  top: CPUConsumer[];
}

// CollectorStop names a collector whose reading the agent stopped, and
// since when. The agent retries it after a cool-down (ADR-0036); retry_at is
// the next retry it announced, absent from agents that do not retry. An
// agent restart always resumes it.
export interface CollectorStop {
  collector: string;
  since: string;
  reason?: string;
  retry_at?: string;
}

// event_triggered and not_evaluated come from the Unraid User Scripts source
// (ADR-0034): a script started by an array event is never late, and a script
// whose schedule the hub cannot understand, or could not read, is not judged.
export type ScheduledJobState = "on_time" | "overdue" | "never_run" | "undeclared" | "running" | "timer_inactive" | "event_triggered" | "not_evaluated";

// How the User Scripts plugin schedules a script (ADR-0034).
export type UserScriptScheduleKind = "cron" | "hourly" | "daily" | "weekly" | "monthly" | "array_start" | "array_stop" | "first_array_start" | "disabled" | "manual_only";

export type UnraidUserScriptsState = "not_applicable" | "plugin_not_installed" | "no_scripts" | "degraded" | "not_reported" | "current";

// Why the User Scripts source is degraded: the agent's read failure or the
// snapshot leaving entries out.
export type UnraidUserScriptsDegradation = "scripts_dir_missing" | "scripts_dir_unreadable" | "id_collision" | "invalid_id" | "too_many_scripts";

export interface UnraidUserScriptsSummary {
  state: UnraidUserScriptsState;
  degraded?: UnraidUserScriptsDegradation[];
  // The scripts shown come from a snapshot that is no longer current: none
  // of them is judged late.
  stale?: boolean;
  reported_at?: string;
  scripts?: number;
}

export interface ScheduledJobEvaluation {
  job: string;
  state: ScheduledJobState;
  // The declared cadence and margin, in seconds. Absent for an undeclared job.
  every_seconds?: number;
  grace_seconds?: number;
  // Start of the most recent known run of any status, and how it ended. Absent
  // when no run is known.
  last_started_at?: string;
  last_status?: Job["status"];
  // The trigger of that run, when the hub has it (ADR-0034). Absent from an
  // older hub.
  last_trigger?: string;
  // last_started_at + every: an estimate from the declared cadence, not a
  // datum from any scheduler.
  next_expected_at?: string;
  // Age of the absence measured from next_expected_at; only on overdue.
  overdue_seconds?: number;
  // ADR-0031: "systemd" when a discovered timer triggers the job (even if it
  // is also declared), "declared" otherwise. Absent from an older hub.
  // "unraid_user_scripts" for a script of the Unraid plugin (ADR-0034).
  source?: "systemd" | "declared" | "unraid_user_scripts";
  // The timer's calendar/monotonic expression, as text.
  schedule?: string;
  // Only on running: when the service started its current run.
  running_since?: string;
  last_finished_at?: string;
  // The systemd Result of the service (e.g. "success", "exit-code").
  last_result?: string;
  last_exit_status?: number;
  // Whether the hub shows the job by default; always true for declared jobs.
  visible?: boolean;
  origin?: string;
  // The systemd inventory is older than the hub accepts as current.
  stale?: boolean;
  // Unraid User Scripts only (ADR-0034). The name and description are
  // sanitised plain text from the host; render them as text, never as HTML.
  name?: string;
  description?: string;
  schedule_kind?: UserScriptScheduleKind;
  // The script folder could not be read safely.
  unreadable?: boolean;
  // The plugin's schedule file could not be read, so the schedule is unknown.
  schedule_unreadable?: boolean;
  // A running marker the agent could not confirm with a live process.
  running_unverified?: boolean;
  // The plugin's own skip rules, as the script's header declares them.
  requires_array_started?: boolean;
  skips_during_parity?: boolean;
  foreground_only?: boolean;
}

// A discovered systemd service (ADR-0031), as the summary lists it.
export interface ServiceSummary {
  unit: string;
  description?: string;
  active_state: string;
  sub_state: string;
  active_since?: string;
  // Only when active_state is "failed".
  last_result?: string;
  origin: string;
  visible: boolean;
  stale: boolean;
}

export interface RunnerSummary {
  unit: string; id: string; name: string; scope: string; service_state: string; sub_state: string;
  status: "busy" | "idle" | "down" | "unknown"; busy_since?: string; active_since?: string;
  origin: string; visible: boolean; stale: boolean;
}

export interface Job {
  id: string;
  job_name: string;
  host_id: string;
  started_at: string;
  // Absent while the run is going and, for "unknown", when its end was not
  // observed; an older hub sends the zero instant. Read it through hasInstant.
  finished_at?: string;
  // The end time is an estimate, not an observed end (ADR-0034).
  finished_at_approximate?: boolean;
  // Absent when zero or when the end is unknown; only meaningful with an end.
  duration_seconds?: number;
  // "unknown" (ADR-0034): the run finished but its source does not record
  // whether it succeeded. It is neither a success nor a failure.
  status: "success" | "warning" | "failed" | "timeout" | "killed" | "running" | "unknown";
  // Absent when no exit code was observed (always for "unknown"); never read
  // a missing exit code as 0.
  exit_code?: number | null;
  signal?: string;
  stats?: Record<string, unknown>;
  peer_host_id?: string;
  // What started this run — "systemd-timer", "systemd-path" or
  // "unraid-user-scripts" (ADR-0034).
  trigger?: string;
  // When the trigger is due again. Absent runs arrive as the zero instant, so
  // read it through hasInstant.
  next_expected?: string;
  log_refs?: JobLogRef[];
  schema?: number;
}

// The trigger of every run the Unraid "User Scripts" discovery source emits
// (ADR-0034).
export const UNRAID_USER_SCRIPTS_TRIGGER = "unraid-user-scripts";

// A run aborted by hand from the Unraid plugin: recorded as killed but, by
// owner answer 8 of ADR-0034, not a problem for any attention counter.
export function isManualAbortFromDiscovery(job: Pick<Job, "status" | "trigger">): boolean {
  return job.status === "killed" && job.trigger === UNRAID_USER_SCRIPTS_TRIGGER;
}

export interface EventHistory {
  host_id: string;
  from: string;
  to: string;
  limit: number;
  offset: number;
  total: number;
  events: BitacoraEvent[];
}

export interface EventHistoryQuery {
  from: string;
  to: string;
  severity?: BitacoraEvent["severity"] | "";
  type?: string;
  limit: number;
  offset: number;
}

export interface LogEntry {
  id: string;
  ts: string;
  host_id: string;
  source: string;
  unit?: string;
  message: string;
}

export interface LogHistory {
  host_id: string;
  from: string;
  to: string;
  limit: number;
  offset: number;
  total: number;
  entries: LogEntry[];
}

export interface LogHistoryQuery {
  from: string;
  to: string;
  text?: string;
  source?: string;
  unit?: string;
  // A single durable block id, as carried by an Event's or a Job's log_refs.
  block?: string;
  limit: number;
  offset: number;
}

export interface InventoryItem {
  id: string;
  name: string;
  attrs: Record<string, string>;
}

export interface Inventory {
  host_id: string;
  kind: string;
  reported_at: string;
  schema: number;
  // Header attributes, sent only for measurement inventories such as
  // cpu_consumers (ADR-0033). Values are strings, like item attrs.
  attrs?: Record<string, string>;
  items: InventoryItem[];
}

export type PackageOperation = "REFRESH_PACKAGE_CACHE" | "APPLY_PENDING_PACKAGE_UPDATES";

export interface ActionToken {
  request_id: string;
  action_token: string;
  expires_at: string;
}

export interface JobOutputLine {
  job_id: string;
  sequence: number;
  ts: string;
  stream: string;
  message: string;
}

export interface JobPoll {
  job: Job;
  lines: JobOutputLine[];
  next_after: number;
  complete: boolean;
}

const TOKEN_KEY = "bitacora_device_token";

export function getDeviceToken(): string | null {
  return localStorage.getItem(TOKEN_KEY);
}

export function setDeviceToken(token: string): void {
  localStorage.setItem(TOKEN_KEY, token);
}

export interface PairResponse {
  code: string;
  expires_at: string;
  pair_path: string;
}

export async function fetchSummary(hostID: string, windowStr = "15m"): Promise<Summary> {
  const url = `/v1/summary?host_id=${encodeURIComponent(hostID)}&window=${encodeURIComponent(windowStr)}`;
  const token = getDeviceToken();
  const res = await fetch(url, {
    headers: token ? { Authorization: `Bearer ${token}` } : undefined,
  });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`GET ${url} -> ${res.status}: ${body}`);
  }
  return res.json();
}

// HubRequestError is an answer from the hub that was not a success. Its
// message carries the status only: the request URL holds the host id and the
// response body is the hub's untranslated diagnostic, and neither belongs in
// a message the panel may print.
export class HubRequestError extends Error {
  readonly status: number;
  readonly body: string;

  constructor(status: number, body: string) {
    super(`hub answered ${status}`);
    this.name = "HubRequestError";
    this.status = status;
    this.body = body;
  }
}

export async function fetchEventHistory(hostID: string, query: EventHistoryQuery): Promise<EventHistory> {
  const params = new URLSearchParams({ host_id: hostID, from: query.from, to: query.to });
  if (query.severity) params.set("severity", query.severity);
  if (query.type) params.set("type", query.type);
  params.set("limit", String(query.limit));
  params.set("offset", String(query.offset));
  const url = `/v1/events?${params}`;
  const token = getDeviceToken();
  const res = await fetch(url, { headers: token ? { Authorization: `Bearer ${token}` } : undefined });
  if (!res.ok) throw new HubRequestError(res.status, await res.text());
  return res.json();
}

export async function fetchLogHistory(hostID: string, query: LogHistoryQuery): Promise<LogHistory> {
  const params = new URLSearchParams({ host_id: hostID, from: query.from, to: query.to, limit: String(query.limit), offset: String(query.offset) });
  if (query.text) params.set("text", query.text);
  if (query.source) params.set("source", query.source);
  if (query.unit) params.set("unit", query.unit);
  if (query.block) params.set("block", query.block);
  const url = `/v1/logs?${params}`;
  const token = getDeviceToken();
  const res = await fetch(url, { headers: token ? { Authorization: `Bearer ${token}` } : undefined });
  if (!res.ok) throw new Error(`GET ${url} -> ${res.status}: ${await res.text()}`);
  return res.json();
}

// Returns null when a collector has not reported this inventory kind yet.
// Missing optional inventory is a normal capability state, not a hub error.
export async function fetchInventory(hostID: string, kind: string): Promise<Inventory | null> {
  const url = `/v1/inventory?host_id=${encodeURIComponent(hostID)}&kind=${encodeURIComponent(kind)}`;
  const token = getDeviceToken();
  const res = await fetch(url, {
    headers: token ? { Authorization: `Bearer ${token}` } : undefined,
  });
  if (res.status === 404) return null;
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`GET ${url} -> ${res.status}: ${body}`);
  }
  return res.json();
}

export async function fetchUnitVisibility(hostID: string): Promise<Record<string, boolean>> {
  const token = getDeviceToken();
  const response = await fetch(`/v1/unit-visibility?${new URLSearchParams({host_id: hostID})}`, {headers: token ? {Authorization: `Bearer ${token}`} : undefined});
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  return response.json();
}

// Writes need the signed-in session (the cookie): device tokens are read-only.
export async function setUnitVisibility(hostID: string, unit: string, visible: boolean | null): Promise<void> {
  const response = await fetch(`/v1/unit-visibility?${new URLSearchParams({host_id: hostID, unit})}`, {
    method: visible === null ? "DELETE" : "PUT",
    headers: visible === null ? undefined : {"Content-Type": "application/json"},
    ...(visible === null ? {} : {body: JSON.stringify({visible})}),
  });
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
}

async function actionRequest<T>(path: string, body?: Record<string, string>): Promise<T> {
  const token = getDeviceToken();
  const res = await fetch(path, {
    method: body ? "POST" : "GET",
    headers: {
      ...(body ? { "Content-Type": "application/json" } : {}),
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
    },
    ...(body ? { body: JSON.stringify(body) } : {}),
  });
  if (!res.ok) throw new Error(`${res.status}: ${await res.text()}`);
  return res.json();
}

export async function fetchActionAvailability(hostID: string): Promise<boolean> {
  try {
    await actionRequest(`/v1/actions/package-operations?host_id=${encodeURIComponent(hostID)}`);
    return true;
  } catch {
    return false;
  }
}

export function issueActionToken(hostID: string, operation: PackageOperation): Promise<ActionToken> {
  return actionRequest("/v1/actions/package-operations/token", { host_id: hostID, operation });
}

export function confirmAction(hostID: string, operation: PackageOperation, issued: ActionToken): Promise<{ status: string }> {
  return actionRequest("/v1/actions/package-operations/confirm", {
    host_id: hostID,
    operation,
    request_id: issued.request_id,
    action_token: issued.action_token,
  });
}

export function fetchPackageOrderStatus(hostID: string, requestID: string): Promise<{ state: "queued" | "picked" | "expired"; created_at: string; expires_at: string; picked_at?: string }> {
  return actionRequest(`/v1/actions/package-operations/status?host_id=${encodeURIComponent(hostID)}&request_id=${encodeURIComponent(requestID)}`);
}

export function fetchJob(hostID: string, jobID: string, after: number): Promise<JobPoll> {
  return actionRequest(`/v1/jobs/${encodeURIComponent(jobID)}?host_id=${encodeURIComponent(hostID)}&after=${after}`);
}

// POST /v1/enrollments (ADR-0027, ADR-0032). The code is readable only here:
// the hub keeps its hash. agent_kit_available is absent on a hub older than
// ADR-0032, which is not the same fact as false — see kitState.
export interface CreateEnrollmentResponse {
  code: string;
  label?: string;
  host_id?: string;
  expires_at: string;
  enroll_command: string;
  agent_kit_available?: boolean;
}

export interface Host {
  revoked?: boolean;
  status?: string;
  id: string;
  name?: string;
  hostname?: string;
  agent_version?: string;
  last_seen_at?: string;
  // When the host's current ingest credential was issued, and when it last
  // authenticated. Absent for a host with no credential.
  created_at?: string;
  token_last_seen_at?: string;
}

export interface FleetHost extends Host {
  reporting: "reporting" | "stale" | "unknown";
  sample_at?: string;
  cpu_percent?: number;
  memory_percent?: number;
  storage_percent?: number;
  network_in?: number;
  network_out?: number;
  uptime_seconds?: number;
  os?: string;
  updates?: number;
  jobs_attention?: number;
  failed_services?: number;
  disks_attention?: number;
  events_attention?: number;
}

export async function fetchFleet(): Promise<FleetHost[]> {
  const token = getDeviceToken();
  const res = await fetch("/v1/fleet", { headers: token ? { Authorization: `Bearer ${token}` } : undefined });
  if (!res.ok) throw new Error(`GET /v1/fleet -> ${res.status}`);
  const hosts: unknown = await res.json();
  return Array.isArray(hosts) ? hosts : [];
}

export async function fetchHosts(): Promise<Host[]> {
  const token = getDeviceToken();
  const res = await fetch("/v1/hosts", {
    headers: token ? { Authorization: `Bearer ${token}` } : undefined,
  });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`GET /v1/hosts -> ${res.status}: ${body}`);
  }
  const hosts: unknown = await res.json();
  return Array.isArray(hosts) ? hosts : [];
}

// Mints a single-use enrollment code for a new server. It replaces handing
// out the permanent ingest token: the installer redeems the code on the new
// machine, and the token never reaches this browser.
// It needs the signed-in session (the cookie): device tokens are read-only.
//
// With hostID the code is issued for that existing server: redeeming it
// replaces the server's credential and revokes the previous ones. Without it
// the code can only create a server that does not exist yet.
export async function createEnrollment(name?: string, hostID?: string): Promise<CreateEnrollmentResponse> {
  const res = await fetch("/v1/enrollments", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...(name ? { name } : {}), ...(hostID ? { host_id: hostID } : {}) }),
  });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`POST /v1/enrollments -> ${res.status}: ${body}`);
  }
  return res.json();
}

// Both pairing calls need the signed-in session (the cookie); the hub refuses
// them otherwise, including for the very first device.
export async function startPairing(): Promise<PairResponse> {
  const res = await fetch("/v1/devices/pair", { method: "POST" });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`POST /v1/devices/pair -> ${res.status}: ${body}`);
  }
  return res.json();
}

export async function claimPairing(code: string, label = ""): Promise<{ token: string }> {
  const res = await fetch("/v1/devices/claim", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code, label }),
  });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`POST /v1/devices/claim -> ${res.status}: ${body}`);
  }
  return res.json();
}

// A paired device as GET /v1/devices reports it. Token material never leaves
// the hub, so there is nothing here that could be copied or replayed.
export interface PairedDevice {
  id: number;
  label: string;
  created_at: string;
  last_used_at?: string;
}

export async function fetchDevices(): Promise<PairedDevice[]> {
  const res = await fetch("/v1/devices");
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`GET /v1/devices -> ${res.status}: ${body}`);
  }
  const devices: unknown = await res.json();
  return Array.isArray(devices) ? devices : [];
}

export async function revokeDevice(id: number): Promise<void> {
  const res = await fetch(`/v1/devices/${encodeURIComponent(String(id))}/revoke`, { method: "POST" });
  if (!res.ok) {
    const body = await res.text();
    throw new Error(`POST /v1/devices/${id}/revoke -> ${res.status}: ${body}`);
  }
}

// A short, human name for the browser claiming a pairing, so the device list
// is recognisable ("iPhone · Safari"). It is a convenience, never an identity.
export function describeThisDevice(userAgent: string): string {
  const system = /iPhone/.test(userAgent) ? "iPhone"
    : /iPad/.test(userAgent) ? "iPad"
    : /Android/.test(userAgent) ? "Android"
    : /Macintosh|Mac OS X/.test(userAgent) ? "Mac"
    : /Windows/.test(userAgent) ? "Windows"
    : /Linux/.test(userAgent) ? "Linux"
    : "";
  const browser = /Edg\//.test(userAgent) ? "Edge"
    : /Firefox|FxiOS/.test(userAgent) ? "Firefox"
    : /Chrome|CriOS/.test(userAgent) ? "Chrome"
    : /Safari/.test(userAgent) ? "Safari"
    : "";
  return [system, browser].filter(Boolean).join(" · ");
}
